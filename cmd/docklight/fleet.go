package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"docklight/internal/management"
)

type fleetAgent struct {
	Docker, Node string
	Generation   uint64
	// A fresh snapshot can confirm this recovery before the next maintenance checkpoint.
	RecoveryID             string `json:",omitempty"`
	Observed, Contradicted bool   `json:",omitempty"`
}

type fleetHost struct {
	hostView
	management.FleetSnapshot
	Checked, Seen   time.Time
	Status          string
	aliases         []string
	maintenanceOnly bool
	superseded      bool
	verifyFrom      uint64
	contradicted    bool
	generation      uint64
	unverified      *monitoredHost
}

const (
	fleetOnline      = "Online"
	fleetOffline     = "Offline"
	fleetUnsupported = "Unsupported agent"
	fleetUnverified  = "Verification failed"
	fleetUnavailable = "Snapshot unavailable"
	fleetStale       = "Stale"
	fleetFormerRoute = "Former route" // Incident retention only, never a current reading.
)

func (h fleetHost) status(now time.Time, interval time.Duration) string {
	if h.Checked.IsZero() {
		return "Pending"
	}
	if now.Before(h.Checked) || now.Sub(h.Checked) >= 3*interval || h.Status == fleetOnline && (now.Before(h.Seen) || now.Sub(h.Seen) >= 3*interval) {
		return fleetStale
	}
	return h.Status
}

// Only report an outage when every known route failed to connect.
func (h fleetHost) aliasPriority() int {
	if h.superseded {
		return -3
	}
	switch h.Status {
	case fleetOnline:
		return 3
	case fleetUnverified:
		// A provisional alias that failed verification cannot mask a known outage.
		if h.maintenanceOnly {
			return -1
		}
		return 2
	case fleetFormerRoute:
		return -2
	case fleetOffline:
		// Prefer a route with a previous snapshot when all aliases are offline.
		if h.maintenanceOnly || h.contradicted {
			return -1
		}
		return 0
	default:
		return 1
	}
}

func (app *App) fleetLoop(ctx context.Context) {
	if app.cfg.FleetInterval == 0 {
		return
	}
	var tracker incidentTracker
	for ctx.Err() == nil {
		app.verificationMu.RLock()
		started := !app.verifiedAt.IsZero()
		app.verificationMu.RUnlock()
		delay := time.Second
		if started {
			app.collectFleet(ctx)
			if ctx.Err() != nil {
				return
			}
			if err := app.checkIncidents(&tracker, time.Now().UTC()); err != nil {
				log.Print("Cannot read or persist fleet incidents")
			} else {
				select {
				case app.healthWake <- struct{}{}:
				default:
				}
			}
			delay = app.cfg.FleetInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (app *App) fleetIdentity(id string, s management.FleetSnapshot) (uint64, uint64, bool) {
	info, generation, checkID, ok := app.verifiedAgent(id)
	return generation, checkID, ok && s.HostID == info.HostID && s.NodeID == info.State.NodeID
}

// An unverified response can disprove a saved binding, including a pending
// one after restart, but cannot supply an identity for grouping or delivery.
func (h fleetHost) rejectsBinding(id monitoredHost) bool {
	return h.contradicted || h.unverified != nil && (h.unverified.Docker != id.Docker || h.unverified.Node != id.Node)
}

func (app *App) noteUnverified(h *fleetHost, docker, node string) {
	claim := monitoredHost{Docker: docker, Node: node}
	// Repeated claims must not keep outrunning a slower ownership check.
	if h.HostID == "" && h.unverified != nil && *h.unverified == claim {
		return
	}
	// A first claim blocks older checks but may still match a delayed SQLite read.
	h.contradicted = h.HostID != "" || h.rejectsBinding(claim)
	h.verifyFrom = app.verificationID.Load() + 1
	h.unverified = &claim
}

// An alias can move between polls. Group it with its verified daemon without
// carrying over readings from the old agent.
func (app *App) alignFleetIdentity(row *fleetHost) {
	info, generation, checkID, ok := app.verifiedAgent(row.ID)
	if row.generation != generation {
		// Discard readings, but keep evidence against bindings we have not loaded yet.
		row.generation = generation
		row.FleetSnapshot, row.Seen, row.Status = management.FleetSnapshot{}, time.Time{}, fleetUnverified
	}
	same := row.HostID == info.HostID && row.NodeID == info.State.NodeID
	// An older check cannot attach an identity, even after a binding was restored.
	if checkID < row.verifyFrom && (row.HostID == "" || ok && !same) {
		return
	}
	if ok && same {
		return
	}
	if row.Status == fleetOnline || ok && row.HostID != "" {
		row.Status = fleetUnverified
	}
	if ok {
		// A first maintenance reading is not evidence against a binding we couldn't load.
		if row.HostID != "" {
			row.contradicted, row.verifyFrom = true, checkID+1
		}
		row.maintenanceOnly = true
		row.FleetSnapshot = management.FleetSnapshot{HostID: info.HostID, NodeID: info.State.NodeID}
		row.Seen = time.Time{}
		return
	}
	// Without a verified snapshot, an HTTP response proves reachability only while ownership is current.
	if row.maintenanceOnly && (row.Status == fleetUnavailable || row.Status == fleetUnsupported) {
		row.Status = fleetUnverified
	}
	// Failed registration can disprove the old identity, not authorize the new one.
	moved := !same && info.HostID != "" && info.State.NodeID != ""
	if moved && row.HostID == "" {
		app.noteUnverified(row, info.HostID, info.State.NodeID)
		return
	}
	if info.HostID == "" && row.HostID != "" {
		// A replacement may have disconnected between collection cycles.
		app.verificationMu.RLock()
		moved = app.bindingChanged(row, monitoredHost{Docker: row.HostID, Node: row.NodeID, Generation: row.generation})
		app.verificationMu.RUnlock()
	}
	if moved {
		row.contradicted, row.verifyFrom = true, checkID+1
		row.FleetSnapshot, row.Seen = management.FleetSnapshot{}, time.Time{}
	}
}

func (app *App) readFleet(ctx context.Context, h *Host, row *fleetHost) string {
	app.alignFleetIdentity(row)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// A slow Docker inspect can outlast the deadline on a working connection.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { connected.Store(false) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	var s management.FleetSnapshot
	err := h.maintenanceCall(ctx, http.MethodGet, "/v1/fleet", nil, &s, nil)
	if err != nil {
		var rejection maintenanceHTTPError
		switch {
		case errors.Is(err, errMaintenanceUnavailable) && !connected.Load():
			return fleetOffline
		case errors.Is(err, errMaintenanceTLS), errors.Is(err, errMaintenanceSSH):
			return fleetUnverified
		case errors.As(err, &rejection):
			switch rejection.Status {
			case 404, 405, 501:
				return fleetUnsupported
			case 401, 403:
				return fleetUnverified
			}
		}
		return fleetUnavailable
	}
	if s.Version != management.FleetSnapshotVersion {
		return fleetUnsupported
	}
	if row.HostID == "" || s.HostID != row.HostID || s.NodeID != row.NodeID {
		app.noteUnverified(row, s.HostID, s.NodeID)
		row.FleetSnapshot, row.Seen = management.FleetSnapshot{}, time.Time{}
	}
	generation, checkID, ok := app.fleetIdentity(h.ID, s)
	if !ok || generation != row.generation || checkID < row.verifyFrom {
		return fleetUnverified
	}
	if s.Containers == nil {
		return fleetUnavailable
	}
	seen := map[string]bool{}
	for _, c := range s.Containers {
		if c.ID == "" || seen[c.ID] || c.State == "" || c.Diagnostics == nil || c.Diagnostics.RestartCount < 0 {
			return fleetUnavailable
		}
		seen[c.ID] = true
	}
	row.FleetSnapshot, row.Seen = s, time.Now().UTC()
	row.maintenanceOnly, row.contradicted, row.verifyFrom, row.unverified = false, false, 0, nil
	return fleetOnline
}

// The loop is the only writer. Publish immutable snapshots; never hold fleetMu over I/O.
func (app *App) collectFleet(ctx context.Context) {
	allowed := app.coordinatorVerified()
	rows := make([]fleetHost, len(app.cfg.Hosts))
	app.fleetMu.RLock()
	copied := copy(rows, app.fleet)
	app.fleetMu.RUnlock()
	if copied == 0 || app.retryBindings {
		// Restore identities, not readings. An offline alias may have a working sibling.
		state, _, err := app.loadIncidents()
		app.retryBindings = err != nil
		if err == nil {
			app.reconcileFleetAgents(state.Hosts, rows)
			for i, h := range app.cfg.Hosts {
				row, id := &rows[i], state.Hosts[h.ID]
				if row.Seen.IsZero() && !row.rejectsBinding(id) && id.Endpoint == h.monitorEndpoint() &&
					(row.HostID == "" || row.HostID == id.Docker && row.NodeID == id.Node) {
					row.HostID, row.NodeID, row.maintenanceOnly = id.Docker, id.Node, false
					row.generation = id.Generation
					row.unverified = nil
				}
			}
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range rows {
		h := &app.cfg.Hosts[i]
		row := &rows[i]
		row.hostView = hostView{h.ID, h.Name}
		row.Status, row.Checked = fleetUnverified, time.Now().UTC()
		if !allowed || ctx.Err() != nil {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			row.Status = app.readFleet(ctx, h, row)
			row.Checked = time.Now().UTC()
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	if !app.coordinatorVerified() {
		for i := range rows {
			rows[i].Status = fleetUnverified
		}
	}
	app.fleetMu.Lock()
	app.fleet = rows
	app.fleetMu.Unlock()
}

func (app *App) fleetEndpoints(now time.Time) []fleetHost {
	app.fleetMu.RLock()
	rows := app.fleet
	app.fleetMu.RUnlock()
	endpoints := make([]fleetHost, len(app.cfg.Hosts))
	for i, h := range app.cfg.Hosts {
		row := fleetHost{hostView: hostView{h.ID, h.Name}}
		if i < len(rows) {
			row = rows[i]
		}
		row.Status = row.status(now, app.cfg.FleetInterval)
		app.alignFleetIdentity(&row)
		endpoints[i] = row
	}
	return endpoints
}

// Count each Docker daemon once, preferring a working alias.
func distinctFleetHosts(rows []fleetHost) []fleetHost {
	byDocker := map[string]int{}
	var hosts []fleetHost
	for _, row := range rows {
		if row.HostID != "" {
			if index, exists := byDocker[row.HostID]; exists {
				current := &hosts[index]
				if row.aliasPriority() > current.aliasPriority() {
					row.aliases = append(current.aliases, current.ID)
					*current = row
				} else {
					current.aliases = append(current.aliases, row.ID)
				}
				continue
			}
			byDocker[row.HostID] = len(hosts)
		}
		hosts = append(hosts, row)
	}
	return hosts
}

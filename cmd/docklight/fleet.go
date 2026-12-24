package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"docklight/internal/management"
)

type fleetAgent struct {
	Docker, Node string
	generation   uint64
}

type fleetHost struct {
	hostView
	management.FleetSnapshot
	Checked, Seen time.Time
	Status        string
	aliases       []string
	verifyFrom    uint64
	generation    uint64
	unverified    *fleetAgent
}

const (
	fleetOnline      = "Online"
	fleetOffline     = "Offline"
	fleetUnsupported = "Unsupported agent"
	fleetUnverified  = "Verification failed"
	fleetUnavailable = "Snapshot unavailable"
	fleetStale       = "Stale"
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
	switch h.Status {
	case fleetOnline:
		return 3
	case fleetUnverified:
		return 2
	case fleetOffline:
		return 0
	default:
		return 1
	}
}

func (app *App) fleetLoop(ctx context.Context) {
	if app.cfg.FleetInterval == 0 {
		return
	}
	for ctx.Err() == nil {
		app.verificationMu.RLock()
		started := !app.verifiedAt.IsZero()
		app.verificationMu.RUnlock()
		delay := time.Second
		if started {
			app.collectFleet(ctx)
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

// An alias can move between polls. Group it with its verified daemon without
// carrying over readings from the old agent.
func (app *App) alignFleetIdentity(row *fleetHost) {
	info, generation, checkID, ok := app.verifiedAgent(row.ID)
	if row.generation != generation {
		// A different identity can come from a check that predates the contradiction.
		row.generation = generation
		row.FleetSnapshot, row.Seen, row.Status = management.FleetSnapshot{}, time.Time{}, fleetUnverified
	}
	// Only a check started after the contradiction can establish reachability.
	if checkID < row.verifyFrom {
		return
	}
	same := row.HostID == info.HostID && row.NodeID == info.State.NodeID
	if ok && same {
		return
	}
	if row.Status == fleetOnline || ok && row.HostID != "" {
		row.Status = fleetUnverified
	}
	if ok {
		row.FleetSnapshot = management.FleetSnapshot{HostID: info.HostID, NodeID: info.State.NodeID}
		row.Seen = time.Time{}
	} else if !same && info.HostID != "" && info.State.NodeID != "" {
		// Failed registration can disprove the old identity, not authorize the new one.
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
	if s.HostID != row.HostID || s.NodeID != row.NodeID {
		// Repeated claims must not keep outrunning a slower ownership check.
		claim := fleetAgent{Docker: s.HostID, Node: s.NodeID}
		if row.HostID != "" || row.unverified == nil || *row.unverified != claim {
			row.verifyFrom = app.verificationID.Load() + 1
			row.unverified = &claim
		}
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
	row.verifyFrom, row.unverified = 0, nil
	return fleetOnline
}

// The loop is the only writer. Publish immutable snapshots; never hold fleetMu over I/O.
func (app *App) collectFleet(ctx context.Context) {
	allowed := app.coordinatorVerified()
	rows := make([]fleetHost, len(app.cfg.Hosts))
	app.fleetMu.RLock()
	copy(rows, app.fleet)
	app.fleetMu.RUnlock()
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

// Count each Docker daemon once, preferring a working alias.
func (app *App) fleetHosts(now time.Time) []fleetHost {
	app.fleetMu.RLock()
	rows := app.fleet
	app.fleetMu.RUnlock()
	byDocker := map[string]int{}
	var hosts []fleetHost
	for i, h := range app.cfg.Hosts {
		row := fleetHost{hostView: hostView{h.ID, h.Name}}
		if i < len(rows) {
			row = rows[i]
		}
		row.Status = row.status(now, app.cfg.FleetInterval)
		app.alignFleetIdentity(&row)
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

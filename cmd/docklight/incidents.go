package main

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"docklight/internal/management"
	"github.com/google/uuid"
)

const (
	hostOffline = "host_offline"
	unhealthy   = "container_unhealthy"
	restartLoop = "container_restart_loop"
	exited      = "container_exited"
	oomKilled   = "container_oom_killed"

	restartWindow = 10 * time.Minute
)

type incident struct {
	LastRestart                               time.Time `json:",omitzero"`
	RestartCount                              *int      `json:",omitempty"`
	ID, Kind, Host, HostName, Container, Name string
	Opened, Resolved                          time.Time
	Node, Docker                              string
	Email, MQTT                               bool
}

func (i incident) Reason() string {
	switch i.Kind {
	case hostOffline:
		return "Agent offline"
	case unhealthy:
		return "Unhealthy"
	case restartLoop:
		return "Restart loop"
	case exited:
		return "Unexpected exit"
	case oomKilled:
		return "OOM killed"
	}
	return "Unknown"
}

type monitoredHost struct {
	Endpoint, Docker, Node string
	Generation             uint64 `json:",omitempty"`
	RecoveryID             string `json:",omitempty"`
	PendingEndpoint        string `json:",omitempty"` // Match further renames without authorizing outages.
}

// Maintenance checkpoints identities independently of the slower incident writer.
func (app *App) restoreFleetAgents() error {
	var raw string
	err := app.db.QueryRow(`SELECT value FROM maintenance WHERE key='health_agents'`).Scan(&raw)
	var saved map[string]fleetAgent
	if !errors.Is(err, sql.ErrNoRows) && (err != nil || json.Unmarshal([]byte(raw), &saved) != nil || saved == nil) {
		return errors.New("invalid or unavailable fleet identity state")
	}
	state, _, err := app.loadIncidents()
	app.lastAgents = make(map[string]fleetAgent)
	app.pendingAgents = true
	for _, h := range app.cfg.Hosts {
		// Empty checkpoints are not evidence of a previous owner.
		if last := saved[h.ID]; last != (fleetAgent{}) {
			app.lastAgents[h.ID] = last
		}
	}
	if err != nil {
		log.Print("Cannot restore fleet bindings; retry scheduled")
	} else {
		app.reconcileFleetAgents(state.Hosts, nil)
	}
	return nil
}

// A snapshot can commit before the maintenance checkpoint. Its generation may
// have been reused while startup bindings were unreadable.
func (app *App) reconcileFleetAgents(bindings map[string]monitoredHost, rows []fleetHost) {
	app.verificationMu.Lock()
	defer app.verificationMu.Unlock()
	if !app.pendingAgents {
		return
	}
	var refreshed []fleetHost
	for i, h := range app.cfg.Hosts {
		last := app.lastAgents[h.ID]
		next := last
		next.Observed, next.Contradicted = false, false
		b, bound := bindings[h.ID]
		if bound {
			unconfirmed := last.Observed && last.RecoveryID != b.RecoveryID
			changed := last.Contradicted || last.Docker != b.Docker || last.Node != b.Node
			switch {
			case unconfirmed && changed, i < len(rows) && rows[i].rejectsBinding(b):
				// Move past both histories before an offline poll can reuse the old binding.
				next.Generation = max(last.Generation, b.Generation+1)
			case last.Docker == "" || b.Generation > last.Generation && b.Endpoint == h.monitorEndpoint():
				next.Docker, next.Node, next.Generation = b.Docker, b.Node, b.Generation
			}
		}
		if next != last {
			app.lastAgents[h.ID] = next
			app.retryAgents = true
		}
		if next.Generation == last.Generation || i >= len(rows) {
			continue
		}
		row := &rows[i]
		if row.generation != last.Generation || row.HostID != next.Docker || row.NodeID != next.Node {
			continue
		}
		// Only a verified snapshot from this poll can carry readings forward.
		// Otherwise restore just the matching saved route, even if it went offline.
		if !app.retryBindings || row.Status != fleetOnline {
			if next.Generation != b.Generation || b.Endpoint != h.monitorEndpoint() {
				continue
			}
			row.FleetSnapshot = management.FleetSnapshot{HostID: b.Docker, NodeID: b.Node}
			row.Seen, row.maintenanceOnly = time.Time{}, false
		}
		row.generation = next.Generation
		if !app.retryBindings {
			// The collector will publish these rows after polling.
			continue
		}
		if refreshed == nil {
			app.fleetMu.RLock()
			refreshed = slices.Clone(app.fleet)
			app.fleetMu.RUnlock()
		}
		refreshed[i] = *row
	}
	if refreshed != nil {
		app.fleetMu.Lock()
		app.fleet = refreshed
		app.fleetMu.Unlock()
	}
	app.pendingAgents = false
}

// Caller holds verificationMu. An unreachable route cannot undo a known identity change.
func (app *App) bindingChanged(row *fleetHost, h monitoredHost) bool {
	last := app.lastAgents[row.ID]
	if last.Contradicted || last.Generation != row.generation || h.Generation != row.generation {
		return true
	}
	if info, ok := app.verification.Infos[row.ID]; ok {
		return info.HostID != h.Docker || info.State.NodeID != h.Node
	}
	return last.Docker != "" && (last.Docker != h.Docker || last.Node != h.Node)
}

// A loopback URL alone cannot distinguish two SSH destinations.
func (h *Host) monitorEndpoint() string {
	route, _ := json.Marshal([]any{h.URL, h.CAFile, h.SSH})
	return fmt.Sprintf("%x", sha256.Sum256(route))
}

type incidentState struct {
	Version int
	Hosts   map[string]monitoredHost
	Active  map[string]incident
	History []incident
}

// A renamed route can keep an incident visible, but only a verified snapshot
// can authorize the new ID. Never guess between conflicting former identities.
func (app *App) renamedBinding(hosts map[string]monitoredHost, endpoint string) (monitoredHost, bool) {
	var match monitoredHost
	for id, h := range hosts {
		if cmp.Or(h.Endpoint, h.PendingEndpoint) != endpoint {
			continue
		}
		if current, err := app.host(id); err == nil && current.monitorEndpoint() == endpoint {
			continue
		}
		h.Endpoint, h.PendingEndpoint, h.Generation, h.RecoveryID = "", endpoint, 0, ""
		if match.Docker != "" && match != h {
			return monitoredHost{}, false
		}
		match = h
	}
	return match, match.Docker != ""
}

// A verified replacement supersedes stale routes, even if an old alias comes
// first in hosts.yml during the next outage.
func (s incidentState) markSuperseded(rows []fleetHost) {
	nodes := map[string]string{}
	for _, row := range rows {
		if h, ok := s.Hosts[row.ID]; ok && nodes[h.Docker] == "" {
			nodes[h.Docker] = h.Node
		}
	}
	for _, i := range s.Active {
		if h, ok := s.Hosts[i.Host]; ok {
			nodes[h.Docker] = h.Node
		}
	}
	// During a handover, keep the current agent while it still responds.
	online := map[string]string{}
	for _, row := range rows {
		if row.Status == fleetOnline && (online[row.HostID] == "" || row.NodeID == nodes[row.HostID]) {
			online[row.HostID] = row.NodeID
		}
	}
	for i, row := range rows {
		node := cmp.Or(online[row.HostID], nodes[row.HostID])
		rows[i].superseded = node != "" && node != row.NodeID
	}
}

func (s incidentState) agentRoutes(rows []fleetHost) []fleetHost {
	s.markSuperseded(rows)
	return slices.DeleteFunc(rows, func(row fleetHost) bool { return row.superseded })
}

func (app *App) loadIncidents() (incidentState, string, error) {
	var raw string
	err := app.db.QueryRow(`SELECT value FROM maintenance WHERE key='health'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return incidentState{Version: 1, Hosts: map[string]monitoredHost{}, Active: map[string]incident{}}, "", nil
	}
	var state incidentState
	if err != nil || json.Unmarshal([]byte(raw), &state) != nil || state.Version != 1 || state.Hosts == nil || state.Active == nil {
		return state, "", errors.New("invalid or unavailable incident state")
	}
	return state, raw, nil
}

type observation struct {
	Running   bool
	OOM       bool
	Finished  time.Time
	Restarts  int
	Increases []time.Time
}

type hostObservation struct {
	at         time.Time
	operation  string
	containers map[string]observation
	gap        bool
}

// Only the fleet loop advances these baselines. A restart breaks consecutive samples.
type incidentTracker struct {
	streaks  map[string]int
	previous map[string]hostObservation
	pending  *incidentState
}

func (t *incidentTracker) missedPoll() {
	t.streaks = nil
	for key, last := range t.previous {
		last.gap = true
		t.previous[key] = last
	}
}

func (app *App) checkIncidents(tracker *incidentTracker, now time.Time) error {
	state, raw, err := app.loadIncidents()
	if err != nil {
		tracker.missedPoll()
		return err
	}
	if app.retryBindings {
		// SQLite recovered during the poll, before the collector could restore the rows.
		app.reconcileFleetAgents(state.Hosts, app.fleetEndpoints(now))
	}
	run, err := app.loadMaintenance()
	if err != nil {
		tracker.missedPoll()
		return err
	}
	// Only the collector writes health. Keep unsaved transitions private until SQLite accepts them.
	if tracker.pending != nil {
		state = *tracker.pending
	}
	next := incidentTracker{streaks: map[string]int{}, previous: map[string]hostObservation{}}
	maintenance := map[string]bool{}
	if run != nil && run.Status == "running" {
		for _, h := range run.Hosts {
			maintenance[h.HostID] = true
		}
	}
	endpoints := app.fleetEndpoints(now)
	bindings := make(map[string]monitoredHost, len(state.Hosts))
	responding := map[[2]string]bool{}
	for index, row := range endpoints {
		h := &app.cfg.Hosts[index]
		endpoint := h.monitorEndpoint()
		identity, known := state.Hosts[row.ID]
		if row.Status == fleetOnline {
			app.verificationMu.RLock()
			recoveryID := app.lastAgents[row.ID].RecoveryID
			app.verificationMu.RUnlock()
			identity = monitoredHost{Endpoint: endpoint, Docker: row.HostID, Node: row.NodeID,
				Generation: row.generation, RecoveryID: recoveryID}
		} else {
			if cmp.Or(identity.Endpoint, identity.PendingEndpoint) != endpoint {
				if moved, ok := app.renamedBinding(state.Hosts, endpoint); ok {
					identity = moved
				} else if !known {
					continue
				}
			}
			app.verificationMu.RLock()
			changed := app.bindingChanged(&row, identity)
			app.verificationMu.RUnlock()
			rejected := changed || row.rejectsBinding(identity)
			if rejected && identity.Endpoint != "" {
				// Require a fresh snapshot before this endpoint can prove another outage.
				identity.PendingEndpoint, identity.Endpoint = identity.Endpoint, ""
			}
			if identity.Endpoint != endpoint || identity.Docker != row.HostID || identity.Node != row.NodeID {
				// A responding alias can disprove an outage on its current daemon
				// while its former binding keeps a different incident visible.
				if row.Status == fleetUnavailable || row.Status == fleetUnsupported {
					if generation, _, ok := app.fleetIdentity(row.ID, row.FleetSnapshot); ok && generation == row.generation {
						responding[[2]string{row.HostID, row.NodeID}] = true
					}
				}
				endpoints[index].Status = fleetFormerRoute
				endpoints[index].FleetSnapshot = management.FleetSnapshot{HostID: identity.Docker, NodeID: identity.Node}
			}
		}
		bindings[row.ID] = identity
		// Older runs may only have a selection, without resolved Docker targets.
		if run != nil && run.Status == "running" && len(run.Hosts) == 0 && selectedHost(run.Selected, row.ID) && !slices.Contains(run.Skipped, row.ID) {
			maintenance[identity.Docker] = true
		}
	}
	endpoints = state.agentRoutes(endpoints)
	oldActive := state.Active
	state.Hosts = make(map[string]monitoredHost, len(bindings))
	state.Active = make(map[string]incident, len(oldActive))
	for _, row := range endpoints {
		if h, ok := bindings[row.ID]; ok {
			state.Hosts[row.ID] = h
		}
	}
	for _, row := range distinctFleetHosts(endpoints) {
		identity, ok := state.Hosts[row.ID]
		if !ok {
			if row.HostID == "" {
				continue
			}
			// A maintenance-only alias can identify an existing incident, not advance it.
			identity.Docker, identity.Node = row.HostID, row.NodeID
			row.Status = fleetUnverified
		}
		if row.Status == fleetOffline && responding[[2]string{identity.Docker, identity.Node}] {
			row.Status = fleetUnavailable
		}
		prefix := identity.Docker + "/" + identity.Node + "/"
		// A route can change owners before we visit the old agent's other alias.
		for key, i := range oldActive {
			if strings.HasPrefix(key, prefix) {
				if row.Status != fleetUnverified && row.Status != fleetFormerRoute {
					i.Host, i.HostName = row.ID, row.Name
				}
				state.Active[key] = i
			}
		}
		if maintenance[identity.Docker] {
			continue
		}
		last, known := tracker.previous[prefix]
		if row.Status != fleetOnline && known && !now.Before(last.at) {
			// Exit transitions survive a gap. Restart deltas have their own time limit below.
			last.gap = true
			next.previous[prefix] = last
		}
		if row.Status != fleetOnline && row.Status != fleetOffline {
			continue
		}
		// Waiting for slower siblings must not change this host's restart window.
		sampled := row.Checked
		observe := func(c management.FleetContainer, kind string, problem, clear bool, threshold int) {
			key := prefix + c.ID + "/" + kind
			i, active := state.Active[key]
			if !active && problem {
				n := tracker.streaks[key] + 1
				if n < threshold {
					next.streaks[key] = n
					return
				}
				i = incident{
					ID: uuid.NewString(), Kind: kind, Host: row.ID, HostName: row.Name, Container: c.ID, Name: c.Name, Opened: now,
					Node: identity.Node, Docker: identity.Docker,
					Email: app.cfg.HealthNotifications && app.cfg.Updates.SMTP.Host != "",
					MQTT:  app.cfg.HealthNotifications && app.cfg.Updates.MQTT.Broker != "",
				}
				if kind == restartLoop {
					i.LastRestart, i.RestartCount = sampled, new(c.Diagnostics.RestartCount)
				}
				state.Active[key] = i
			} else if active && clear {
				if tracker.streaks[key] == 0 {
					next.streaks[key] = 1
					return
				}
				i.Resolved = now
				state.History = append(state.History, i)
				delete(state.Active, key)
			}
		}
		observe(management.FleetContainer{}, hostOffline, row.Status == fleetOffline, row.Status == fleetOnline, 3)
		if row.Status != fleetOnline || row.Busy {
			continue
		}
		changed := known && last.operation != row.LastOperation
		present := make(map[string]observation, len(row.Containers))
		next.previous[prefix] = hostObservation{at: sampled, operation: row.LastOperation, containers: present}
		for _, c := range row.Containers {
			if c.OneOff || c.Excluded {
				continue
			}
			prev, seen := last.containers[c.ID]
			d := c.Diagnostics
			current := observation{Running: c.State == "running", OOM: d.OOMKilled, Finished: d.FinishedAt, Restarts: d.RestartCount}
			present[c.ID] = current
			// A gap can erase the sample baseline, but not an active loop's quiet window.
			loopKey := prefix + c.ID + "/" + restartLoop
			if i, ok := state.Active[loopKey]; ok && (i.RestartCount == nil || *i.RestartCount != current.Restarts) {
				i.LastRestart, i.RestartCount = sampled, new(current.Restarts)
				state.Active[loopKey] = i
			}
			if changed {
				continue
			}
			observe(c, unhealthy, current.Running && d.Health == "unhealthy", current.Running && d.Health == "healthy", 2)
			badExit := c.State == "exited" || c.State == "dead" || c.State == "restarting"
			newOOM := seen && badExit && d.OOMKilled && (prev.Running || !prev.OOM || d.FinishedAt.After(prev.Finished))
			observe(c, oomKilled, newOOM, current.Running, 1)
			observe(c, exited, prev.Running && badExit && !d.OOMKilled && d.ExitCode != nil && *d.ExitCode != 0, current.Running, 1)
			if !seen || sampled.Before(last.at) || current.Restarts < prev.Restarts {
				continue
			}
			for _, at := range prev.Increases {
				if sampled.Sub(at) <= restartWindow {
					current.Increases = append(current.Increases, at)
				}
			}
			if sampled.Sub(last.at) <= restartWindow {
				for range min(3, current.Restarts-prev.Restarts) {
					current.Increases = append(current.Increases, sampled)
				}
			}
			if len(current.Increases) > 3 {
				current.Increases = current.Increases[len(current.Increases)-3:]
			}
			present[c.ID] = current
			quiet := !last.gap && current.Restarts == prev.Restarts && sampled.Sub(state.Active[loopKey].LastRestart) > restartWindow
			observe(c, restartLoop, len(current.Increases) >= 3, current.Running && quiet, 1)
		}
		// Retirement is not evidence that the old container recovered.
		for key, i := range state.Active {
			if _, found := present[i.Container]; strings.HasPrefix(key, prefix) && i.Container != "" && !found {
				delete(state.Active, key)
			}
		}
	}
	state.History = slices.DeleteFunc(state.History, func(i incident) bool { return now.Sub(i.Resolved) > 30*24*time.Hour })
	if len(state.History) > 500 {
		state.History = state.History[len(state.History)-500:]
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	*tracker = next
	if string(b) != raw {
		if err := app.maintenanceValue("health", state); err != nil {
			tracker.pending = &state
			return err
		}
		app.healthRevision.Add(1)
	}
	return nil
}

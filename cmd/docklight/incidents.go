package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	At        time.Time
}

// Only the fleet loop advances these baselines. A restart breaks consecutive samples.
type incidentTracker struct {
	streaks    map[string]int
	previous   map[string]observation
	operations map[string]string
}

func (app *App) checkIncidents(tracker *incidentTracker, now time.Time) error {
	state, raw, err := app.loadIncidents()
	if err != nil {
		return err
	}
	run, err := app.loadMaintenance()
	if err != nil {
		return err
	}
	next := incidentTracker{map[string]int{}, map[string]observation{}, map[string]string{}}
	oldHosts, oldActive := state.Hosts, state.Active
	state.Hosts = make(map[string]monitoredHost, len(oldHosts))
	state.Active = make(map[string]incident, len(oldActive))
	maintenance := map[string]bool{}
	endpoints := app.fleetEndpoints(now)
	for _, row := range endpoints {
		h, _ := app.host(row.ID)
		identity := oldHosts[row.ID]
		if row.Status == fleetOnline {
			identity = monitoredHost{h.monitorEndpoint(), row.HostID, row.NodeID}
		} else if identity.Endpoint != h.monitorEndpoint() {
			continue
		}
		state.Hosts[row.ID] = identity
		if run != nil && run.Status == "running" && selectedHost(run.Selected, row.ID) {
			maintenance[identity.Docker] = true
		}
	}
	for _, row := range distinctFleetHosts(endpoints) {
		identity, ok := state.Hosts[row.ID]
		if !ok {
			continue
		}
		prefix := identity.Docker + "/" + identity.Node + "/"
		// A route can change owners before we visit the old agent's other alias.
		for key, i := range oldActive {
			if strings.HasPrefix(key, prefix) {
				i.Host, i.HostName = row.ID, row.Name
				state.Active[key] = i
			}
		}
		if maintenance[identity.Docker] {
			continue
		}
		if row.Status != fleetOnline && row.Status != fleetOffline {
			continue
		}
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
					i.LastRestart, i.RestartCount = now, new(c.Diagnostics.RestartCount)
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
		next.operations[prefix] = row.LastOperation
		last, known := tracker.operations[prefix]
		changed := known && last != row.LastOperation
		present := map[string]bool{}
		for _, c := range row.Containers {
			if c.OneOff || c.Excluded {
				continue
			}
			present[c.ID] = true
			key := prefix + c.ID
			prev, seen := tracker.previous[key]
			d := c.Diagnostics
			current := observation{Running: c.State == "running", OOM: d.OOMKilled, Finished: d.FinishedAt, Restarts: d.RestartCount, At: now}
			next.previous[key] = current
			// A gap can erase the sample baseline, but not an active loop's quiet window.
			loopKey := key + "/" + restartLoop
			if i, ok := state.Active[loopKey]; ok && (i.RestartCount == nil || *i.RestartCount != current.Restarts) {
				i.LastRestart, i.RestartCount = now, new(current.Restarts)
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
			if !seen || now.Before(prev.At) || current.Restarts < prev.Restarts {
				continue
			}
			for _, at := range prev.Increases {
				if now.Sub(at) <= 10*time.Minute {
					current.Increases = append(current.Increases, at)
				}
			}
			if now.Sub(prev.At) <= 10*time.Minute {
				for range min(3, current.Restarts-prev.Restarts) {
					current.Increases = append(current.Increases, now)
				}
			}
			if len(current.Increases) > 3 {
				current.Increases = current.Increases[len(current.Increases)-3:]
			}
			next.previous[key] = current
			quiet := current.Restarts == prev.Restarts && now.Sub(state.Active[loopKey].LastRestart) > 10*time.Minute
			observe(c, restartLoop, len(current.Increases) >= 3, current.Running && quiet, 1)
		}
		// Retirement is not evidence that the old container recovered.
		for key, i := range state.Active {
			if i.Host == row.ID && i.Container != "" && !present[i.Container] {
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
	if string(b) != raw {
		if err := app.maintenanceValue("health", state); err != nil {
			return err
		}
	}
	*tracker = next
	return nil
}

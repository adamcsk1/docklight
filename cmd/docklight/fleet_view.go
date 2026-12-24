package main

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"docklight/internal/management"
)

type fleetCounts struct {
	Running, Total, Unhealthy, Updates, UnknownUpdates int
}

type fleetHostView struct {
	fleetHost
	fleetCounts
	Groups []containerGroup
}

type fleetView struct {
	fleetCounts
	Online, Offline, Hosts int
	Rows                   []fleetHostView
	Attention              []string
	Filter, Status, Search string
	Statuses               []string
	Interval               int
	Active, History        []incident
	IncidentError          bool
}

func (app *App) fleetView(query url.Values, now time.Time) fleetView {
	v := fleetView{Filter: query.Get("node"), Status: query.Get("status"), Search: strings.TrimSpace(query.Get("q")),
		Interval: int(app.cfg.FleetInterval.Milliseconds()),
		Statuses: []string{fleetOnline, fleetOffline, fleetStale, fleetUnsupported, fleetUnverified, fleetUnavailable,
			"running", "unhealthy", "restarting", "exited", "dead", "paused", "created"}}
	search := strings.ToLower(v.Search)
	state, _, err := app.loadIncidents()
	rows := app.fleetEndpoints(now)
	v.IncidentError = err != nil
	if err == nil {
		// Prefer the current agent but keep every configured route for host filters.
		state.markSuperseded(rows)
		for _, i := range state.Active {
			v.Active = append(v.Active, i)
		}
		slices.SortFunc(v.Active, func(a, b incident) int {
			if a.Opened.Equal(b.Opened) {
				return strings.Compare(a.ID, b.ID)
			}
			return b.Opened.Compare(a.Opened)
		})
		for i := len(state.History) - 1; i >= 0 && len(v.History) < 20; i-- {
			v.History = append(v.History, state.History[i])
		}
	}
	for _, row := range distinctFleetHosts(rows) {
		h := fleetHostView{fleetHost: row}
		v.Hosts++
		matchHost := v.Filter == "" || v.Filter == row.ID || slices.Contains(row.aliases, v.Filter)
		if row.Status != fleetOnline {
			if row.Status == fleetOffline {
				v.Offline++
			}
			if matchHost && (v.Status == "" || v.Status == row.Status) && search == "" {
				v.Attention = append(v.Attention, row.Name+": "+row.Status)
				v.Rows = append(v.Rows, h)
			}
			continue
		}
		v.Online++
		var data PageData
		for _, c := range row.Containers {
			data.Inventory.Containers = append(data.Inventory.Containers, management.Container{
				ID: c.ID, Name: c.Name, Image: c.Image, ImageID: c.ImageID, Project: c.Project,
				Service: c.Service, State: c.State, Diagnostics: c.Diagnostics,
			})
		}
		app.populateFleetUpdates(row, &data)
		var matches []management.Container
		for _, c := range data.Inventory.Containers {
			h.Total++
			unhealthy := c.State == "running" && c.Diagnostics.Health == "unhealthy"
			if c.State == "running" {
				h.Running++
			}
			if unhealthy {
				h.Unhealthy++
			}
			switch data.ImageUpdates[c.ID].Status {
			case "available":
				h.Updates++
			case "unknown", "stale", "error", "":
				h.UnknownUpdates++
			}
			if !matchHost || !strings.Contains(strings.ToLower(c.Name), search) ||
				v.Status != "" && v.Status != row.Status && v.Status != c.State && v.Status != c.Diagnostics.Health {
				continue
			}
			matches = append(matches, c)
			if unhealthy || c.State == "restarting" || c.State == "dead" {
				reason := c.State
				if unhealthy {
					reason = "unhealthy"
				}
				v.Attention = append(v.Attention, row.Name+" / "+c.Name+": "+reason)
			}
		}
		v.Total += h.Total
		v.Running += h.Running
		v.Unhealthy += h.Unhealthy
		v.Updates += h.Updates
		v.UnknownUpdates += h.UnknownUpdates
		if len(matches) > 0 || matchHost && search == "" && (v.Status == "" || v.Status == row.Status) {
			h.Groups = groupContainers(matches)
			v.Rows = append(v.Rows, h)
		}
	}
	return v
}

func (app *App) populateFleetUpdates(row fleetHost, data *PageData) {
	if app.imageMonitor == nil {
		return
	}
	host, _ := app.host(row.ID)
	app.populateImageUpdates(host, data)
	// All aliases in a scheduled scan share a timestamp. Prefer a conclusive result.
	priority := map[string]int{"untracked": 1, "current": 2, "available": 3}
	// A manual check may have refreshed only a secondary route to this agent.
	for _, id := range row.aliases {
		if _, _, ok := app.fleetIdentity(id, row.FleetSnapshot); !ok {
			continue
		}
		alias, _ := app.host(id)
		other := PageData{Inventory: data.Inventory}
		app.populateImageUpdates(alias, &other)
		for container, result := range other.ImageUpdates {
			if result.Checked.IsZero() || result.Status == "stale" {
				continue
			}
			current := data.ImageUpdates[container]
			if current.Status == "stale" || result.Checked.After(current.Checked) ||
				result.Checked.Equal(current.Checked) && priority[result.Status] > priority[current.Status] {
				data.ImageUpdates[container] = result
			}
		}
	}
}

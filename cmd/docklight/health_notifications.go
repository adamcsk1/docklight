package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"docklight/internal/imageupdates"
)

const healthTopic = "docklight/health/events"

type healthEvent struct {
	ID        string    `json:"id"`
	Incident  string    `json:"incident_id"`
	Type      string    `json:"type"`
	Kind      string    `json:"kind"`
	Host      string    `json:"host"`
	HostName  string    `json:"host_name"`
	Container string    `json:"container_id,omitempty"`
	Name      string    `json:"container,omitempty"`
	At        time.Time `json:"at"`
}

func (i incident) events() []healthEvent {
	open := healthEvent{i.ID + ":open", i.ID, i.Kind, i.Kind, i.Host, i.HostName, i.Container, i.Name, i.Opened}
	if i.Resolved.IsZero() {
		return []healthEvent{open}
	}
	closed := open
	closed.ID, closed.Type, closed.At = i.ID+":resolved", "incident_resolved", i.Resolved
	return []healthEvent{open, closed}
}

func healthReport(events []healthEvent) (string, string) {
	var body strings.Builder
	hosts := map[string]bool{}
	for _, e := range events {
		hosts[e.Host] = true
		status := "Opened"
		if e.Type == "incident_resolved" {
			status = "Recovered"
		}
		target := strings.Join(strings.Fields(e.HostName), " ")
		if e.Name != "" {
			target += " / " + strings.Join(strings.Fields(e.Name), " ")
		}
		fmt.Fprintf(&body, "%s · %s · %s: %s\n", e.At.UTC().Format(time.RFC3339), status, target, (incident{Kind: e.Kind}).Reason())
	}
	subject := fmt.Sprintf("Health events: %d across %d hosts", len(events), len(hosts))
	if len(events) == 1 {
		subject = (incident{Kind: events[0].Kind}).Reason()
		if events[0].Type == "incident_resolved" {
			subject = "Recovered: " + subject
		}
	}
	return subject, body.String()
}

func (app *App) healthLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-app.healthWake:
			budget, cancel := context.WithTimeout(ctx, time.Minute)
			if err := app.deliverHealth(budget, time.Now(), app.cfg.Updates.SMTP.SendReport, app.cfg.Updates.MQTT.Publish); err != nil {
				log.Print("Health notification or acknowledgement failed; retry scheduled")
			}
			cancel()
		}
	}
}

type healthAck struct{ Email, MQTT bool }

// Incident opening and recovery are persisted before this worker runs. Only
// acknowledgements need separate storage; a failed channel can replay its own events.
func (app *App) deliverHealth(ctx context.Context, now time.Time, email func(context.Context, string, string) error, publish func(context.Context, ...imageupdates.Publication) error) error {
	started := time.Now()
	if !app.cfg.HealthNotifications || ctx.Err() != nil || !app.coordinatorVerified() {
		return nil
	}
	state, _, err := app.loadIncidents()
	if err != nil {
		return err
	}
	acks := app.unsavedHealth
	if acks == nil {
		var raw string
		acks = map[string]healthAck{}
		err = app.db.QueryRow(`SELECT value FROM maintenance WHERE key='health_ack'`).Scan(&raw)
		if !errors.Is(err, sql.ErrNoRows) && (err != nil || json.Unmarshal([]byte(raw), &acks) != nil || acks == nil) {
			return errors.New("invalid health acknowledgement state")
		}
	}
	byDocker := map[string]fleetHost{}
	// A send or a SQLite checkpoint can span a newer poll, including a failed verification.
	refreshRoutes := func() {
		clear(byDocker)
		for _, row := range app.fleetHosts(now.Add(time.Since(started))) {
			if row.HostID != "" {
				byDocker[row.HostID] = row
			}
		}
	}
	refreshRoutes()
	eligible := func(e healthEvent) bool {
		id := state.Hosts[e.Host]
		row := byDocker[id.Docker]
		h, err := app.host(e.Host)
		if err != nil || row.ID != e.Host || id.Endpoint != h.monitorEndpoint() || id.Node != row.NodeID || id.Docker != row.HostID {
			return false
		}
		if row.Status == fleetOnline {
			return app.fleetIdentity(row.ID, row.FleetSnapshot)
		}
		// An unreachable remote cannot renew verification. Use its last verified
		// binding only for offline events, never for TLS/auth failures or a replacement.
		if row.Status != fleetOffline || e.Kind != hostOffline || h.Master {
			return false
		}
		app.verificationMu.RLock()
		info, ok := app.verification.Infos[e.Host]
		verified := app.verification.VerifiedHosts[e.Host]
		failure := app.verification.Errors[e.Host]
		app.verificationMu.RUnlock()
		return !ok && failure == errMaintenanceUnavailable.Error() ||
			verified && info.HostID == id.Docker && info.State.NodeID == id.Node
	}
	var mail, mqtt []healthEvent
	keep := map[string]bool{}
	enqueue := func(i incident) {
		// History keeps the original host label. Retry through the current route
		// only when both the daemon and the agent still match.
		row := byDocker[i.Docker]
		i.Host, i.HostName = row.ID, row.Name
		id := state.Hosts[i.Host]
		for _, e := range i.events() {
			keep[e.ID] = true
			ack := acks[e.ID]
			if id.Node != i.Node || id.Docker != i.Docker || !i.Email && !i.MQTT {
				continue
			}
			if i.Email && !ack.Email && app.cfg.Updates.SMTP.Host != "" {
				mail = append(mail, e)
			}
			if i.MQTT && !ack.MQTT && app.cfg.Updates.MQTT.Broker != "" && eligible(e) {
				mqtt = append(mqtt, e)
			}
		}
	}
	for _, i := range state.Active {
		enqueue(i)
	}
	for _, i := range state.History {
		enqueue(i)
	}
	old := len(acks)
	for id := range acks {
		if !keep[id] {
			delete(acks, id)
		}
	}
	save := func() error {
		if err := app.maintenanceValue("health_ack", acks); err != nil {
			app.unsavedHealth = acks
			return err
		}
		app.unsavedHealth = nil
		return nil
	}
	// Retry a failed checkpoint before either channel can send again.
	if app.unsavedHealth != nil || len(acks) < old {
		if err := save(); err != nil {
			return err
		}
	}
	byTime := func(a, b healthEvent) int {
		if a.At.Equal(b.At) {
			return strings.Compare(a.ID, b.ID)
		}
		return a.At.Compare(b.At)
	}
	slices.SortFunc(mail, byTime)
	slices.SortFunc(mqtt, byTime)
	var emailErr, mqttErr error
	if len(mail) > 0 {
		if !app.coordinatorVerified() {
			return nil
		}
		refreshRoutes()
		mail = slices.DeleteFunc(mail, func(e healthEvent) bool { return !eligible(e) })
	}
	if len(mail) > 0 && ctx.Err() == nil {
		subject, body := healthReport(mail)
		emailErr = email(ctx, subject, body)
		if emailErr == nil {
			for _, e := range mail {
				ack := acks[e.ID]
				ack.Email = true
				acks[e.ID] = ack
			}
			if err := save(); err != nil {
				return err
			}
		}
	}
	// Resume at the first untried event if a slow publish consumed the last tick.
	start := max(0, slices.IndexFunc(mqtt, func(e healthEvent) bool { return e.ID == app.healthNext }))
	app.healthNext = ""
	for offset := range mqtt {
		e := mqtt[(start+offset)%len(mqtt)]
		if e.Type == "incident_resolved" && !acks[e.Incident+":open"].MQTT {
			continue
		}
		if ctx.Err() != nil || !app.coordinatorVerified() {
			app.healthNext = e.ID
			break
		}
		refreshRoutes()
		if !eligible(e) {
			continue
		}
		payload, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if err := publish(ctx, imageupdates.Publication{Topic: healthTopic, Payload: payload}); err != nil {
			mqttErr = err
			continue
		}
		ack := acks[e.ID]
		ack.MQTT = true
		acks[e.ID] = ack
		if err := save(); err != nil {
			return err
		}
	}
	return errors.Join(emailErr, mqttErr, ctx.Err())
}

package main

import (
	"context"
	"crypto/sha256"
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

func validDiscoveryPrefix(prefix string) bool {
	if len(prefix) > 256 {
		return false
	}
	for part := range strings.SplitSeq(prefix, "/") {
		if !validID(part) {
			return false
		}
	}
	return true
}

func (app *App) discoveryLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-app.discoveryWake:
			if err := app.publishDiscovery(ctx, time.Now(), app.cfg.Updates.MQTT.Publish); err != nil {
				log.Print("Home Assistant discovery incomplete; retry scheduled")
			}
		}
	}
}

type discoverySensor struct {
	Platform    string `json:"platform"`
	Name        string `json:"name"`
	UniqueID    string `json:"unique_id"`
	Template    string `json:"value_template"`
	ExpireAfter int    `json:"expire_after"`
	DeviceClass string `json:"device_class,omitempty"`
}

func (app *App) discoveryMessages(v fleetView) ([]imageupdates.Publication, error) {
	var messages []imageupdates.Publication
	base := "docklight_" + app.coordinator
	expiry := int((3*app.cfg.FleetInterval + time.Second - 1) / time.Second)
	device := func(id, name string, counts fleetCounts, status string, active int) error {
		components := map[string]discoverySensor{}
		values := map[string]any{}
		sensor := func(key, label, class string, value any) {
			platform := "sensor"
			if class != "" {
				platform = "binary_sensor"
			}
			components[key] = discoverySensor{platform, label, id + "_" + key, "{{ value_json." + key + " }}", expiry, class}
			// Both MQTT platforms accept the literal None for an unknown reading.
			if value == nil {
				value = "None"
			}
			values[key] = value
		}
		binary := func(on bool) string {
			if on {
				return "ON"
			}
			return "OFF"
		}
		fleet := id == base
		if fleet {
			sensor("online", "Hosts online", "", v.Online)
			sensor("offline", "Hosts offline", "", v.Offline)
			sensor("problem", "Fleet problem", "problem", binary(active > 0 || v.Online != v.Hosts || v.Unhealthy > 0))
		} else {
			var connectivity any
			if status == fleetOnline || status == fleetOffline {
				connectivity = binary(status == fleetOnline)
			}
			sensor("connectivity", "Agent connectivity", "connectivity", connectivity)
		}
		var running, stopped, bad, updates any
		if status == fleetOnline {
			running, stopped, bad = counts.Running, counts.Stopped, counts.Unhealthy
			if app.imageMonitor != nil && counts.UnknownUpdates == 0 {
				updates = counts.Updates
			}
		}
		sensor("running", "Running containers", "", running)
		if !fleet {
			sensor("stopped", "Stopped containers", "", stopped)
		}
		sensor("unhealthy", "Unhealthy containers", "", bad)
		sensor("updates", "Available image updates", "", updates)
		sensor("incidents", "Active incidents", "", active)
		stateTopic := "docklight/" + id + "/state"
		config, err := json.Marshal(map[string]any{
			"device": map[string]any{"identifiers": []string{id}, "name": name, "manufacturer": "Docklight"},
			"origin": map[string]string{"name": "Docklight"}, "components": components,
			"state_topic": stateTopic, "qos": 1,
		})
		if err != nil {
			return err
		}
		state, err := json.Marshal(values)
		if err != nil {
			return err
		}
		messages = append(messages,
			imageupdates.Publication{Topic: app.cfg.DiscoveryPrefix + "/device/" + id + "/config", Retain: true, Payload: config},
			imageupdates.Publication{Topic: stateTopic, Payload: state})
		return nil
	}
	if err := device(base, "Docklight Fleet", v.fleetCounts, fleetOnline, len(v.Active)); err != nil {
		return nil, err
	}
	incidents := map[string]int{}
	for _, i := range v.Active {
		incidents[i.Host]++
	}
	for _, h := range v.Rows {
		if h.HostID == "" {
			continue
		}
		digest := sha256.Sum256([]byte(h.HostID))
		id := fmt.Sprintf("%s_%x", base, digest[:12])
		if err := device(id, "Docklight "+h.Name, h.fleetCounts, h.Status, incidents[h.ID]); err != nil {
			return nil, err
		}
	}
	return messages, nil
}

func (app *App) publishDiscovery(ctx context.Context, now time.Time, publish func(context.Context, ...imageupdates.Publication) error) error {
	if ctx.Err() != nil || app.cfg.DiscoveryPrefix == "" || !app.coordinatorVerified() {
		return nil
	}
	v := app.fleetView(nil, now)
	if v.IncidentError {
		return errors.New("incident state unavailable")
	}
	messages, err := app.discoveryMessages(v)
	if err != nil {
		return err
	}
	// Scope cleanup to this broker and installation. Journal new topics before
	// publishing: even a partially acknowledged batch may leave retained devices.
	key := fmt.Sprintf("discovery:%x", sha256.Sum256([]byte(app.cfg.Updates.MQTT.Broker)))
	var raw string
	var known []string
	err = app.db.QueryRow(`SELECT value FROM maintenance WHERE key=?`, key).Scan(&raw)
	if !errors.Is(err, sql.ErrNoRows) && (err != nil || json.Unmarshal([]byte(raw), &known) != nil) {
		return errors.New("invalid discovery journal")
	}
	var current []string
	for _, m := range messages {
		if m.Retain {
			current = append(current, m.Topic)
		}
	}
	var remove []imageupdates.Publication
	for _, topic := range known {
		if slices.Contains(current, topic) {
			continue
		}
		prefix, suffix, ok := strings.Cut(topic, "/device/docklight_"+app.coordinator)
		if !ok || !validDiscoveryPrefix(prefix) || !strings.HasSuffix(suffix, "/config") {
			return errors.New("invalid discovery cleanup topic")
		}
		if tail := strings.TrimSuffix(suffix, "/config"); tail != "" && (!strings.HasPrefix(tail, "_") || !validID(tail)) {
			return errors.New("invalid discovery device")
		}
		remove = append(remove, imageupdates.Publication{Topic: topic, Retain: true})
	}
	union := slices.Clone(known)
	for _, topic := range current {
		if !slices.Contains(known, topic) {
			union = append(union, topic)
		}
	}
	if len(union) != len(known) {
		if err := app.maintenanceValue(key, union); err != nil {
			return err
		}
	}
	send := func(batch []imageupdates.Publication) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !app.coordinatorVerified() {
			return errors.New("coordinator verification lost")
		}
		for _, h := range v.Rows {
			if h.Status == fleetOnline && !app.fleetIdentity(h.ID, h.FleetSnapshot) {
				return errors.New("fleet identity changed")
			}
		}
		return publish(ctx, batch...)
	}
	if err := send(append(remove, messages...)); err != nil {
		app.replayedTopics = nil
		return err
	}
	if len(remove) > 0 {
		if err := app.maintenanceValue(key, current); err != nil {
			return err
		}
	}
	if slices.Equal(current, app.replayedTopics) {
		return nil
	}
	// A broker PUBACK can arrive before Home Assistant subscribes to new state topics.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}
	var states []imageupdates.Publication
	for _, m := range messages {
		if !m.Retain {
			states = append(states, m)
		}
	}
	if err := send(states); err != nil {
		return err
	}
	app.replayedTopics = current
	return nil
}

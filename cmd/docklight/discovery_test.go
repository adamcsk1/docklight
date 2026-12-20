package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"docklight/internal/imageupdates"
)

func TestDiscoveryConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ADMIN_PASSWORD", "test")
	t.Setenv("HOSTS_FILE", filepath.Join(dir, "hosts.yml"))
	t.Setenv("MQTT_FILE", filepath.Join(dir, "mqtt.yml"))
	t.Setenv("SMTP_FILE", os.Getenv("HOSTS_FILE")) // Not SMTP YAML; discovery must ignore it.
	t.Setenv("IMAGE_UPDATES_ENABLED", "false")
	t.Setenv("FLEET_ENABLED", "true")
	t.Setenv("HEALTH_NOTIFICATIONS_ENABLED", "false")
	t.Setenv("HOME_ASSISTANT_DISCOVERY_ENABLED", "true")
	t.Setenv("HOME_ASSISTANT_DISCOVERY_PREFIX", "")
	if err := os.WriteFile(os.Getenv("HOSTS_FILE"), []byte("hosts:\n  - id: pi\n    name: Pi\n    master: true\n    url: https://pi\n    token: "+strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(); err == nil {
		t.Fatal("discovery without MQTT accepted")
	}
	if err := os.WriteFile(os.Getenv("MQTT_FILE"), []byte("broker: ssl://mqtt.example:8883\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := loadConfig(); err != nil || c.DiscoveryPrefix != "homeassistant" || c.HealthNotifications || c.Updates.Enabled {
		t.Fatal("discovery-only startup failed", err)
	}
	for _, invalid := range []string{"home/+", "home/#", "/root", "empty//part"} {
		t.Setenv("HOME_ASSISTANT_DISCOVERY_PREFIX", invalid)
		if _, err := loadConfig(); err == nil {
			t.Fatal("unsafe topic prefix accepted", invalid)
		}
	}
}

func TestDiscoveryDeviceAndState(t *testing.T) {
	f := incidentApp(t)
	f.cfg.DiscoveryPrefix = "demo/homeassistant"
	f.tick(t, "")
	f.host.Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	var batch []imageupdates.Publication
	publish := func(_ context.Context, messages ...imageupdates.Publication) error {
		batch = messages
		return nil
	}
	if err := f.publishDiscovery(t.Context(), f.now, publish); err != nil || len(batch) != 6 {
		t.Fatalf("expected fleet and two devices: %d, %v", len(batch), err)
	}
	ids := map[string]bool{}
	for i := 0; i < len(batch); i += 2 {
		config, state := batch[i], batch[i+1]
		if !config.Retain || state.Retain || !strings.HasPrefix(config.Topic, "demo/homeassistant/device/docklight_") ||
			strings.Contains(string(config.Payload), "command_topic") || strings.Contains(string(config.Payload), "api-remote") {
			t.Fatal("unsafe discovery payload")
		}
		var decoded struct {
			Device     struct{ Identifiers []string }
			Origin     struct{ Name string }
			Components map[string]discoverySensor
			StateTopic string `json:"state_topic"`
		}
		var values map[string]any
		if json.Unmarshal(config.Payload, &decoded) != nil || json.Unmarshal(state.Payload, &values) != nil ||
			len(decoded.Device.Identifiers) != 1 || decoded.Origin.Name != "Docklight" || decoded.StateTopic != state.Topic {
			t.Fatalf("invalid device mapping: %s", config.Payload)
		}
		want := 6
		if i == 0 {
			want = 7
			if values["online"] != float64(1) || values["offline"] != float64(1) || values["problem"] != "ON" {
				t.Fatal("fleet counts", values)
			}
		}
		if len(decoded.Components) != want || values["updates"] != "None" {
			t.Fatal("wrong entities or fabricated update count", values)
		}
		for key, sensor := range decoded.Components {
			if sensor.ExpireAfter != 180 || !strings.Contains(sensor.Template, "value_json."+key) || ids[sensor.UniqueID] ||
				!strings.Contains(sensor.UniqueID, f.coordinator) || values[key] == nil {
				t.Fatal("unstable, missing or non-expiring sensor", sensor)
			}
			ids[sensor.UniqueID] = true
		}
		if i == 4 && (values["connectivity"] != "OFF" || values["running"] != "None" || values["incidents"] != float64(1)) {
			t.Fatal("stale counts advertised as live", values)
		}
	}
	remote := batch[4].Topic
	f.host.Containers[0].ID = "recreated"
	f.host.Status, f.host.Seen = fleetOnline, f.now
	if err := f.publishDiscovery(t.Context(), f.now, publish); err != nil || len(batch) != 6 || batch[4].Topic != remote {
		t.Fatal("container recreation changed a device ID", err)
	}
	f.fleet = nil
	failImageHost(f.App, 1, "offline")
	f.collectFleet(t.Context())
	if err := f.publishDiscovery(t.Context(), time.Now(), publish); err != nil || len(batch) != 6 || batch[4].Topic != remote {
		t.Fatal("offline identity lost across UI restart", err)
	}
	f.verification.Conflict = true
	batch = nil
	if err := f.publishDiscovery(t.Context(), f.now, publish); err != nil || batch != nil {
		t.Fatal("published despite master conflict")
	}
}

func TestDiscoveryStoppedCounts(t *testing.T) {
	a := fleetApp(t)
	a.cfg.DiscoveryPrefix = "homeassistant"
	row := &a.fleet[0]
	for _, status := range []string{"paused", "restarting", "exited", "dead", "created"} {
		c := row.Containers[0]
		c.ID, c.State = status, status
		row.Containers = append(row.Containers, c)
	}
	batch, err := a.discoveryMessages(a.fleetView(nil, time.Now()))
	if err != nil || len(batch) != 6 {
		t.Fatal("expected discovery messages", err)
	}
	var counts struct{ Running, Stopped int }
	if json.Unmarshal(batch[3].Payload, &counts) != nil || counts.Running != 1 || counts.Stopped != 3 {
		t.Fatal("paused or restarting containers counted as stopped", counts)
	}
}

func TestDiscoveryRetriesRetainedCleanup(t *testing.T) {
	a := fleetApp(t)
	a.cfg.DiscoveryPrefix = "homeassistant"
	var messages []imageupdates.Publication
	fail := true
	send := func(_ context.Context, batch ...imageupdates.Publication) error {
		messages = batch
		if fail {
			return errors.New("broker disconnected")
		}
		return nil
	}
	run := func() error { return a.publishDiscovery(t.Context(), time.Now(), send) }
	if run() == nil || len(messages) != 6 {
		t.Fatal("partial publication not reported")
	}
	removed := messages[4].Topic
	a.cfg.Hosts = a.cfg.Hosts[:1]
	a.fleet = a.fleet[:1]
	if run() == nil || len(messages) != 5 || messages[0].Topic != removed || !messages[0].Retain || len(messages[0].Payload) != 0 {
		t.Fatal("missing retained tombstone after interrupted publication")
	}
	fail = false
	if run() != nil || messages[0].Topic != removed || run() != nil || len(messages) != 4 {
		t.Fatal("cleanup not retried until acknowledged")
	}
	a.cfg.DiscoveryPrefix = "custom"
	if run() != nil || len(messages) != 6 || len(messages[0].Payload) != 0 || !strings.HasPrefix(messages[2].Topic, "custom/device/") {
		t.Fatal("discovery prefix migration failed")
	}
}

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"docklight/internal/management"
)

func TestFleetConfig(t *testing.T) {
	t.Setenv("ADMIN_PASSWORD", "test")
	t.Setenv("IMAGE_UPDATES_ENABLED", "false")
	t.Setenv("FLEET_ENABLED", "")
	t.Setenv("FLEET_INTERVAL", "")
	file := filepath.Join(t.TempDir(), "hosts.yml")
	t.Setenv("HOSTS_FILE", file)
	contents := "hosts:\n  - id: pi\n    name: Pi\n    url: https://pi\n    token: " + strings.Repeat("x", 32) + "\n"
	if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := loadConfig(); err != nil || cfg.FleetInterval != 0 {
		t.Fatal("fleet must default off", err)
	}
	t.Setenv("FLEET_ENABLED", "true")
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted missing master")
	}
	if err := os.WriteFile(file, []byte(contents+"    master: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := loadConfig(); err != nil || cfg.FleetInterval != time.Minute {
		t.Fatal("wrong polling default", err)
	}
	t.Setenv("FLEET_INTERVAL", "1ms")
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted unbounded polling")
	}
}

func fleetApp(t *testing.T) *App {
	t.Helper()
	a, _, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	if v := a.checkMaster(t.Context(), false); v.Error != "" {
		t.Fatal(v.Error)
	}
	for i := range a.cfg.Hosts {
		h := &a.cfg.Hosts[i]
		info := a.verification.Infos[h.ID]
		h.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Path != "/v1/fleet" || r.Header.Get("Authorization") != "Bearer "+h.Token {
				t.Error("unexpected fleet request")
			}
			w := httptest.NewRecorder()
			_ = json.NewEncoder(w).Encode(management.FleetSnapshot{
				Version: 1, HostID: info.HostID, NodeID: info.State.NodeID,
				Containers: []management.FleetContainer{{ID: strings.Repeat("a", 64), Name: "api-" + h.ID,
					Project: "web", State: "running", Diagnostics: &management.ContainerDiagnostics{Health: "unhealthy"}}},
			})
			return w.Result(), nil
		})
	}
	a.collectFleet(t.Context())
	return a
}

func TestFleetHostIsolation(t *testing.T) {
	a := fleetApp(t)
	first := a.fleetHosts(time.Now())
	if len(first) != 2 || first[0].Status != fleetOnline || first[1].Status != fleetOnline {
		t.Fatalf("initial snapshots: %+v", first)
	}
	if a.fleetHosts(first[1].Checked.Add(3 * time.Minute))[1].Status != fleetStale {
		t.Fatal("stale snapshot counted as current")
	}
	remote := &a.cfg.Hosts[1]
	saved := remote.client.Transport
	for failure, want := range map[string]string{"tls": fleetUnverified, "authentication": fleetUnverified, "offline": fleetOffline, "legacy": fleetUnsupported, "replacement": fleetUnverified} {
		remote.client.Transport = saved
		switch failure {
		case "legacy":
			remote.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return (&httptest.ResponseRecorder{Code: 404}).Result(), nil
			})
		case "replacement":
			a.verification.Infos["remote"] = management.MaintenanceInfo{HostID: "replacement"}
		default:
			failImageHost(a, 1, failure)
		}
		a.collectFleet(t.Context())
		got := a.fleetHosts(time.Now())
		if got[0].Status != fleetOnline || got[1].Status != want || got[1].Seen != first[1].Seen {
			t.Fatalf("%s: %+v", failure, got)
		}
	}
	a.fleet[1].HostID = a.fleet[0].HostID
	if len(a.fleetHosts(time.Now())) != 1 {
		t.Fatal("duplicate daemon counted twice")
	}
	if err := a.maintenanceValue("conflict", "persisted"); err != nil {
		t.Fatal(err)
	}
	a.collectFleet(t.Context())
	if a.fleetHosts(time.Now())[0].Status != fleetUnverified {
		t.Fatal("durable conflict ignored")
	}
}

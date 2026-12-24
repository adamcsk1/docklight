package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

func (app *App) fleetHosts(now time.Time) []fleetHost {
	return distinctFleetHosts(app.fleetEndpoints(now))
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

func TestFleetRejectsCachedReplacementBeforeNextPoll(t *testing.T) {
	a := fleetApp(t)
	info := a.verification.Infos["remote"]
	info.HostID = "different-docker-daemon"
	a.verification.Infos["remote"] = info
	rows := a.fleetHosts(time.Now())
	if rows[0].Status != fleetOnline || rows[1].Status != fleetUnverified {
		t.Fatal("cached containers attributed to a replacement Docker host")
	}
	a.verifiedAt = time.Now().Add(-3 * time.Minute)
	if a.fleetHosts(time.Now())[0].Status != fleetUnverified {
		t.Fatal("expired ownership still presented as current")
	}
}

func fleetDuringMaintenance(t *testing.T) (*App, []*maintenanceAgent, *[]string) {
	t.Helper()
	a, agents, order := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	skipped := a.cfg.Hosts[1]
	skipped.ID, skipped.client = "skipped", &http.Client{}
	a.cfg.Hosts = append(a.cfg.Hosts, skipped)
	failImageHost(a, 2, "offline")
	v := a.checkMasterSelected(t.Context(), true, map[string]bool{"skipped": true}, []string{"remote", "skipped"})
	run, err := a.preflight(v, nil)
	if err != nil || !a.saveRun(run) {
		t.Fatal("cannot start maintenance", err)
	}
	if run := tickMaintenance(t, a, 1); len(run.Hosts) != 1 || !run.Hosts[0].Locked || len(run.Skipped) != 1 {
		t.Fatal("expected one locked target and one skipped host")
	}
	return a, agents, order
}

func TestFleetStalledRenewalKeepsOtherHostsMonitored(t *testing.T) {
	a, _, order := fleetDuringMaintenance(t)
	failImageHost(a, 1, "offline")
	a.verifiedAt = time.Now().Add(-3 * time.Minute)
	if stalled := tickMaintenance(t, a, 1); stalled.Stalled == 0 || stalled.Status != "running" || len(*order) != 1 {
		t.Fatal("renewal failure did not stall maintenance")
	}
	a.collectFleet(t.Context())
	if a.fleet[0].Status != fleetOnline || a.fleet[2].Status != fleetOffline {
		t.Fatal("failed renewal stopped unrelated monitoring", a.fleet[0].Status, a.fleet[2].Status)
	}
	failImageHost(a, 0, "authentication")
	tickMaintenance(t, a, 1)
	if a.coordinatorVerified() {
		t.Fatal("failed master verification left monitoring authorized")
	}
}

func TestFleetDiscoveryTimeoutKeepsOtherHostsMonitored(t *testing.T) {
	a, agents, order := fleetDuringMaintenance(t)
	for i, agent := range agents {
		a.cfg.Hosts[i].client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// A successful renewal leaves less than the discovery deadline in this tick.
			if i == 1 && r.Method == "POST" {
				time.Sleep(12 * time.Second)
			}
			if r.URL.Query().Has("discovery") {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			w := httptest.NewRecorder()
			agent.serve(w, r)
			return w.Result(), nil
		})
	}
	synctest.Test(t, func(t *testing.T) {
		a.verifiedAt = time.Now().Add(-75 * time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.maintenanceTick(t.Context())
		}()
		// Discovery expires at 40s. The fallback registration takes another 12s.
		time.Sleep(41 * time.Second)
		a.collectFleet(t.Context())
		if a.fleet[0].Status != fleetOnline || a.fleet[2].Status != fleetOffline {
			t.Error("monitoring stopped during fallback", a.fleet[0].Status, a.fleet[2].Status)
		}
		if a.imageUpdateHostAllowed("remote", "") {
			t.Error("timed-out route retained ownership")
		}
		time.Sleep(5 * time.Second)
		if a.coordinatorVerified() {
			t.Error("timed-out discovery extended ownership")
		}
		<-done
		run, err := a.loadMaintenance()
		if err != nil || run == nil || run.Stalled == 0 || run.Status != "running" || !strings.Contains(run.Message, "maintenance verification timed out") || len(*order) != 1 {
			t.Fatal("expected discovery to time out without advancing maintenance", run, err)
		}
		a.collectFleet(t.Context())
		if a.fleet[0].Status != fleetOnline || a.fleet[2].Status != fleetOffline {
			t.Fatal("timed-out discovery stopped unrelated monitoring", a.fleet[0].Status, a.fleet[2].Status)
		}
	})
}

func TestFleetMovedAliasStopsSharingItsFormerSnapshot(t *testing.T) {
	a := fleetApp(t)
	// The last poll saw two aliases. Ownership now places remote on a separate daemon.
	a.fleet[1].FleetSnapshot = a.fleet[0].FleetSnapshot
	remote := a.verification.Infos["remote"]
	check := func(status string) {
		t.Helper()
		rows := a.fleetHosts(time.Now())
		if len(rows) != 2 || rows[0].Status != fleetOnline || rows[1].Status != status ||
			rows[1].HostID != remote.HostID || rows[1].NodeID != remote.State.NodeID ||
			!rows[1].Seen.IsZero() || len(rows[1].Containers) != 0 {
			t.Fatalf("moved alias still attributed to its former host: %+v", rows)
		}
	}
	check(fleetUnverified)
	if len(a.fleet[1].Containers) == 0 {
		t.Fatal("reading the dashboard mutated the shared snapshot")
	}
	a.fleet[1].Status = fleetOffline
	check(fleetUnverified)
	failImageHost(a, 1, "offline")
	a.collectFleet(t.Context())
	delete(a.verification.Infos, "remote")
	delete(a.verification.VerifiedHosts, "remote")
	check(fleetOffline)
}

func TestFleetMovedAliasWithFailedRegistration(t *testing.T) {
	a, _, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	failImageHost(a, 1, "registration")
	v := a.checkMaster(t.Context(), false)
	if !v.VerifiedHosts["main"] || v.Infos["remote"].HostID == "" || v.VerifiedHosts["remote"] {
		t.Fatal("expected a known but unregistered replacement")
	}
	// Both routes used to reach main. Only the moved route still responds.
	main := v.Infos["main"]
	now := time.Now()
	for _, h := range a.cfg.Hosts {
		a.fleet = append(a.fleet, fleetHost{hostView: hostView{h.ID, h.Name}, Checked: now, Seen: now, Status: fleetOnline,
			FleetSnapshot: management.FleetSnapshot{HostID: main.HostID, NodeID: main.State.NodeID}})
	}
	a.fleet[0].Status = fleetOffline
	rows := a.fleetHosts(now)
	if len(rows) != 2 || rows[0].Status != fleetOffline || rows[1].Status != fleetUnverified ||
		rows[1].HostID != "" || rows[1].NodeID != "" || !rows[1].Seen.IsZero() {
		t.Fatalf("failed registration masked an outage or authorized the replacement: %+v", rows)
	}
}

func TestFleetSnapshotDisprovesAliasBeforeMaintenance(t *testing.T) {
	a := fleetApp(t)
	replacement := a.verification.Infos["remote"]
	// Both routes used to reach main. Only the fleet request sees the move.
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	a.fleet[1].FleetSnapshot = a.fleet[0].FleetSnapshot
	failImageHost(a, 0, "offline")
	normal := a.cfg.Hosts[1].client.Transport
	for poll := range 2 {
		if poll == 1 {
			failImageHost(a, 1, "authentication")
		}
		a.collectFleet(t.Context())
		rows := a.fleetHosts(time.Now())
		if len(rows) != 2 || rows[0].Status != fleetOffline || rows[1].Status != fleetUnverified ||
			rows[1].HostID != "" || rows[1].NodeID != "" || !rows[1].Seen.IsZero() || len(rows[1].Containers) != 0 {
			t.Fatal("contradicted alias still grouped with its former daemon", rows)
		}
	}
	a.cfg.Hosts[1].client.Transport = normal
	a.verification.Infos["remote"] = replacement
	a.verification.checkID = a.verificationID.Add(1)
	a.collectFleet(t.Context())
	if row := a.fleetHosts(time.Now())[1]; row.Status != fleetOnline || row.HostID != replacement.HostID {
		t.Fatal("verified replacement did not resume collection", row)
	}
}

func TestFleetIdentityRevertsBeforeNextSnapshot(t *testing.T) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	infos := a.checkMaster(t.Context(), false).Infos
	original := infos["remote"]
	duringRead := false
	revert := func() {
		other := original
		if duringRead {
			other.State.NodeID = infos["main"].State.NodeID
		} else {
			other.HostID = "different-daemon"
		}
		for _, info := range []management.MaintenanceInfo{other, original} {
			agents[1].mu.Lock()
			agents[1].info.HostID, agents[1].info.State.NodeID = info.HostID, info.State.NodeID
			agents[1].mu.Unlock()
			if v := a.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
				t.Error("maintenance did not observe the identity change", v.Error)
			}
		}
	}
	h := &a.cfg.Hosts[1]
	normal := h.client.Transport
	h.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := normal.RoundTrip(r)
		if duringRead && r.URL.Path == "/v1/fleet" {
			revert()
		}
		return response, err
	})
	for _, overlap := range []bool{false, true} {
		duringRead = false
		a.collectFleet(t.Context())
		if row := a.fleetHosts(time.Now())[1]; row.Status != fleetOnline || row.HostID != original.HostID {
			t.Fatal("fresh verified reading did not restore the route", row)
		}
		if overlap {
			duringRead = true
			a.collectFleet(t.Context())
		} else {
			revert()
		}
		if row := a.fleetHosts(time.Now())[1]; row.Status != fleetUnverified || !row.Seen.IsZero() {
			t.Errorf("overlap=%t: old snapshot survived an identity change: %+v", overlap, row)
		}
	}
}

func TestFleetVerifiedAliasAfterIdentityChange(t *testing.T) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	infos := a.checkMaster(t.Context(), false).Infos
	a.collectFleet(t.Context())
	main := infos["main"]
	agents[1].mu.Lock()
	agents[1].info.HostID, agents[1].info.State.NodeID = main.HostID, main.State.NodeID
	agents[1].mu.Unlock()
	if v := a.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
		t.Fatal(v.Error)
	}
	// Only the new alias responds, but Docker inspection returns HTTP 502.
	failImageHost(a, 0, "offline")
	agents[1].mu.Lock()
	agents[1].offline = true
	agents[1].mu.Unlock()
	a.collectFleet(t.Context())
	rows := a.fleetHosts(time.Now())
	if len(rows) != 1 || rows[0].Status != fleetUnavailable || rows[0].HostID != main.HostID ||
		rows[0].NodeID != main.State.NodeID || !rows[0].Seen.IsZero() || rows[0].Containers != nil {
		t.Fatalf("verified alias lost reachability or retained old readings: %+v", rows)
	}
}

func TestFleetFreshVerificationAfterContradictorySnapshot(t *testing.T) {
	for _, initial := range []string{"same generation", "new generation", "unknown route"} {
		t.Run(initial, func(t *testing.T) { checkContradictorySnapshot(t, initial) })
	}
}

func TestFleetVerificationSpansRepeatedSnapshot(t *testing.T) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	a.checkMaster(t.Context(), false)
	a.collectFleet(t.Context())
	agents[1].mu.Lock()
	agents[1].info.HostID = "replacement"
	agents[1].mu.Unlock()
	a.collectFleet(t.Context())

	// A slower ownership check spans another poll of the same replacement.
	h := &a.cfg.Hosts[1]
	normal := h.client.Transport
	h.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := normal.RoundTrip(r)
		if r.Method == "GET" && r.URL.Path == "/v1/maintenance" {
			a.collectFleet(t.Context())
		}
		return response, err
	})
	if v := a.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
		t.Fatal(v.Error)
	}
	a.collectFleet(t.Context())
	if row := a.fleet[1]; row.Status != fleetOnline || row.HostID != "replacement" {
		t.Fatal("a repeated snapshot blocked fresh ownership", row)
	}
}

func checkContradictorySnapshot(t *testing.T, initial string) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	main := agents[0].info
	h := &a.cfg.Hosts[1]
	normal := h.client.Transport
	switch initial {
	case "same generation":
		agents[1].info.HostID, agents[1].info.State.NodeID = main.HostID, main.State.NodeID
	case "unknown route":
		failImageHost(a, 1, "offline")
	}
	a.checkMaster(t.Context(), false)
	a.collectFleet(t.Context())

	// The check sees main but finishes after Fleet sees a different identity.
	agents[1].mu.Lock()
	agents[1].info.HostID, agents[1].info.State.NodeID = main.HostID, main.State.NodeID
	agents[1].mu.Unlock()
	h.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response, err := normal.RoundTrip(r)
		if r.Method == "GET" && r.URL.Path == "/v1/maintenance" {
			agents[1].mu.Lock()
			agents[1].info.HostID = "temporary"
			agents[1].mu.Unlock()
			a.collectFleet(t.Context())
			agents[1].mu.Lock()
			agents[1].info.HostID = main.HostID
			agents[1].mu.Unlock()
		}
		return response, err
	})
	a.checkMaster(t.Context(), false)
	h.client.Transport = normal
	if rows := a.fleetHosts(time.Now()); len(rows) != 2 || rows[1].HostID != "" || !rows[1].Seen.IsZero() {
		t.Fatal("old verification reattached a contradicted route")
	}
	// The original agent answers again before a new ownership check starts.
	a.collectFleet(t.Context())
	if row := a.fleet[1]; row.Status != fleetUnverified || row.HostID != "" || !row.Seen.IsZero() {
		t.Fatal("old verification authorized a returning agent", row)
	}
	if v := a.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
		t.Fatal(v.Error)
	}
	failImageHost(a, 0, "offline")
	agents[1].mu.Lock()
	agents[1].offline = true // The alias responds with HTTP 502.
	agents[1].mu.Unlock()
	a.collectFleet(t.Context())
	rows := a.fleetHosts(time.Now())
	if len(rows) != 1 || rows[0].Status != fleetUnavailable || rows[0].HostID != main.HostID || !rows[0].Seen.IsZero() {
		t.Fatal("fresh ownership did not restore reachability without old readings", rows)
	}
}

func TestFleetSlowSnapshotIsNotAnOutage(t *testing.T) {
	a := fleetApp(t)
	seen := a.fleet[1].Seen
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	h := &a.cfg.Hosts[1]
	h.URL = server.URL
	h.client.Transport = &http.Transport{ResponseHeaderTimeout: 100 * time.Millisecond}
	a.collectFleet(t.Context())
	if row := a.fleetHosts(time.Now())[1]; row.Status != fleetUnavailable || row.Seen != seen {
		t.Fatalf("slow connected agent: status %q, last seen %v", row.Status, row.Seen)
	}
}

func TestFleetTLSHandshakeIsNotAnOutage(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		a := fleetApp(t)
		release := make(chan struct{})
		server := httptest.NewUnstartedServer(nil)
		server.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			if stalled {
				<-release
			}
			return nil, errors.New("handshake refused")
		}}
		server.StartTLS()
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		h := &a.cfg.Hosts[1]
		h.URL = server.URL
		if !stalled {
			h.URL = strings.Replace(h.URL, "https:", "HTTPS:", 1)
		}
		if err := configureHosts(a.cfg.Hosts[1:]); err != nil {
			t.Fatal(err)
		}
		transport := h.client.Transport.(*http.Transport)
		if stalled {
			if transport.TLSHandshakeTimeout <= 0 || transport.TLSHandshakeTimeout >= 15*time.Second {
				t.Fatal("direct TLS handshake must end before the fleet deadline")
			}
			transport.TLSHandshakeTimeout = 100 * time.Millisecond
		}
		if got := a.readFleet(t.Context(), h, &fleetHost{}); got != fleetUnverified {
			t.Fatalf("stalled=%t: TLS failure classified as %s", stalled, got)
		}
		if err := h.maintenanceCall(t.Context(), "GET", "/v1/maintenance", nil, nil, nil); !errors.Is(err, errMaintenanceTLS) {
			t.Fatalf("stalled=%t: maintenance verification: %v", stalled, err)
		}
		if !stalled {
			server.Close()
			if got := a.readFleet(t.Context(), h, &fleetHost{}); got != fleetOffline {
				t.Fatalf("connection refusal classified as %s", got)
			}
		}
	}
}

func TestFleetAliasBeforeFirstSnapshot(t *testing.T) {
	a := fleetApp(t)
	a.fleet = nil
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	failImageHost(a, 1, "offline")
	a.collectFleet(t.Context())
	if rows := a.fleetHosts(time.Now()); len(rows) != 1 || rows[0].ID != "main" || rows[0].Status != fleetOnline {
		t.Fatalf("failed first read duplicated a verified alias: %+v", rows)
	}
	if row := a.fleet[1]; row.Status != fleetOffline || !row.Seen.IsZero() || row.Containers != nil {
		t.Fatal("maintenance identity counted as a snapshot")
	}

	a.fleet = nil
	delete(a.verification.VerifiedHosts, "remote")
	a.collectFleet(t.Context())
	if rows := a.fleetHosts(time.Now()); len(rows) != 2 || rows[1].HostID != "" {
		t.Fatal("unverified maintenance identity merged unrelated routes")
	}
}

func TestFleetOfflineRequiresAllAliasesOffline(t *testing.T) {
	a := fleetApp(t)
	a.fleet[1].FleetSnapshot = a.fleet[0].FleetSnapshot
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	for _, tc := range []struct{ first, second, want string }{
		{fleetOffline, fleetUnverified, fleetUnverified},
		{fleetOffline, fleetUnavailable, fleetUnavailable},
		{fleetOffline, fleetUnsupported, fleetUnsupported},
		{fleetOffline, fleetStale, fleetStale},
		{fleetOffline, fleetOffline, fleetOffline},
		{fleetUnverified, fleetOnline, fleetOnline},
	} {
		for range 2 {
			a.fleet[0].Status, a.fleet[1].Status = tc.first, tc.second
			if rows := a.fleetHosts(time.Now()); len(rows) != 1 || rows[0].Status != tc.want {
				t.Fatalf("aliases %q and %q: want one %q host, got %+v", tc.first, tc.second, tc.want, rows)
			}
			tc.first, tc.second = tc.second, tc.first
		}
	}
}

func TestFleetCancellationBoundsInFlightReads(t *testing.T) {
	a := fleetApp(t)
	var active atomic.Int32
	ready := make(chan struct{}, 10)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 15*time.Second {
			t.Error("missing host deadline")
		}
		n := active.Add(1)
		defer active.Add(-1)
		if n > 4 {
			t.Error("exceeded four simultaneous reads")
		}
		ready <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	for len(a.cfg.Hosts) < 8 {
		a.cfg.Hosts = append(a.cfg.Hosts, a.cfg.Hosts[1])
	}
	for i := range a.cfg.Hosts {
		a.cfg.Hosts[i].client = &http.Client{Transport: transport}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); a.collectFleet(ctx) }()
	for range 4 {
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			t.Fatal("a hanging host blocked other requests")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown blocked on agent reads")
	}
	if active.Load() != 0 || len(a.fleet) != 2 || a.fleet[0].Status != fleetOnline {
		t.Fatal("unbounded reads or interrupted cycle published")
	}
}

package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"docklight/internal/management"
)

type incidentFixture struct {
	*App
	tracker incidentTracker
	now     time.Time
	host    *fleetHost
	c       *management.FleetContainer
}

func incidentApp(t *testing.T) *incidentFixture {
	a := fleetApp(t)
	for _, row := range a.fleet {
		row.Containers[0].Diagnostics.Health = "healthy"
	}
	return &incidentFixture{App: a, now: time.Now().UTC(), host: &a.fleet[1], c: &a.fleet[1].Containers[0]}
}

func (f *incidentFixture) sample() error {
	f.now = f.now.Add(time.Minute)
	for i := range f.fleet {
		f.fleet[i].Checked = f.now
		if f.fleet[i].Status == fleetOnline {
			f.fleet[i].Seen = f.now
		}
	}
	return f.checkIncidents(&f.tracker, f.now)
}

func (f *incidentFixture) tick(t *testing.T, want string) incidentState {
	t.Helper()
	if err := f.sample(); err != nil {
		t.Fatal(err)
	}
	state, _, err := f.loadIncidents()
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, i := range state.Active {
		kinds = append(kinds, i.Kind)
	}
	if strings.Join(kinds, ",") != want {
		t.Fatalf("at %v got %v, want %s", f.now, kinds, want)
	}
	return state
}

func TestIncidentOfflineAndRecovery(t *testing.T) {
	f := incidentApp(t)
	f.tick(t, "")
	f.host.Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.host.Status = fleetUnverified
	f.tick(t, "")
	f.host.Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	f.tracker = incidentTracker{}
	f.host.Status = fleetOnline
	f.tick(t, hostOffline)
	f.host.Status = fleetUnavailable
	f.tick(t, hostOffline)
	f.host.Status = fleetOnline
	f.tick(t, hostOffline)
	if state := f.tick(t, ""); len(state.History) != 1 || state.History[0].Resolved != f.now {
		t.Fatal("missing recovery")
	}
	f.now = f.now.Add(31 * 24 * time.Hour)
	if len(f.tick(t, "").History) != 0 {
		t.Fatal("old history retained")
	}
}

func TestIncidentUnhealthyAndReplacement(t *testing.T) {
	f := incidentApp(t)
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, unhealthy)
	f.host.Status = fleetOffline
	f.tick(t, unhealthy)
	f.host.Status = fleetOnline
	f.c.Diagnostics.Health = "starting"
	f.tick(t, unhealthy)
	f.tick(t, unhealthy)
	f.c.Diagnostics.Health = "healthy"
	f.tick(t, unhealthy)
	f.tick(t, "")
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, unhealthy)
	f.c.ID = "new"
	if len(f.tick(t, "").History) != 1 {
		t.Fatal("replacement reported recovery")
	}
	f.c.OneOff = true
	f.tick(t, "")
	f.tick(t, "")
	f.c.OneOff, f.c.Excluded = false, true
	f.tick(t, "")
	f.tick(t, "")
}

func TestIncidentWaitsForChangedEndpoint(t *testing.T) {
	for _, resume := range []string{"same agent", "different agent", "different daemon"} {
		t.Run(resume, func(t *testing.T) {
			f := incidentApp(t)
			f.c.Diagnostics.Health = "unhealthy"
			f.tick(t, "")
			before := f.tick(t, unhealthy)
			original := before.Hosts["remote"]
			snapshot := f.host.FleetSnapshot
			f.cfg.Hosts[1].URL = "https://new.example"
			f.tracker = incidentTracker{}
			f.host.FleetSnapshot = management.FleetSnapshot{}
			for _, status := range []string{fleetUnverified, fleetOffline, fleetOffline, fleetOffline} {
				f.host.Status = status
				state := f.tick(t, unhealthy)
				if state.Hosts["remote"] != original || len(state.History) != 0 {
					t.Fatal("unverified route changed the binding or reported a recovery")
				}
				for key, i := range before.Active {
					if state.Active[key].ID != i.ID {
						t.Fatal("unverified route lost the original incident")
					}
				}
			}
			f.host.Status, f.host.FleetSnapshot = fleetOnline, snapshot
			f.c.Diagnostics.Health = "healthy"
			if resume != "same agent" {
				info := f.verification.Infos["remote"]
				if resume == "different agent" {
					info.State.NodeID, f.host.NodeID = "other", "other"
				} else {
					info.HostID, f.host.HostID = "other", "other"
				}
				f.verification.Infos["remote"] = info
				if state := f.tick(t, ""); len(state.History) != 0 {
					t.Fatal("replacement reported recovery for the old host")
				}
				return
			}
			f.tick(t, unhealthy)
			state := f.tick(t, "")
			if len(state.History) != 1 || state.Hosts["remote"].Endpoint != f.cfg.Hosts[1].monitorEndpoint() {
				t.Fatal("verified route did not resume recovery")
			}
		})
	}
}

func TestIncidentExitAndMaintenance(t *testing.T) {
	for _, tc := range []struct {
		code int
		oom  bool
		want string
	}{{137, true, oomKilled}, {137, false, exited}, {0, false, ""}} {
		f := incidentApp(t)
		f.c.State = "exited"
		f.c.Diagnostics.ExitCode, f.c.Diagnostics.OOMKilled = &tc.code, tc.oom
		f.tick(t, "")
		f.c.State = "running"
		f.tick(t, "")
		f.c.State = "exited"
		f.host.LastOperation = "stop"
		f.tick(t, "")
		f.c.State = "running"
		f.tick(t, "")
		f.c.State, f.host.Busy = "exited", true
		f.tick(t, "")
		f.host.Busy = false
		f.tick(t, "")
		f.c.State = "running"
		f.tick(t, "")
		f.c.State = "exited"
		f.tick(t, tc.want)
		f.tick(t, tc.want)
		f.c.State = "running"
		f.tick(t, tc.want)
		f.tick(t, "")
	}
}

func TestIncidentCrashAfterMissedPolls(t *testing.T) {
	for _, tc := range []struct {
		name, status, operation, want string
		oom                           bool
		delay                         time.Duration
	}{
		{"exit", fleetOffline, "", exited, false, 0},
		{"OOM", fleetUnavailable, "", oomKilled, true, 0},
		{"long gap", fleetUnavailable, "", exited, false, 15 * time.Minute},
		{"managed stop", fleetOffline, "stop", "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := incidentApp(t)
			f.tick(t, "")
			f.host.Status = tc.status
			f.now = f.now.Add(tc.delay)
			f.tick(t, "")
			f.host.Status, f.host.LastOperation = fleetOnline, tc.operation
			f.c.State = "exited"
			f.c.Diagnostics.ExitCode, f.c.Diagnostics.OOMKilled = new(137), tc.oom
			f.tick(t, tc.want)
			f.tick(t, tc.want)
		})
	}
}

func TestIncidentCrashSurvivesFailedWrite(t *testing.T) {
	for _, kind := range []string{exited, oomKilled} {
		t.Run(kind, func(t *testing.T) {
			f := incidentApp(t)
			f.tick(t, "")
			if _, err := f.db.Exec(`CREATE TRIGGER block_health BEFORE INSERT ON maintenance
				WHEN NEW.key = 'health' BEGIN SELECT RAISE(FAIL, 'disk unavailable'); END`); err != nil {
				t.Fatal(err)
			}
			f.c.State = "exited"
			f.c.Diagnostics.ExitCode, f.c.Diagnostics.OOMKilled = new(137), kind == oomKilled
			if err := f.sample(); err == nil {
				t.Fatal("incident write failure hidden")
			}
			opened := f.now
			if state, _, err := f.loadIncidents(); err != nil || len(state.Active) != 0 {
				t.Fatal("uncommitted incident visible to delivery", err)
			}
			if err := f.sample(); err == nil {
				t.Fatal("pending write not retried")
			}
			// The crash may no longer be visible when persistence recovers.
			f.c.State, f.c.Diagnostics.OOMKilled = "running", false
			if _, err := f.db.Exec(`DROP TRIGGER block_health`); err != nil {
				t.Fatal(err)
			}
			f.tick(t, kind)
			state := f.tick(t, "")
			if len(state.History) != 1 || !state.History[0].Opened.Equal(opened) {
				t.Fatal("lost or duplicated original crash", state.History)
			}
		})
	}
}

func TestIncidentReadFailureBreaksStreaksButKeepsExitEvidence(t *testing.T) {
	f := incidentApp(t)
	f.fleet[0].Containers[0].Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	if err := f.maintenanceValue("run", "unreadable"); err != nil {
		t.Fatal(err)
	}
	if err := f.sample(); err == nil {
		t.Fatal("unavailable maintenance state ignored")
	}
	if _, err := f.db.Exec(`DELETE FROM maintenance WHERE key='run'`); err != nil {
		t.Fatal(err)
	}
	f.c.State, f.c.Diagnostics.ExitCode = "exited", new(1)
	f.tick(t, exited)
}

func TestIncidentStartupRetriesUnavailableBindings(t *testing.T) {
	f := incidentApp(t)
	saved := f.tick(t, "")
	if _, err := f.db.Exec(`DELETE FROM maintenance WHERE key='health_agents'`); err != nil {
		t.Fatal(err)
	}
	if err := f.maintenanceValue("health", "unreadable"); err != nil {
		t.Fatal(err)
	}
	verification := f.verification
	f.restartUI(t)
	f.verification, f.verifiedAt = verification, time.Now()
	delete(f.verification.VerifiedHosts, "remote")
	delete(f.verification.Infos, "remote")
	failImageHost(f.App, 1, "offline")
	f.collectFleet(t.Context())
	if len(f.fleet) != 2 || f.fleet[0].Status != fleetOnline {
		t.Fatal("unavailable bindings blocked a healthy host")
	}
	if err := f.maintenanceValue("health", saved); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"", "", hostOffline} {
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		f.tick(t, want)
	}
}

func TestIncidentOutageAfterDelayedStartup(t *testing.T) {
	for _, mode := range []string{"missing checkpoint", "fresh snapshot during retry", "snapshot before retry", "offline during retry"} {
		t.Run(mode, func(t *testing.T) {
			f := delayedStartup(t, mode)
			binding := f.tick(t, "").Hosts["remote"]
			if row := f.fleet[1]; row.Status != fleetOffline || row.HostID != binding.Docker ||
				row.NodeID != binding.Node || row.generation != binding.Generation || binding.Endpoint == "" {
				t.Fatal("lost the verified route on the first offline poll", row, binding)
			}
			for _, want := range []string{"", hostOffline} {
				f.collectFleet(t.Context())
				f.tick(t, want)
			}
		})
	}
}

// Return the first offline poll ready for incident evaluation.
func delayedStartup(t *testing.T, mode string) *incidentFixture {
	t.Helper()
	fresh := mode == "fresh snapshot during retry"
	before := mode == "snapshot before retry" || mode == "offline during retry"
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	f := &incidentFixture{App: a, now: time.Now().UTC()}
	observe := func(docker string) {
		t.Helper()
		agents[1].mu.Lock()
		agents[1].info.HostID = docker
		agents[1].mu.Unlock()
		if v := f.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
			t.Fatal("remote verification failed", v.Error)
		}
	}
	observe("original")
	old := f.lastAgents["remote"]
	if fresh || before {
		observe("replacement")
	}
	f.collectFleet(t.Context())
	saved := f.tick(t, "")
	if fresh {
		if err := f.maintenanceValue("health_agents", map[string]fleetAgent{"remote": old}); err != nil {
			t.Fatal(err)
		}
	} else if _, err := f.db.Exec(`DELETE FROM maintenance WHERE key='health_agents'`); err != nil {
		t.Fatal(err)
	}
	if err := f.maintenanceValue("health", "unreadable"); err != nil {
		t.Fatal(err)
	}
	f.restartUI(t)
	disconnect := func() {
		failImageHost(f.App, 1, "offline")
		f.checkMaster(t.Context(), false)
	}
	if !before {
		observe("original")
	}
	if fresh || before {
		observe("replacement")
	} else {
		// The original agent disconnected before it could supply a new snapshot.
		disconnect()
	}
	f.collectFleet(t.Context())
	if before {
		// The verified agent disconnects while the newer binding is still unreadable.
		if row := f.fleet[1]; row.Status != fleetOnline || row.generation >= saved.Hosts["remote"].Generation {
			t.Fatal("expected a verified snapshot behind the saved generation", row)
		}
		if err := f.sample(); err == nil {
			t.Fatal("expected the first incident read to fail")
		}
		disconnect()
		if mode == "offline during retry" {
			// SQLite recovers after the first failed connection, before incident evaluation.
			f.collectFleet(t.Context())
		}
	}
	if err := f.maintenanceValue("health", saved); err != nil {
		t.Fatal(err)
	}
	if fresh {
		published := f.fleet
		generation := saved.Hosts["remote"].Generation
		if published[1].Status != fleetOnline || published[1].generation != generation {
			t.Fatal("expected a verified snapshot with a reused generation")
		}
		binding := f.tick(t, "").Hosts["remote"]
		if published[1].generation != generation || binding.Generation <= generation || binding.Endpoint == "" {
			t.Fatal("expected an independent, verified binding for the new generation", binding)
		}
		if row := f.fleetEndpoints(f.now)[1]; row.Status != fleetOnline || row.HostID != "replacement" {
			t.Fatal("lost the verified snapshot during reconciliation", row.Status, row.HostID)
		}
		disconnect()
	}
	if mode != "offline during retry" {
		f.collectFleet(t.Context())
	}
	return f
}

func TestIncidentBindingReadRecoversDuringFirstPoll(t *testing.T) {
	f := incidentApp(t)
	saved := f.tick(t, "")
	f.fleet, f.tracker = nil, incidentTracker{}
	failImageHost(f.App, 1, "offline")
	if err := f.maintenanceValue("health", "unreadable"); err != nil {
		t.Fatal(err)
	}
	f.collectFleet(t.Context())
	// Maintenance saw the original identity. SQLite recovers before incident evaluation.
	if err := f.maintenanceValue("health", saved); err != nil {
		t.Fatal(err)
	}
	f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
	if got := f.tick(t, "").Hosts["remote"]; got != saved.Hosts["remote"] {
		t.Fatal("a temporary read failure revoked the matching binding", got)
	}
	delete(f.verification.Infos, "remote")
	delete(f.verification.VerifiedHosts, "remote")
	for _, want := range []string{"", hostOffline} {
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		f.tick(t, want)
	}
}

func TestIncidentRouteRenamedWhileOffline(t *testing.T) {
	t.Run("offline", func(t *testing.T) { checkOfflineRename(t, false) })
	t.Run("after identity mismatch", func(t *testing.T) { checkOfflineRename(t, true) })
}

func checkOfflineRename(t *testing.T, mismatch bool) {
	f := incidentApp(t)
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	before := f.tick(t, unhealthy)
	info := f.verification.Infos["remote"]
	if mismatch {
		f.verification.Infos["remote"] = f.verification.Infos["main"]
		delete(f.verification.VerifiedHosts, "remote")
		f.tick(t, unhealthy)
	}
	delete(f.verification.Infos, "remote")
	delete(f.verification.VerifiedHosts, "remote")
	normal := f.cfg.Hosts[1].client.Transport
	failImageHost(f.App, 1, "offline")
	for _, id := range []string{"renamed", "renamed", "remote", "renamed"} {
		f.cfg.Hosts[1].ID = id
		f.fleet, f.tracker = nil, incidentTracker{}
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		for range 3 {
			f.tick(t, unhealthy)
		}
	}
	f.cfg.Hosts[1].client.Transport = normal
	f.verification.Infos["renamed"], f.verification.VerifiedHosts["renamed"] = info, true
	f.collectFleet(t.Context())
	for _, row := range f.fleet {
		row.Containers[0].Diagnostics.Health = "healthy"
	}
	f.tick(t, unhealthy)
	after := f.tick(t, "")
	for _, i := range before.Active {
		if len(after.History) != 1 || after.History[0].Host != "renamed" || after.History[0].ID != i.ID {
			t.Fatal("renaming the same route lost its incident", after.History)
		}
	}
}

func TestIncidentOfflineRenameWithReusedID(t *testing.T) {
	t.Run("new ID", func(t *testing.T) { checkReusedID(t, false) })
	t.Run("swap existing IDs", func(t *testing.T) { checkReusedID(t, true) })
}

func checkReusedID(t *testing.T, swap bool) {
	f := incidentApp(t)
	if swap {
		f.addAlias()
		f.fleet[2].FleetSnapshot, f.verification.Infos["alias"] = f.fleet[0].FleetSnapshot, f.verification.Infos["main"]
	}
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	before := f.tick(t, unhealthy)
	original, info := f.host.FleetSnapshot, f.verification.Infos["remote"]
	// The original address is offline under a new ID. The old ID now reaches main.
	if !swap {
		f.addAlias()
		f.cfg.Hosts[2].URL = f.cfg.Hosts[0].URL
	}
	f.cfg.Hosts[1].URL, f.cfg.Hosts[2].URL = f.cfg.Hosts[2].URL, f.cfg.Hosts[1].URL
	f.fleet[1].FleetSnapshot, f.verification.Infos["remote"] = f.fleet[0].FleetSnapshot, f.verification.Infos["main"]
	f.fleet[2].FleetSnapshot, f.fleet[2].Status = management.FleetSnapshot{}, fleetOffline
	delete(f.verification.Infos, "alias")
	delete(f.verification.VerifiedHosts, "alias")
	for range 3 {
		saved := f.tick(t, unhealthy).Hosts["alias"]
		if saved.Endpoint != "" || saved.PendingEndpoint != before.Hosts["remote"].Endpoint {
			t.Fatal("renamed route must retain only the pending address", saved)
		}
	}
	f.verification.Infos["alias"], f.verification.VerifiedHosts["alias"] = info, true
	f.fleet[2].FleetSnapshot, f.fleet[2].Status = original, fleetOnline
	f.c.Diagnostics.Health = "healthy"
	f.tick(t, unhealthy)
	after := f.tick(t, "")
	for _, i := range before.Active {
		if len(after.History) != 1 || after.History[0].ID != i.ID || after.History[0].Host != "alias" {
			t.Fatal("the original incident did not recover on the renamed route", after.History)
		}
	}
}

func (f *incidentFixture) delayedSibling(t *testing.T, delay time.Duration) {
	t.Helper()
	f.host.Checked, f.host.Seen = f.now, f.now
	end := f.now.Add(delay)
	f.fleet[0].Checked, f.fleet[0].Seen = end, end
	if err := f.checkIncidents(&f.tracker, end); err != nil {
		t.Fatal(err)
	}
	f.now = end
}

func TestIncidentRestartWindowUsesHostTime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, next time.Duration
		want        int
	}{
		{"inside", time.Second, 12 * time.Second, 1},
		{"boundary", 5 * time.Second, 12 * time.Second, 1},
		{"outside", 12 * time.Second, time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := incidentApp(t)
			f.cfg.FleetInterval = 9*time.Minute + 55*time.Second
			f.delayedSibling(t, tc.first)
			f.now = f.now.Add(f.cfg.FleetInterval)
			f.c.Diagnostics.RestartCount = 3
			f.delayedSibling(t, tc.next)
			state, _, err := f.loadIncidents()
			if err != nil || len(state.Active) != tc.want {
				t.Fatalf("want %d restart loops, got %v: %v", tc.want, state.Active, err)
			}
			for _, i := range state.Active {
				if i.Kind != restartLoop || !i.LastRestart.Equal(f.host.Checked) {
					t.Fatal("restart did not use the host observation time", i)
				}
			}
		})
	}
}

func TestIncidentRestartQuietWindowUsesHostTime(t *testing.T) {
	f := incidentApp(t)
	f.tick(t, "")
	f.c.Diagnostics.RestartCount = 3
	f.tick(t, restartLoop)
	f.c.Diagnostics.RestartCount++
	f.now = f.now.Add(time.Minute)
	f.delayedSibling(t, time.Second)
	// At exactly ten minutes the latest increase still belongs to the window.
	f.now = f.host.Checked.Add(restartWindow)
	f.delayedSibling(t, 12*time.Second)
	f.tick(t, restartLoop)
	f.tick(t, "")
}

func TestIncidentRestartWindow(t *testing.T) {
	f := incidentApp(t)
	f.c.Diagnostics.RestartCount = 99
	f.tick(t, "")
	f.c.Diagnostics.RestartCount = 1
	f.tick(t, "")
	f.c.Diagnostics.RestartCount = 3
	f.tick(t, "")
	f.now = f.now.Add(10 * time.Minute)
	f.c.Diagnostics.RestartCount = 4
	f.tick(t, "")
	f.c.Diagnostics.RestartCount = 6
	f.tick(t, "")
	f.c.Diagnostics.RestartCount = 7
	f.tick(t, restartLoop)
	f.now = f.now.Add(10 * time.Minute)
	f.tick(t, restartLoop)
	f.tick(t, "")
}

func TestIncidentRestartWindowSpansMissedPolls(t *testing.T) {
	for _, tc := range []struct {
		name, operation, want string
		delay                 time.Duration
	}{
		{"brief outage", "", restartLoop, 0},
		{"expired window", "", "", 10 * time.Minute},
		{"management restart", "restart", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := incidentApp(t)
			f.tick(t, "")
			f.c.Diagnostics.RestartCount = 2
			f.c.Diagnostics.Health = "unhealthy"
			f.tick(t, "")
			f.host.Status = fleetUnavailable
			f.tick(t, "")
			f.now = f.now.Add(tc.delay)
			f.host.Status, f.host.LastOperation = fleetOnline, tc.operation
			f.c.Diagnostics.RestartCount++
			// Restarts are cumulative, but the unhealthy checks are not consecutive.
			f.tick(t, tc.want)
		})
	}
}

func TestIncidentNewOOMDuringRestart(t *testing.T) {
	f := incidentApp(t)
	f.c.State = "restarting"
	f.tick(t, "")
	f.c.Diagnostics.OOMKilled = true
	f.tick(t, oomKilled)
	if view := f.fleetView(nil, f.now); len(view.Active) != 1 || view.Active[0].Reason() != "OOM killed" {
		t.Fatal("new OOM not visible on Fleet")
	}
}

func TestRestartLoopSurvivesLostBaselines(t *testing.T) {
	f := incidentApp(t)
	f.tick(t, "")
	f.c.Diagnostics.RestartCount = 3
	f.tick(t, restartLoop)
	f.c.Diagnostics.RestartCount++
	f.tick(t, restartLoop)
	f.tracker = incidentTracker{}
	for range 10 {
		f.tick(t, restartLoop)
	}
	f.tick(t, restartLoop)
	f.tick(t, "")
}

func TestRestartDuringMonitoringGapDelaysRecovery(t *testing.T) {
	for _, gap := range []string{"unavailable", "UI restart", "counter reset"} {
		t.Run(gap, func(t *testing.T) {
			f := incidentApp(t)
			f.tick(t, "")
			f.c.Diagnostics.RestartCount = 3
			f.tick(t, restartLoop)
			f.now = f.now.Add(11 * time.Minute)
			if gap == "unavailable" {
				f.host.Status = fleetUnavailable
				f.tick(t, restartLoop)
				f.host.Status = fleetOnline
			} else if gap == "UI restart" {
				f.tracker = incidentTracker{}
			}
			f.c.Diagnostics.RestartCount++
			if gap == "counter reset" {
				f.c.Diagnostics.RestartCount = 0
			}
			f.tick(t, restartLoop)
			for range 11 {
				f.tick(t, restartLoop)
			}
			if state := f.tick(t, ""); len(state.History) != 1 {
				t.Fatal("expected one recovery after the new quiet window")
			}
		})
	}
}

func TestFleetAliasOutageAfterRestart(t *testing.T) {
	a := fleetApp(t)
	a.fleet[1].FleetSnapshot = a.fleet[0].FleetSnapshot
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	if err := a.checkIncidents(&incidentTracker{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	a.fleet = nil
	failImageHost(a, 1, "offline")
	a.collectFleet(t.Context())
	if rows := a.fleetHosts(time.Now()); len(rows) != 1 || rows[0].Status != fleetOnline {
		t.Fatal("an offline alias counted as another host after a UI restart")
	}
}

func TestIncidentSurvivesAliasWithoutFirstSnapshot(t *testing.T) {
	f := incidentApp(t)
	f.verification.Infos["main"] = f.verification.Infos["remote"]
	f.fleet[0].FleetSnapshot = management.FleetSnapshot{HostID: f.host.HostID, NodeID: f.host.NodeID}
	f.fleet[0].Status = fleetUnavailable
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	before := f.tick(t, unhealthy)
	f.host.Status = fleetOffline
	// The unavailable alias wins over offline, but has never provided a snapshot.
	after := f.tick(t, unhealthy)
	for key, i := range before.Active {
		if got := after.Active[key]; got.ID != i.ID || got.Host != "remote" {
			t.Fatal("an alias without readings took over the incident")
		}
	}
}

func TestIncidentOfflinePrefersPreviouslyObservedAlias(t *testing.T) {
	f := incidentApp(t)
	f.verification.Infos["main"] = f.verification.Infos["remote"]
	failImageHost(f.App, 0, "offline")
	f.fleet = nil
	f.collectFleet(t.Context())
	f.tick(t, "")

	// Only the second route has a verified snapshot to restore after a restart.
	failImageHost(f.App, 1, "offline")
	f.fleet, f.tracker = nil, incidentTracker{}
	f.collectFleet(t.Context())
	f.tick(t, "")
	f.tick(t, "")
	for _, i := range f.tick(t, hostOffline).Active {
		if i.Host != "remote" {
			t.Fatal("an alias without readings took over the outage")
		}
	}
}

func TestIncidentManagementFollowsAlias(t *testing.T) {
	f := incidentApp(t)
	f.fleet[0].FleetSnapshot = f.host.FleetSnapshot
	f.verification.Infos["main"] = f.verification.Infos["remote"]
	f.tick(t, "")
	// A management stop finished between polls and only the second route responds.
	f.fleet[0].Status = fleetUnavailable
	code := 137
	f.c.State, f.c.Diagnostics.ExitCode, f.host.LastOperation = "exited", &code, "stop"
	f.tick(t, "")
}

func TestIncidentMaintenanceThroughSecondaryAlias(t *testing.T) {
	f := incidentApp(t)
	f.fleet[0].FleetSnapshot = f.host.FleetSnapshot
	f.verification.Infos["main"] = f.verification.Infos["remote"]
	if !f.saveRun(&maintenanceRun{Status: "running", Selected: []string{"remote"}}) {
		t.Fatal("cannot start maintenance")
	}
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, "")
}

func TestIncidentSkippedHostStillMonitored(t *testing.T) {
	f := incidentApp(t)
	f.tick(t, "")
	f.host.Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	if !f.saveRun(&maintenanceRun{Status: "running", Selected: []string{"main", "remote"},
		SkipOffline: true, Skipped: []string{"remote"}, Hosts: []maintenanceHost{{ID: "main", HostID: f.fleet[0].HostID}}}) {
		t.Fatal("cannot start maintenance")
	}
	f.tick(t, hostOffline)
	f.host.Status = fleetOnline
	f.tick(t, hostOffline)
	f.tick(t, "")
}

func TestIncidentReplacementBetweenFleetPolls(t *testing.T) {
	t.Run("replacement", func(t *testing.T) { checkReplacementBetweenPolls(t, false) })
	t.Run("original returns", func(t *testing.T) { checkReplacementBetweenPolls(t, true) })
}

func checkReplacementBetweenPolls(t *testing.T, reverts bool) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	v := a.checkMaster(t.Context(), false)
	a.collectFleet(t.Context())
	f := incidentFixture{App: a, now: time.Now().UTC()}
	if f.tick(t, "").Hosts["remote"].Endpoint == "" {
		t.Fatal("missing initial binding")
	}
	agents[1].mu.Lock()
	agents[1].info.HostID = "new-daemon"
	agents[1].mu.Unlock()
	if v := a.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
		t.Fatal("replacement was not verified", v.Error)
	}
	if reverts {
		agents[1].mu.Lock()
		agents[1].info.HostID = v.Infos["remote"].HostID
		agents[1].mu.Unlock()
		a.checkMaster(t.Context(), false)
	}
	failImageHost(a, 1, "offline")
	a.checkMaster(t.Context(), false)
	if row := a.fleetHosts(f.now)[1]; row.HostID != "" || !row.Seen.IsZero() {
		t.Fatal("disconnected replacement still grouped under its former daemon")
	}
	for range 3 {
		a.collectFleet(t.Context())
		saved := f.tick(t, "").Hosts["remote"]
		if saved.Endpoint != "" || saved.PendingEndpoint != a.cfg.Hosts[1].monitorEndpoint() {
			t.Fatal("offline route still trusted after a verified replacement", saved)
		}
	}
}

func (f *incidentFixture) restartUI(t *testing.T) {
	t.Helper()
	*f = incidentFixture{App: &App{cfg: f.cfg, db: f.db}, now: f.now}
	if err := f.initDB(); err != nil {
		t.Fatal(err)
	}
}

func TestIncidentRestartBeforeReplacementPoll(t *testing.T) {
	t.Run("immediate", func(t *testing.T) { checkRestartBeforePoll(t, false) })
	t.Run("legacy state and failed checkpoint", func(t *testing.T) { checkRestartBeforePoll(t, true) })
}

func TestIncidentRestartWithNewerVerifiedBinding(t *testing.T) {
	for _, mode := range []string{"immediate", "delayed read", "during poll", "matching before retry",
		"contradicted before retry", "unverified snapshot", "reused generation", "restart after reuse", "restart after fresh snapshot"} {
		t.Run(mode, func(t *testing.T) { checkNewerVerifiedBinding(t, mode) })
	}
}

func checkNewerVerifiedBinding(t *testing.T, mode string) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	original := a.checkMaster(t.Context(), false).Infos["remote"]
	a.collectFleet(t.Context())
	f := incidentFixture{App: a, now: time.Now().UTC()}
	f.tick(t, "")
	if _, err := f.db.Exec(`CREATE TRIGGER block_agents BEFORE INSERT ON maintenance
		WHEN NEW.key='health_agents' BEGIN SELECT RAISE(FAIL, 'disk unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	agents[1].mu.Lock()
	agents[1].info.HostID = "replacement"
	agents[1].mu.Unlock()
	if v := f.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] || !f.retryAgents {
		t.Fatal("expected verification with a failed identity checkpoint", v.Error)
	}
	f.collectFleet(t.Context())
	state := f.tick(t, "")
	saved := state.Hosts["remote"]
	if saved.Docker != "replacement" || saved.Generation == 0 || saved.Endpoint == "" {
		t.Fatal("new verified binding was not saved", saved)
	}
	// Restart after health commits but before maintenance can retry health_agents.
	if _, err := f.db.Exec(`DROP TRIGGER block_agents`); err != nil {
		t.Fatal(err)
	}
	if mode != "immediate" {
		if err := f.maintenanceValue("health", "unreadable"); err != nil {
			t.Fatal(err)
		}
	}
	f.restartUI(t)
	setDocker := func(docker string) {
		agents[1].mu.Lock()
		agents[1].info.HostID = docker
		agents[1].mu.Unlock()
	}
	observe := func(docker string) {
		t.Helper()
		setDocker(docker)
		if v := f.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
			t.Fatal(v.Error)
		}
	}
	normal := f.cfg.Hosts[1].client.Transport
	revoked := false
	switch mode {
	case "matching before retry":
		observe(saved.Docker)
	case "contradicted before retry":
		observe(original.HostID)
		revoked = true
	case "unverified snapshot":
		failImageHost(f.App, 1, "offline")
		f.checkMaster(t.Context(), false)
		f.cfg.Hosts[1].client.Transport = normal
		setDocker(original.HostID)
		f.collectFleet(t.Context())
		observe(saved.Docker)
		revoked = true
	case "reused generation", "restart after reuse", "restart after fresh snapshot":
		// The old checkpoint starts at zero. Returning to the replacement recreates generation one.
		observe(original.HostID)
		observe(saved.Docker)
		revoked = mode != "restart after fresh snapshot"
	}
	if mode == "restart after fresh snapshot" {
		if err := f.maintenanceValue("health", state); err != nil {
			t.Fatal(err)
		}
		f.collectFleet(t.Context())
		saved = f.tick(t, "").Hosts["remote"]
		if saved.Endpoint == "" {
			t.Fatal("fresh snapshot failed to restore the route")
		}
		// Restart before the next maintenance tick can checkpoint reconciliation.
		f.restartUI(t)
	}
	failImageHost(f.App, 1, "offline")
	f.checkMaster(t.Context(), false)
	if mode != "immediate" && mode != "restart after fresh snapshot" {
		f.collectFleet(t.Context())
		if err := f.maintenanceValue("health", state); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "restart after reuse" {
		f.restartUI(t)
		f.checkMaster(t.Context(), false)
	}
	if mode == "during poll" {
		if got := f.tick(t, "").Hosts["remote"]; got != saved {
			t.Fatal("a mid-poll retry revoked the verified binding", got)
		}
	}
	if revoked {
		for range 3 {
			f.collectFleet(t.Context())
			if got := f.tick(t, "").Hosts["remote"]; got.Endpoint != "" || got.PendingEndpoint != saved.Endpoint {
				t.Fatal("a late read overrode a newer maintenance observation", got)
			}
		}
		f.cfg.Hosts[1].client.Transport = normal
		observe(saved.Docker)
		f.collectFleet(t.Context())
		if got := f.tick(t, "").Hosts["remote"]; got.Endpoint != saved.Endpoint {
			t.Fatal("a fresh verified snapshot did not restore monitoring", got)
		}
		return
	}
	for _, want := range []string{"", "", hostOffline} {
		f.collectFleet(t.Context())
		if got := f.tick(t, want).Hosts["remote"]; got != saved {
			t.Fatal("older checkpoint revoked the replacement's verified binding", got)
		}
	}
}

func checkRestartBeforePoll(t *testing.T, retry bool) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval = time.Minute
	original := a.checkMaster(t.Context(), false).Infos["remote"]
	a.collectFleet(t.Context())
	f := incidentFixture{App: a, now: time.Now().UTC()}
	f.tick(t, "")
	if retry {
		if _, err := f.db.Exec(`DELETE FROM maintenance WHERE key='health_agents';
			CREATE TRIGGER block_agents BEFORE INSERT ON maintenance
			WHEN NEW.key='health_agents' BEGIN SELECT RAISE(FAIL, 'disk unavailable'); END`); err != nil {
			t.Fatal(err)
		}
		f.restartUI(t)
	}
	agents[1].mu.Lock()
	agents[1].info.HostID = "replacement"
	agents[1].mu.Unlock()
	if v := f.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
		t.Fatal(v.Error)
	}
	normal := f.cfg.Hosts[1].client.Transport
	if retry {
		if _, err := f.db.Exec(`DROP TRIGGER block_agents`); err != nil {
			t.Fatal(err)
		}
		// Even an offline maintenance cycle must flush the outstanding invalidation.
		failImageHost(f.App, 1, "offline")
		f.checkMaster(t.Context(), false)
	}
	restartOffline := func() {
		t.Helper()
		failImageHost(f.App, 1, "offline")
		f.restartUI(t)
		f.checkMaster(t.Context(), false)
		f.collectFleet(t.Context())
	}
	restartOffline()
	for range 3 {
		if saved := f.tick(t, "").Hosts["remote"]; saved.Endpoint != "" || saved.PendingEndpoint != f.cfg.Hosts[1].monitorEndpoint() {
			t.Fatal("restart restored the revoked route", saved)
		}
	}
	// The original agent can earn a new binding, which must also survive restart.
	agents[1].mu.Lock()
	agents[1].info.HostID = original.HostID
	agents[1].mu.Unlock()
	f.cfg.Hosts[1].client.Transport = normal
	f.checkMaster(t.Context(), false)
	f.collectFleet(t.Context())
	f.tick(t, "")
	restartOffline()
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
}

func TestIncidentSnapshotContradictsCachedRoute(t *testing.T) {
	f := incidentApp(t)
	f.tick(t, "")
	// Fleet sees the replacement before the next maintenance check.
	f.cfg.Hosts[1].client, f.cfg.Hosts[1].Token = f.cfg.Hosts[0].client, f.cfg.Hosts[0].Token
	f.collectFleet(t.Context())
	if f.fleet[1].Status != fleetUnverified {
		t.Fatal("accepted a different agent's snapshot")
	}
	f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
	f.tick(t, "")
	f.fleet[1].Status = fleetOffline
	for range 3 {
		f.tick(t, "")
	}
}

func TestIncidentContradictedSnapshotDoesNotMaskAliasOutage(t *testing.T) {
	t.Run("cached", func(t *testing.T) { checkContradictedAlias(t, false) })
	t.Run("after restart", func(t *testing.T) { checkContradictedAlias(t, true) })
}

func checkContradictedAlias(t *testing.T, restart bool) {
	f := incidentApp(t)
	f.addAlias()
	f.tick(t, "")
	// Only /v1/fleet sees the replacement. The other route cannot connect.
	f.cfg.Hosts[1].client, f.cfg.Hosts[1].Token = f.cfg.Hosts[0].client, f.cfg.Hosts[0].Token
	failImageHost(f.App, 2, "offline")
	if restart {
		f.collectFleet(t.Context())
		f.tick(t, "")
		f.fleet, f.tracker = nil, incidentTracker{}
		delete(f.verification.Infos, "remote")
		delete(f.verification.VerifiedHosts, "remote")
	}
	for _, want := range []string{"", "", hostOffline} {
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		for _, i := range f.tick(t, want).Active {
			if i.Host != "alias" {
				t.Fatal("outage attributed to the replacement", i)
			}
		}
		delete(f.verification.Infos, "remote")
		delete(f.verification.VerifiedHosts, "remote")
	}
}

func TestIncidentRenamedAliasStillResponds(t *testing.T) {
	f := incidentApp(t)
	f.addAlias()
	f.tick(t, "")
	// Maintenance confirms the renamed route, but its first inspection fails.
	f.cfg.Hosts[2].ID, f.fleet[2].ID = "renamed", "renamed"
	f.verification.Infos["renamed"], f.verification.VerifiedHosts["renamed"] = f.verification.Infos["alias"], true
	f.fleet[2].FleetSnapshot = management.FleetSnapshot{}
	f.fleet[1].Status, f.fleet[2].Status = fleetOffline, fleetUnavailable
	for range 3 {
		f.tick(t, "")
	}
}

func TestIncidentFailedRegistrationRequiresFreshSnapshot(t *testing.T) {
	for _, mode := range []string{"cached", "unavailable at startup"} {
		t.Run(mode, func(t *testing.T) {
			f := incidentApp(t)
			saved := f.tick(t, "")
			if mode == "unavailable at startup" {
				f.fleet, f.tracker = nil, incidentTracker{}
				if err := f.maintenanceValue("health", "unreadable"); err != nil {
					t.Fatal(err)
				}
			}
			original := f.verification.Infos["remote"]
			f.verification.Infos["remote"] = f.verification.Infos["main"]
			delete(f.verification.VerifiedHosts, "remote")
			failImageHost(f.App, 1, "offline")
			for poll := range 3 {
				f.collectFleet(t.Context())
				if poll == 0 {
					// Maintenance and SQLite recover before incidents are evaluated.
					f.verification.Infos["remote"], f.verification.VerifiedHosts["remote"] = original, true
					if err := f.maintenanceValue("health", saved); err != nil {
						t.Fatal(err)
					}
				}
				f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
				f.tick(t, "")
			}
		})
	}
}

func TestIncidentReplacementWhileBindingsAreUnavailable(t *testing.T) {
	for agent, want := range map[string]string{"same agent": hostOffline, "replacement": ""} {
		t.Run(agent, func(t *testing.T) {
			f := incidentApp(t)
			saved := f.tick(t, "")
			f.fleet, f.tracker = nil, incidentTracker{}
			delete(f.verification.Infos, "remote")
			delete(f.verification.VerifiedHosts, "remote")
			if err := f.maintenanceValue("health", "unreadable"); err != nil {
				t.Fatal(err)
			}
			// Only the fleet request reaches the agent before the route goes offline.
			remote := f.cfg.Hosts[1]
			if agent == "replacement" {
				f.cfg.Hosts[1].client, f.cfg.Hosts[1].Token = f.cfg.Hosts[0].client, f.cfg.Hosts[0].Token
			}
			f.collectFleet(t.Context())
			if f.fleet[1].Status != fleetUnverified || f.fleet[1].HostID != "" {
				t.Fatal("trusted a snapshot without verification")
			}
			f.cfg.Hosts[1] = remote
			failImageHost(f.App, 1, "offline")
			if err := f.maintenanceValue("health", saved); err != nil {
				t.Fatal(err)
			}
			for _, status := range []string{"", "", want} {
				f.collectFleet(t.Context())
				f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
				f.tick(t, status)
			}
		})
	}
}

func (f *incidentFixture) addAlias() {
	alias := f.cfg.Hosts[1]
	alias.ID, alias.Name, alias.URL = "alias", "Alias", "https://alias.example"
	f.cfg.Hosts = append(f.cfg.Hosts, alias)
	f.verification.VerifiedHosts[alias.ID] = true
	f.verification.Infos[alias.ID] = f.verification.Infos["remote"]
	row := *f.host
	row.hostView = hostView{alias.ID, alias.Name}
	f.fleet = append(f.fleet, row)
	f.host = &f.fleet[1]
}

func TestIncidentOfflineAfterAliasAddressChange(t *testing.T) {
	for _, failure := range []string{"offline", "tls", "authentication"} {
		t.Run(failure, func(t *testing.T) { checkChangedAlias(t, failure, false) })
	}
	t.Run("TLS after initial verification", func(t *testing.T) { checkChangedAlias(t, "tls", true) })
	t.Run("502 after verification lost", func(t *testing.T) { checkChangedAlias(t, "unavailable", true) })
	t.Run("404 after verification lost", func(t *testing.T) { checkChangedAlias(t, "unsupported", true) })
}

func checkChangedAlias(t *testing.T, failure string, provisional bool) {
	f := incidentApp(t)
	f.addAlias()
	f.tick(t, "")
	f.cfg.Hosts[2].URL, f.cfg.Hosts[2].client = "https://new.example", &http.Client{}
	failImageHost(f.App, 2, failure)
	f.fleet, f.tracker = nil, incidentTracker{}
	if provisional {
		// Maintenance verified the new address once, but Fleet never got a snapshot.
		f.collectFleet(t.Context())
	}
	for _, id := range []string{"remote", "alias"} {
		delete(f.verification.Infos, id)
		delete(f.verification.VerifiedHosts, id)
	}
	failImageHost(f.App, 1, "offline")
	for _, want := range []string{"", "", hostOffline} {
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		if row := f.fleetHosts(time.Now())[1]; row.ID != "remote" || row.Status != fleetOffline {
			t.Fatal("an unverified address masked an outage on Fleet", row.ID, row.Status)
		}
		for _, i := range f.tick(t, want).Active {
			if i.Host != "remote" {
				t.Fatal("outage attributed to the unverified address", i)
			}
		}
	}
}

func TestIncidentVerifiedAliasInspectionFailure(t *testing.T) {
	for _, mode := range []string{"moved", "returned", "Fleet-only contradiction"} {
		t.Run(mode, func(t *testing.T) {
			a, agents, _ := maintenanceApp(t)
			a.cfg.FleetInterval = time.Minute
			infos := a.checkMaster(t.Context(), false).Infos
			pointAt := func(id string) {
				t.Helper()
				agents[1].mu.Lock()
				agents[1].info.HostID, agents[1].info.State.NodeID = infos[id].HostID, infos[id].State.NodeID
				agents[1].mu.Unlock()
				if v := a.checkMaster(t.Context(), false); !v.VerifiedHosts["remote"] {
					t.Fatal(v.Error)
				}
			}
			if mode != "moved" {
				pointAt("main")
			}
			a.collectFleet(t.Context())
			f := incidentFixture{App: a, now: time.Now().UTC()}
			f.tick(t, "")
			want := ""
			if mode == "moved" {
				a.fleet[1].Status = fleetOffline
				f.tick(t, "")
				f.tick(t, "")
				f.tick(t, hostOffline)
				want = hostOffline
			} else if mode == "returned" {
				pointAt("remote")
			} else {
				agents[1].mu.Lock()
				agents[1].info.HostID = "temporary"
				agents[1].mu.Unlock()
				a.collectFleet(t.Context())
				f.tick(t, "")
			}
			pointAt("main")
			failImageHost(a, 0, "offline")
			agents[1].mu.Lock()
			agents[1].offline = true // HTTP 502 on the verified alias.
			agents[1].mu.Unlock()
			for range 3 {
				a.collectFleet(t.Context())
				state := f.tick(t, want)
				if state.Hosts["remote"].Endpoint != "" {
					t.Fatal("an unsuccessful inspection restored outage authority")
				}
				for _, i := range state.Active {
					if i.Host != "remote" {
						t.Fatal("the old incident followed the new daemon", i)
					}
				}
			}
		})
	}
}

func TestIncidentMovedAliasDoesNotMaskOriginalOutage(t *testing.T) {
	f := incidentApp(t)
	f.addAlias()
	f.tick(t, "")
	// Maintenance verified the move, but the new agent lacks fleet support.
	moved := f.verification.Infos["alias"]
	moved.HostID, moved.State.NodeID = "new-daemon", "new-agent"
	f.verification.Infos["alias"] = moved
	f.fleet[2].FleetSnapshot = management.FleetSnapshot{HostID: moved.HostID, NodeID: moved.State.NodeID}
	f.fleet[2].Status = fleetUnsupported
	f.fleet[1].Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	f.fleet[1].Status = fleetOnline
	f.tick(t, hostOffline)
	f.tick(t, "")
	// On restart the old route is still gone, and neither route connects.
	delete(f.verification.Infos, "alias")
	delete(f.verification.VerifiedHosts, "alias")
	delete(f.verification.Infos, "remote")
	delete(f.verification.VerifiedHosts, "remote")
	f.fleet[1].Status = fleetOffline
	f.fleet[2].FleetSnapshot, f.fleet[2].Status = management.FleetSnapshot{}, fleetOffline
	f.tracker = incidentTracker{}
	f.tick(t, "")
	f.tick(t, "")
	for _, i := range f.tick(t, hostOffline).Active {
		if i.Host != "remote" {
			t.Fatal("outage attributed to the moved alias", i)
		}
	}
}

func TestIncidentDashboardFollowsReplacementDuringOutage(t *testing.T) {
	f := incidentApp(t)
	f.addAlias()
	f.tick(t, "")
	// The second route has a verified replacement on the same Docker daemon.
	f.host.Status = fleetOffline
	delete(f.verification.Infos, "remote")
	delete(f.verification.VerifiedHosts, "remote")
	info := f.verification.Infos["alias"]
	info.State.NodeID, f.fleet[2].NodeID = "new-agent", "new-agent"
	f.verification.Infos["alias"] = info
	f.tick(t, "")
	// Only the obsolete address responds, with an HTTP 502.
	f.host.Status, f.fleet[2].Status = fleetUnavailable, fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	view := f.fleetView(nil, f.now)
	if view.Offline != 1 || len(view.Rows) != 2 || view.Rows[1].ID != "alias" || view.Rows[1].Status != fleetOffline {
		t.Fatal("dashboard disagrees with the current agent's outage", view.Attention)
	}
	view = f.fleetView(url.Values{"node": {"remote"}}, f.now)
	if len(view.Rows) != 1 || view.Rows[0].ID != "alias" || view.Rows[0].Status != fleetOffline {
		t.Fatal("filter for the former alias lost the Docker host", view.Attention)
	}
}

func TestIncidentDashboardShowsUninspectedReplacement(t *testing.T) {
	f := incidentApp(t)
	f.tick(t, "")
	// Maintenance identifies a new agent, but it does not support Fleet yet.
	info := f.verification.Infos["remote"]
	info.State.NodeID, f.host.NodeID = "new-agent", "new-agent"
	f.verification.Infos["remote"] = info
	f.host.Status = fleetUnsupported
	f.tick(t, "")
	view := f.fleetView(nil, f.now)
	if view.Hosts != 2 || len(view.Rows) != 2 || view.Rows[1].Status != fleetUnsupported {
		t.Fatal("an old binding hid the only configured route", view.Attention)
	}
}

func TestIncidentReplacementSurvivesOfflineOldAlias(t *testing.T) {
	f := incidentApp(t)
	f.fleet[0].FleetSnapshot = f.host.FleetSnapshot
	f.verification.Infos["main"] = f.verification.Infos["remote"]
	f.tick(t, "")
	// Only the second route reaches the new agent on the same daemon.
	f.fleet[0].Status = fleetOffline
	info := f.verification.Infos["remote"]
	info.State.NodeID, f.host.NodeID = "new-agent", "new-agent"
	f.verification.Infos["remote"] = info
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	opened := f.tick(t, unhealthy)
	f.host.Status = fleetOffline
	f.tick(t, unhealthy)
	f.tracker = incidentTracker{}
	f.tick(t, unhealthy)
	f.host.Status, f.c.Diagnostics.Health = fleetOnline, "healthy"
	f.tick(t, unhealthy)
	// Both routes respond during the handover. The old agent cannot take over recovery.
	f.fleet[0].Status = fleetOnline
	after := f.tick(t, "")
	for _, i := range opened.Active {
		if len(after.History) != 1 || after.History[0].ID != i.ID || after.History[0].Host != "remote" {
			t.Fatal("lost original incident or attributed recovery to the old agent", after.History)
		}
	}
}

func TestIncidentFollowsIdentityWhenRouteIsReused(t *testing.T) {
	f := incidentApp(t)
	original, info := f.fleet[0].FleetSnapshot, f.verification.Infos["main"]
	f.fleet[0].FleetSnapshot = f.host.FleetSnapshot
	f.verification.Infos["main"] = f.verification.Infos["remote"]
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	before := f.tick(t, unhealthy)
	f.fleet[0].FleetSnapshot, f.verification.Infos["main"] = original, info
	after := f.tick(t, unhealthy)
	for key, i := range before.Active {
		if got := after.Active[key]; got.ID != i.ID || got.Host != "remote" {
			t.Fatal("active incident lost its original identity or followed the replacement")
		}
	}
	f.c.Diagnostics.Health = "healthy"
	f.tick(t, unhealthy)
	if state := f.tick(t, ""); len(state.History) != 1 || state.History[0].Host != "remote" {
		t.Fatal("recovery attributed to the wrong agent")
	}
}

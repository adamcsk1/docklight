package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"docklight/internal/imageupdates"
	"docklight/internal/management"
)

func TestFleetDashboardUsesCacheOnly(t *testing.T) {
	a := fleetApp(t)
	for i := range a.cfg.Hosts {
		a.cfg.Hosts[i].client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("dashboard contacted an agent")
			return nil, nil
		})
	}
	cookie := session(t, a)
	page := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/docklight/?view=fleet"+query, nil)
		r.AddCookie(cookie)
		r.Header.Set("X-Docklight-Sections", "1")
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		return w
	}
	w := page("&node=remote&status=unhealthy&q=API")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "api-remote") || strings.Contains(w.Body.String(), "api-main") ||
		!strings.Contains(w.Body.String(), "2/2") || strings.Contains(w.Body.String(), "data-inventory-loading") {
		t.Fatal(w.Body.String())
	}
	a.fleet[1].Checked = time.Now().Add(-4 * time.Minute)
	if text := page("").Body.String(); !strings.Contains(text, "Stale") || strings.Contains(text, "api-remote") || !strings.Contains(text, "1/2") {
		t.Fatal("stale host included in totals")
	}
	a.cfg.FleetInterval = 0
	if page("").Code != 400 {
		t.Fatal("disabled dashboard exposed")
	}
}

func TestFleetFilterFollowsWorkingAlias(t *testing.T) {
	a := fleetApp(t)
	a.fleet[1].FleetSnapshot = a.fleet[0].FleetSnapshot
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	filter := url.Values{"node": {"remote"}}
	v := a.fleetView(filter, time.Now())
	if len(v.Rows) != 1 || v.Hosts != 1 || v.Total != 1 {
		t.Fatal("filter for a secondary alias hid its Docker host")
	}
	a.fleet[0].Status = fleetOffline
	filter.Set("node", "main")
	v = a.fleetView(filter, time.Now())
	if len(v.Rows) != 1 || v.Rows[0].ID != "remote" || v.Online != 1 {
		t.Fatal("filter lost a reachable Docker host after alias failover")
	}
}

func TestFleetUsesLatestMatchingImageCheckAcrossAliases(t *testing.T) {
	a := fleetApp(t)
	a.cfg.Updates.Interval = time.Hour
	a.imageMonitor = &imageupdates.Monitor{}
	a.fleet[1].FleetSnapshot = a.fleet[0].FleetSnapshot
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	c := &a.fleet[0].Containers[0]
	c.Image, c.ImageID = "api:latest", "deployed"
	now := time.Now()
	cache := func(index int, checked time.Time, status string) imageupdates.HostState {
		return imageupdates.HostState{
			Address: a.cfg.Hosts[index].URL, HostID: a.fleet[index].HostID, NodeID: a.fleet[index].NodeID,
			SnapshotVersion: management.ImageSnapshotVersion, Checked: checked,
			Results: []imageupdates.Result{{
				ImageContainer: management.ImageContainer{ID: c.ID, Image: c.Image, ImageID: c.ImageID},
				Checked:        checked, Status: status,
			}},
		}
	}
	primary := cache(0, now.Add(-time.Minute), "current")
	check := func(alias imageupdates.HostState, want int) {
		t.Helper()
		if err := a.imageMonitor.Restore(imageupdates.State{Hosts: map[string]imageupdates.HostState{"main": primary, "remote": alias}}); err != nil {
			t.Fatal(err)
		}
		view := a.fleetView(url.Values{"node": {"remote"}}, now)
		if view.Hosts != 1 || view.Total != 1 || view.Updates != want || view.UnknownUpdates != 0 {
			t.Fatalf("want %d updates for one deployed container, got %+v", want, view.fleetCounts)
		}
	}
	check(cache(1, now, "available"), 1)
	check(cache(1, now.Add(-2*time.Minute), "available"), 0)
	wrong := cache(1, now, "available")
	wrong.Results[0].ImageID = "replaced"
	check(wrong, 0)
	wrong = cache(1, now, "available")
	wrong.HostID = "previous-daemon"
	check(wrong, 0)
	wrong.HostID = ""
	check(wrong, 0)
	wrong = cache(1, now, "available")
	wrong.NodeID = "other"
	check(wrong, 0)
	info := a.verification.Infos["remote"]
	info.State.NodeID = "other"
	a.verification.Infos["remote"] = info
	check(wrong, 0)
	a.verification.Infos["remote"] = a.verification.Infos["main"]
	// A scheduled scan timestamps all aliases together, even if one image inspect fails.
	for status, want := range map[string]int{"current": 0, "available": 1} {
		primary = cache(0, now, "unknown")
		check(cache(1, now, status), want)
		primary = cache(0, now, status)
		check(cache(1, now, "unknown"), want)
	}
	primary = cache(0, now.Add(-time.Minute), "current")
	delete(a.verification.VerifiedHosts, "remote")
	check(cache(1, now, "available"), 0)
}

func TestBrowserFleet(t *testing.T) {
	if os.Getenv("DOCKLIGHT_UI_BROWSER_TEST") != "1" {
		t.Skip("requires Playwright")
	}
	a := fleetApp(t)
	a.cfg.FleetInterval = time.Second
	backup := a.cfg.Hosts[1]
	backup.ID, backup.Name = "backup", "Backup"
	a.cfg.Hosts = append(a.cfg.Hosts, backup)
	a.verification.Infos[backup.ID] = a.verification.Infos["remote"]
	a.verification.VerifiedHosts[backup.ID] = true
	a.fleet = append(a.fleet, a.fleet[1])
	a.fleet[2].hostView = hostView{backup.ID, backup.Name}
	for i := range a.cfg.Hosts {
		row := a.fleet[i]
		a.cfg.Hosts[i].client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch r.URL.Path {
			case "/v1/jobs/current":
				_ = json.NewEncoder(w).Encode(nil)
			case "/v1/inventory":
				c := row.Containers[0]
				_ = json.NewEncoder(w).Encode(management.Inventory{Containers: []management.Container{{ID: c.ID, Name: c.Name, Project: c.Project, State: c.State}}})
			default:
				t.Error("unexpected agent call", r.URL.Path)
			}
			return w.Result(), nil
		})
	}
	handler := a.routes()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("view") == "fleet" {
			a.verificationMu.Lock()
			a.verification.Error = r.Header.Get("X-Test-Conflict")
			a.verification.Conflict = a.verification.Error != ""
			a.verificationMu.Unlock()
		}
		a.fleetMu.Lock()
		a.fleet = slices.Clone(a.fleet)
		a.fleet[1].Status = fleetOnline
		if r.Header.Get("X-Test-Failover") != "" {
			a.fleet[1].Status = fleetOffline
		}
		for i := range a.fleet {
			a.fleet[i].Checked = time.Now()
			a.fleet[i].Seen = time.Now()
		}
		a.fleetMu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	output, err := exec.Command("node", "../../scripts/fleet-smoke.cjs", server.URL+a.withBase("")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
}

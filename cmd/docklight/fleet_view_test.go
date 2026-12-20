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

func TestBrowserFleet(t *testing.T) {
	if os.Getenv("DOCKLIGHT_UI_BROWSER_TEST") != "1" {
		t.Skip("requires Playwright")
	}
	a := fleetApp(t)
	a.cfg.FleetInterval = time.Second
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

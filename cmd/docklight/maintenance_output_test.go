package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"docklight/internal/management"
)

func TestMaintenanceHeaderControls(t *testing.T) {
	for _, base := range []string{"/", "/docklight"} {
		for _, view := range []string{"", "cleanup", "maintenance"} {
			for _, blocked := range []bool{false, true} {
				t.Run(base+"/"+view+"/"+map[bool]string{false: "ready", true: "blocked"}[blocked], func(t *testing.T) {
					a := newTestApp(t)
					a.cfg.BaseURL = base
					d := PageData{HostID: "main", Hosts: []hostView{{ID: "main", Name: "Main coordinator"}}, View: view, Master: true, Blocked: blocked}
					w := httptest.NewRecorder()
					a.render(w, httptest.NewRequest("GET", "/", nil), "manage.html", d)
					body := w.Body.String()
					if w.Code != http.StatusOK {
						t.Fatal("cannot render header")
					}
					maintenance := view == "maintenance"
					if strings.Contains(body, `class="host-controls" hidden`) != maintenance || strings.Contains(body, `<label for="host" hidden>`) != maintenance {
						t.Fatal("host picker visibility does not match the screen")
					}
					if strings.Contains(body, `data-coordinator>Main coordinator</span>`) != maintenance {
						t.Fatal("maintenance must identify the coordinator")
					}
					refreshes := strings.Count(body, ">Refresh maintenance status</a>")
					if maintenance && refreshes != 1 || !maintenance && refreshes != 0 {
						t.Fatal("maintenance must retain one refresh link even when blocked")
					}
					for _, marker := range []string{`class="host-form"`, `<option value="main" selected>`, `data-build-component="agent"`, `data-build-component="ui"`} {
						if !strings.Contains(body, marker) {
							t.Fatalf("header lost navigation context or build label: %s", marker)
						}
					}
				})
			}
		}
	}
}

func TestMaintenanceUsesCachedAgentBuild(t *testing.T) {
	for _, base := range []string{"/", "/docklight"} {
		for _, tc := range []struct {
			name, commit, expected string
			present                bool
		}{
			{"known", "0123456789abcdef", "0123456789abcdef", true},
			{"older-agent", "", "unknown", true},
			{"unavailable", "", "unavailable", false},
		} {
			t.Run(base+"/"+tc.name, func(t *testing.T) {
				a := newTestApp(t)
				a.cfg.BaseURL = base
				var requests atomic.Int32
				agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					http.Error(w, "agent must not be queried while rendering", http.StatusServiceUnavailable)
				}))
				defer agent.Close()
				a.cfg.Hosts = []Host{{ID: "main", Name: "Main", URL: agent.URL, Token: strings.Repeat("t", 32), AllowHTTP: true, Master: true}}
				if err := configureHosts(a.cfg.Hosts); err != nil {
					t.Fatal(err)
				}
				a.verification.Infos = map[string]management.MaintenanceInfo{"other": {Commit: "wrong-host-build"}}
				if tc.present {
					a.verification.Infos["main"] = management.MaintenanceInfo{Commit: tc.commit}
				}
				a.verifiedAt = time.Now()
				cookie := session(t, a)
				for _, path := range []string{"/?host=main&view=maintenance", "/maintenance?host=main"} {
					r := httptest.NewRequest("GET", "https://docklight.local"+a.withBase(path), nil)
					r.AddCookie(cookie)
					w := httptest.NewRecorder()
					a.routes().ServeHTTP(w, r)
					body := w.Body.String()
					if w.Code != http.StatusOK || !strings.Contains(body, `data-agent-commit="`+tc.expected+`"`) {
						t.Fatalf("%s: expected agent build %q, status %d", path, tc.expected, w.Code)
					}
					if strings.HasPrefix(path, "/?") && !strings.Contains(body, `aria-label="Agent build commit `+tc.expected+`"`) {
						t.Fatal("maintenance header lost the cached build")
					}
				}
				if requests.Load() != 0 {
					t.Fatal("maintenance rendering queried the agent")
				}
			})
		}
	}
}

func TestMaintenanceExcludesOrdinaryOperationOutput(t *testing.T) {
	a := newTestApp(t)
	var jobRequests atomic.Int32
	var inventoryRequests atomic.Int32
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/inventory" {
			inventoryRequests.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/v1/jobs/") {
			jobRequests.Add(1)
			id := "ordinary-job"
			if r.URL.Path != "/v1/jobs/current" {
				id = strings.TrimPrefix(r.URL.Path, "/v1/jobs/")
			}
			_ = json.NewEncoder(w).Encode(management.Job{ID: id, Status: "running", Output: "ordinary output marker"})
			return
		}
		_ = json.NewEncoder(w).Encode(management.Inventory{})
	}))
	defer agent.Close()
	a.cfg.Hosts = []Host{{ID: "main", Name: "Main", URL: agent.URL, Token: strings.Repeat("t", 32), AllowHTTP: true, Master: true}}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO output_acknowledgements VALUES(?,?,?)`, "main", agent.URL, "acknowledged-job"); err != nil {
		t.Fatal(err)
	}
	cookie := session(t, a)
	get := func(path string) string {
		t.Helper()
		r := httptest.NewRequest("GET", "https://docklight.local/docklight"+path, nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	for _, status := range []string{"running", "attention", "success"} {
		if !a.saveRun(&maintenanceRun{Status: status, Message: "fleet progress marker", Steps: []maintenanceStep{{Detail: "fleet output marker"}}}) {
			t.Fatal("cannot save fleet progress")
		}
		for _, query := range []string{"", "&job=ordinary-job", "&job=acknowledged-job&output=shown", "&job=../invalid"} {
			body := get("/?host=main&view=maintenance" + query)
			for _, absent := range []string{"data-operation-url", "data-operation-reopen", "Acknowledge output", "Show output", "ordinary output marker"} {
				if strings.Contains(body, absent) {
					t.Fatalf("maintenance rendered ordinary operation content %q", absent)
				}
			}
			if !strings.Contains(body, `data-maintenance-url="/docklight/maintenance?host=main"`) || !strings.Contains(body, "fleet progress marker") || !strings.Contains(body, "fleet output marker") {
				t.Fatal("maintenance lost its own progress, output or polling")
			}
		}
	}
	get("/maintenance?host=main")
	if jobRequests.Load() != 0 {
		t.Fatal("maintenance requested ordinary job state")
	}
	if inventoryRequests.Load() != 0 {
		t.Fatal("maintenance requested unused inventory")
	}
	var acknowledgements int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM output_acknowledgements WHERE host=? AND endpoint=? AND job=?`, "main", agent.URL, "acknowledged-job").Scan(&acknowledgements); err != nil || acknowledgements != 1 {
		t.Fatalf("maintenance changed existing acknowledgement: %d %v", acknowledgements, err)
	}
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM output_acknowledgements`).Scan(&acknowledgements); err != nil || acknowledgements != 1 {
		t.Fatalf("maintenance acknowledged another operation: %d %v", acknowledgements, err)
	}
	for _, view := range []string{"", "cleanup"} {
		body := get("/?host=main&view=" + view)
		if !strings.Contains(body, "ordinary output marker") || !strings.Contains(body, `data-operation-reopen hidden`) {
			t.Fatal("ordinary output lost or acknowledged on return from maintenance")
		}
		body = get("/?host=main&view=" + view + "&job=acknowledged-job")
		if !strings.Contains(body, "Show output") || strings.Contains(body, `data-operation-reopen hidden`) {
			t.Fatal("previously acknowledged output reopened on return from maintenance")
		}
	}
}

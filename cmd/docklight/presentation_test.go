package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"docklight/internal/management"
)

func presentationApp(t *testing.T, uniqueJobs ...bool) (*App, chan management.Action) {
	t.Helper()
	a := newTestApp(t)
	actions := make(chan management.Action, 32)
	inv := management.Inventory{
		Containers: []management.Container{
			{ID: strings.Repeat("a", 64), Name: "web-running", Image: "registry.example/web:latest", State: "running", Project: "web", Service: "web", ComposeAvailable: true, BuildError: "Compose config unavailable; check mounted files, .env and required variables on the agent",
				Ports: map[string][]string{
					"53/udp": nil,
					"80/tcp": {"0.0.0.0:8080", "[2001:db8::1]:8080"},
					"81/tcp": {"0.0.0.0:8081", "IPv6 routed (no host port)"},
				},
				Diagnostics: &management.ContainerDiagnostics{Health: "unhealthy", RestartCount: 8, StartedAt: time.Now().Add(-25 * time.Hour)}},
			{ID: "stopped-id", Name: "web-stopped", Image: "local-worker:latest", State: "exited", Project: "web", Service: "worker", ComposeAvailable: true, Buildable: true,
				Rollback:    &management.RollbackTarget{ImageID: "sha256:" + strings.Repeat("b", 64), Selection: strings.Repeat("c", 64)},
				Diagnostics: &management.ContainerDiagnostics{ExitCode: new(137), OOMKilled: true, FinishedAt: time.Date(2026, 1, 2, 3, 30, 0, 0, time.UTC)}},
			{ID: "agent-id", Name: "docklight-agent", Image: "ghcr.io/adamcsk1/docklight-agent:latest", State: "running", Project: "docklight", Service: "agent", Protected: true, ComposeAvailable: true, Diagnostics: &management.ContainerDiagnostics{Health: "healthy"}},
			{ID: "ui-1", Name: "docklight-ui-1", Image: "docklight:latest", State: "running", Project: "docklight", Service: "ui", Protected: true, ComposeAvailable: true, Diagnostics: &management.ContainerDiagnostics{Health: "starting"}},
			{ID: "ui-2", Name: "docklight-ui-2", Image: "docklight:latest", State: "running", Project: "docklight", Service: "ui", Protected: true, ComposeAvailable: true},
			{ID: "standalone-id", Name: "standalone", Image: strings.Repeat("very-long-image-name-", 12), State: "exited", HostNetwork: true, Diagnostics: &management.ContainerDiagnostics{ExitCode: new(0)}},
		},
		Resources: []management.Resource{
			{Kind: "image", ID: "image-id", Name: "web:latest", UsedBy: []string{"web-running", "web-stopped"}},
			{Kind: "image", ID: "unused-image-id", Name: "old-web:previous"},
			{Kind: "volume", ID: "used-volume", Name: "used-volume", UsedBy: []string{"web-stopped"}},
			{Kind: "volume", ID: "unused-volume", Name: "unused-volume"},
			{Kind: "network", ID: "bridge-id", Name: "bridge", Protected: true},
			{Kind: "network", ID: "unused-network-id", Name: "unused-network"},
		},
	}
	var successPolls, failedPolls, expiredPolls atomic.Int32
	var completed atomic.Bool
	var inventoryChecks atomic.Int32
	var submitted sync.Map
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/inventory":
			snapshot := inv
			snapshot.Commit = strings.Repeat("a", 40)
			if r.Header.Get("Authorization") == "Bearer "+strings.Repeat("p", 32) {
				snapshot.Commit = strings.Repeat("b", 40)
				snapshot.Capabilities = management.Capabilities{Restart: true, Logs: true}
			}
			if completed.Load() {
				n := inventoryChecks.Add(1)
				if n == 1 {
					http.Error(w, "agent reconnecting", 502)
					return
				}
				// Remove the standalone group one refresh before replacing a UI replica.
				snapshot.Containers = append([]management.Container(nil), inv.Containers[:5]...)
				if n >= 3 {
					snapshot.Commit = strings.Repeat("c", 40)
					snapshot.Containers[0].State = "exited"
					snapshot.Containers[0].Ports = map[string][]string{"80/tcp": nil, "53/udp": nil}
					snapshot.Containers[0].Diagnostics = &management.ContainerDiagnostics{ExitCode: new(0)}
					snapshot.Containers[1].Name = "web-updated"
					snapshot.Containers[1].ID = "updated-id"
					snapshot.Containers[1].Rollback = nil
					snapshot.Containers[4].ID = "replacement-ui-2"
					snapshot.Resources = append([]management.Resource(nil), inv.Resources[:3]...)
				}
			}
			if snapshot.Capabilities.Restart {
				snapshot.Containers = append(snapshot.Containers, management.Container{
					ID: "task-id", Name: "web-task", State: "running", Project: "web", Service: "web", ComposeAvailable: true, OneOff: true,
				})
			}
			_ = json.NewEncoder(w).Encode(snapshot)
		case r.URL.Path == "/v1/containers/"+inv.Containers[0].ID+"/logs":
			if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("p", 32) {
				t.Error("logs reached the wrong host")
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			prefix := ""
			if r.URL.Query().Get("timestamps") == "true" {
				prefix = "2026-03-01T10:42:11Z "
			}
			_, _ = w.Write([]byte("\n" + strings.Repeat("container line\n", 90) + prefix + "<script>container message</script>\n"))
		case r.URL.Path == "/v1/jobs" && r.Method == "POST":
			var action management.Action
			if err := json.NewDecoder(r.Body).Decode(&action); err != nil {
				http.Error(w, "bad action", 400)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("p", 32) {
				t.Error("browser mutation reached the wrong host")
			}
			actions <- action
			w.WriteHeader(http.StatusAccepted)
			id := "presentation-job"
			if len(uniqueJobs) > 0 && uniqueJobs[0] {
				id = r.Header.Get("X-Docklight-Request")
			}
			submitted.Store(id, action)
			_ = json.NewEncoder(w).Encode(management.Job{ID: id})
		case r.URL.Path == "/v1/jobs/current":
			_ = json.NewEncoder(w).Encode(nil)
		case r.URL.Path == "/v1/jobs":
			t.Error("dashboard requested removed operation history")
			http.Error(w, "history removed", http.StatusMethodNotAllowed)
		case strings.HasPrefix(r.URL.Path, "/v1/jobs/live-"):
			counter := &successPolls
			terminal := "success"
			if strings.HasSuffix(r.URL.Path, "failed") {
				counter = &failedPolls
				terminal = "failed"
			}
			if strings.HasSuffix(r.URL.Path, "expired") {
				counter = &expiredPolls
			}
			n := counter.Add(1)
			if n == 1 {
				completed.Store(false)
				inventoryChecks.Store(0)
			}
			if n == 4 {
				http.Error(w, "agent temporarily restarting", 502)
				return
			}
			status := "running"
			if n == 5 {
				status = "updating"
			}
			if n >= 6 {
				status = terminal
				completed.Store(true)
			}
			tail := status + " output"
			if n == 1 {
				tail = "initial output"
			}
			output := strings.Repeat("build log line\n", 100) + "<script>not executable</script>\n" + tail
			if strings.HasSuffix(r.URL.Path, "expired") {
				output = ""
			}
			_ = json.NewEncoder(w).Encode(management.Job{ID: strings.TrimPrefix(r.URL.Path, "/v1/jobs/"), Status: status, Action: management.Action{Kind: "container", Operation: "build"}, Output: output})
		default:
			id := strings.TrimPrefix(r.URL.Path, "/v1/jobs/")
			value, _ := submitted.Load(id)
			action, _ := value.(management.Action)
			_ = json.NewEncoder(w).Encode(management.Job{ID: id, Action: action, Started: "2026-03-01T10:42:11Z", Status: "success", Output: strings.Repeat("long-output-without-spaces", 30) + "\n<script>not executable</script>"})
		}
	}))
	t.Cleanup(agent.Close)
	a.cfg.Hosts = []Host{{ID: "local", Name: "Local server", URL: agent.URL, Token: strings.Repeat("l", 32), AllowHTTP: true}, {ID: "pi", Name: "Raspberry Pi", URL: agent.URL, Token: strings.Repeat("p", 32), AllowHTTP: true}}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	return a, actions
}

func TestInactiveRetentionConfirmation(t *testing.T) {
	a := newTestApp(t)
	id, image := strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	d := PageData{View: "cleanup", ResourceSections: []resourceSection{{Kind: "image", Title: "Images"}}}
	d.Inventory.InactiveRetention = []management.InactiveRetention{{ID: id, Name: "app/worker", Images: []string{image}}}
	for _, blocked := range []bool{false, true} {
		d.Blocked = blocked
		w := httptest.NewRecorder()
		a.render(w, httptest.NewRequest("GET", "/", nil), "inventory", d)
		body := w.Body.String()
		if blocked {
			if strings.Contains(body, `value="release"`) {
				t.Fatal("read-only dashboard offered release")
			}
			continue
		}
		for _, want := range []string{"app/worker", image, `name="id" value="` + id + `"`, `name="kind" value="retention"`, `value="release"`, `name="confirmed" value="yes" required aria-describedby="recovery-` + id + `"`} {
			if !strings.Contains(body, want) {
				t.Errorf("missing release control: %s", want)
			}
		}
	}
}

func TestCorruptRetentionDisablesImageReplacement(t *testing.T) {
	a := newTestApp(t)
	inv := management.Inventory{RetentionError: "invalid record", Containers: []management.Container{
		{ID: "id", Name: "web", Project: "app", Service: "web", ComposeAvailable: true, Buildable: true},
	}}
	w := httptest.NewRecorder()
	a.render(w, httptest.NewRequest("GET", "/", nil), "inventory", PageData{Inventory: inv, ContainerGroups: groupContainers(inv.Containers)})
	body := w.Body.String()
	if !strings.Contains(body, `value="recreate"`) || strings.Contains(body, `value="build"`) || strings.Contains(body, `value="upgrade"`) {
		t.Fatal("invalid retention must block replacement but allow exact recreation")
	}
}

func TestOneOffHasNoDeploymentActions(t *testing.T) {
	a := newTestApp(t)
	inv := management.Inventory{Containers: []management.Container{
		{ID: "task", Name: "task", Project: "app", Service: "web", OneOff: true, ComposeAvailable: true, Buildable: true},
	}}
	w := httptest.NewRecorder()
	a.render(w, httptest.NewRequest("GET", "/", nil), "inventory", PageData{Inventory: inv, ContainerGroups: groupContainers(inv.Containers)})
	body := w.Body.String()
	if !strings.Contains(body, `aria-label="Start task"`) || strings.Contains(body, "data-compose") {
		t.Fatal("one-off tasks must have ordinary controls only")
	}
}

func TestRestartUnavailableForUnsafeTargets(t *testing.T) {
	a := newTestApp(t)
	inv := management.Inventory{Capabilities: management.Capabilities{Restart: true}, Containers: []management.Container{
		{ID: "keep", Name: "worker", State: "running"},
		{ID: "temporary", Name: "task", State: "running", AutoRemove: true},
		{ID: "infinite", Name: "database", State: "running", InfiniteStopTimeout: true},
	}}
	w := httptest.NewRecorder()
	a.render(w, httptest.NewRequest("GET", "/", nil), "inventory", PageData{Inventory: inv, ContainerGroups: groupContainers(inv.Containers)})
	body := w.Body.String()
	if !strings.Contains(body, `aria-label="Restart worker"`) || strings.Count(body, `aria-label="Restart `) != 1 || !strings.Contains(body, "--stop-timeout") {
		t.Fatal("restart must only be available for the persistent container with a finite stop timeout")
	}
}

func TestContainerDiagnosticsPresentation(t *testing.T) {
	a, _ := presentationApp(t)
	r := httptest.NewRequest("GET", a.withBase("/inventory?host=pi"), nil)
	r.AddCookie(session(t, a))
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("inventory: HTTP %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"2/3 running", "1 unhealthy", "badge-healthy", "badge-starting", "Health unknown", "Up 1d 1h · Automatic restarts: 8", "Exit 137", "OOM killed", "Finished 2026-01-02 03:30:00 UTC", "Exit 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("inventory missing %q", want)
		}
	}
	if strings.Contains(body, "0001-01-01") || strings.Contains(body, "No health check") {
		t.Error("missing timestamps or legacy health data rendered as known values")
	}
}

func TestRestoredPresentationAndEmbeddedAssets(t *testing.T) {
	a, _ := presentationApp(t)
	for _, base := range []string{"/", "/docklight"} {
		a.cfg.BaseURL = base
		cookie := session(t, a)
		r := httptest.NewRequest("GET", "https://docklight.local"+a.withBase("/")+"?host=pi", nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("dashboard: %d %s", w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, part := range []string{`class="topbar"`, `class="brand"`, `class="page"`, `class="resource-table"`, `class="button button-primary"`, `class="badge badge-running"`, `class="badge badge-exited"`, `value="pi" selected`, `href="` + a.withBase("/static/app.css?v=") + assetVersion() + `"`, `name="csrf_token" value="` + a.csrfToken(cookie.Value) + `"`, `name="host" value="pi"`} {
			if !strings.Contains(body, part) {
				t.Fatalf("missing restored presentation: %s", part)
			}
		}
		for _, id := range []string{"containers", "images", "volumes", "networks"} {
			if strings.Count(body, `id="`+id+`"`) != 1 {
				t.Fatalf("missing/duplicate section %s", id)
			}
		}
		for _, forbidden := range []string{`style=`, `<style`, `<script>`, `htmx`, `name="username"`, `/exec`, `/stacks/new`, `activity`, `Activity`, `legacy history`, `history-panel`} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("obsolete/inline content: %s", forbidden)
			}
		}
		for _, label := range []string{`aria-label="Compose stack docklight"`, `aria-label="Compose stack web"`, `aria-label="Standalone containers"`, `2/3 running`} {
			if !strings.Contains(body, label) {
				t.Fatalf("missing stack grouping: %s", label)
			}
		}
		if strings.Contains(body, `class="stack-group" open`) || strings.Count(body, `class="stack-group"`) != 3 {
			t.Fatal("stack groups must all start collapsed")
		}
		if strings.Count(body, "<script") != 2 || !strings.Contains(body, `<script src="`+a.withBase("/static/app.js?v=")+assetVersion()+`" defer></script>`) || !strings.Contains(body, `<script src="`+a.withBase("/static/pwa.js?v=")+assetVersion()+`" defer></script>`) {
			t.Fatal("dashboard must load the external UI and PWA scripts")
		}
		if !strings.Contains(body, `data-host="pi" data-project="web"`) {
			t.Fatal("missing host/stack storage scope")
		}
		for path, contentType := range map[string]string{"/static/app.css": "text/css", "/static/app.js": "text/javascript", "/static/logo.ico": "image/"} {
			asset := httptest.NewRecorder()
			a.routes().ServeHTTP(asset, httptest.NewRequest("GET", "https://docklight.local"+a.withBase(path), nil))
			if asset.Code != 200 || !strings.HasPrefix(asset.Header().Get("Content-Type"), contentType) {
				t.Fatalf("asset %s: %d %s", path, asset.Code, asset.Header().Get("Content-Type"))
			}
			if path == "/static/app.css" {
				for _, token := range []string{"--color-bg: #08090b", "--color-blue: #2496ed", "--font-family: monospace", "@media", ":focus-visible"} {
					if !strings.Contains(asset.Body.String(), token) {
						t.Fatalf("missing original design token: %s", token)
					}
				}
			}
		}
	}
}

// Opt-in browser checks use an isolated fake agent and never contact Docker.
func TestBrowserPresentation(t *testing.T) {
	if os.Getenv("DOCKLIGHT_UI_BROWSER_TEST") != "1" {
		t.Skip("set DOCKLIGHT_UI_BROWSER_TEST=1 with Playwright installed")
	}
	for _, base := range []string{"/", "/docklight"} {
		t.Run(base, func(t *testing.T) {
			a, actions := presentationApp(t, true)
			a.cfg.BaseURL = base
			server := httptest.NewServer(a.routes())
			defer server.Close()
			cmd := exec.Command("node", "../../scripts/ui-smoke.cjs", server.URL+a.withBase(""))
			output, err := cmd.CombinedOutput()
			t.Log(string(output))
			if err != nil {
				t.Fatal(err)
			}
			if len(actions) != 27 {
				t.Fatalf("unexpected browser mutation count: %d", len(actions))
			}
			for i := 0; i < 27; i++ {
				action := <-actions
				if i >= 24 || i%6 >= 3 {
					index := i%6 - 3
					if i >= 24 {
						index = i - 24
					}
					if action.Kind != []string{"image", "volume", "network"}[index] || action.Operation != "delete-unused" || action.ID != "unused" || action.Scope != "" || !action.Confirmed {
						t.Fatalf("wrong bulk cleanup payload: %#v", action)
					}
				} else if i%6 == 0 {
					if action.Kind != "container" || action.Operation != "start" || action.ID != "stopped-id" || action.Scope != "service" {
						t.Fatalf("wrong start payload: %#v", action)
					}
				} else if i%6 == 1 {
					if action.Kind != "container" || action.Operation != "build" || action.ID != "stopped-id" || action.Scope != "service" {
						t.Fatalf("wrong build payload: %#v", action)
					}
				} else if action.Kind != "volume" || action.Operation != "delete" || action.ID != "unused-volume" || !action.Confirmed {
					t.Fatalf("wrong cleanup payload: %#v", action)
				}
			}
		})
	}
}

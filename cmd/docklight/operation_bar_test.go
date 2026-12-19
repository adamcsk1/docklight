package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"docklight/internal/management"
)

func TestOperationReadErrors(t *testing.T) {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[1])
		w.WriteHeader(code)
	}))
	defer agent.Close()
	for _, status := range []int{400, 401, 403, 404, 405, 409, 413, 500} {
		h := &Host{URL: agent.URL + "/" + strconv.Itoa(status), client: agent.Client()}
		var current, explicit PageData
		loadOperation(httptest.NewRequest("GET", "/", nil), h, &current)
		if (current.Error == "") != (status == http.StatusNotFound) {
			t.Errorf("current job HTTP %d: %q", status, current.Error)
		}
		loadOperation(httptest.NewRequest("GET", "/?job=expired", nil), h, &explicit)
		if explicit.Error == "" || strings.Contains(explicit.Error, "submitted") ||
			status == http.StatusNotFound && explicit.Error != "Operation result unavailable or expired." {
			t.Errorf("explicit job HTTP %d: %q", status, explicit.Error)
		}
	}
}

func TestFullDashboardRequiresOperationStatusForActions(t *testing.T) {
	a := newTestApp(t)
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/legacy/v1/jobs/current", "/legacy/v1/jobs/expired":
			http.NotFound(w, r)
		case "/offline/v1/jobs/current", "/offline/v1/jobs/expired":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_ = json.NewEncoder(w).Encode(management.Inventory{
				Containers: []management.Container{{ID: "one", Name: "web", State: "running"}},
				Resources:  []management.Resource{{ID: "data", Name: "data", Kind: "volume"}},
			})
		}
	}))
	defer agent.Close()
	for _, id := range []string{"legacy", "offline"} {
		a.cfg.Hosts = append(a.cfg.Hosts, Host{ID: id, Name: id, URL: agent.URL + "/" + id, client: agent.Client()})
	}
	cookie := session(t, a)
	for id, status := range map[string]int{"legacy": http.StatusGone, "offline": http.StatusBadGateway} {
		r := httptest.NewRequest("GET", a.withBase("/operation")+"?host="+id+"&job=expired", nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != status {
			t.Errorf("%s poll: got %d, want %d", id, w.Code, status)
		}
	}
	for _, query := range []string{"legacy", "legacy&job=expired", "offline", "offline&view=cleanup"} {
		r := httptest.NewRequest("GET", a.withBase("/")+"?full=1&host="+query, nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, `data-container-id="one"`) || !strings.Contains(body, `>data</strong>`) {
			t.Fatalf("%s: inventory unavailable", query)
		}
		if strings.Contains(body, `action="/docklight/action"`) != (query == "legacy") {
			t.Errorf("%s: unexpected mutation availability", query)
		}
	}
}

func TestOperationBarRequiresCompatibleTab(t *testing.T) {
	a, _ := presentationApp(t)
	cookie := session(t, a)
	r := httptest.NewRequest("GET", a.withBase("/operation-panel")+"?host=pi&job=presentation-job", nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, r)
	requireDocklightError(t, w, http.StatusConflict, "Reload this tab")

	for path, header := range map[string]string{"/": "X-Docklight-Page", "/operation-panel": "X-Docklight-Fetch"} {
		for _, current := range []bool{false, true} {
			r := httptest.NewRequest("GET", a.withBase(path)+"?host=pi&job=presentation-job", nil)
			r.AddCookie(cookie)
			r.Header.Set(header, "1")
			if current {
				r.Header.Set("X-Docklight-Operation-Bar", "1")
			}
			w := httptest.NewRecorder()
			a.routes().ServeHTTP(w, r)
			if !current {
				requireDocklightError(t, w, http.StatusConflict, "Reload this tab")
			}
			if strings.Contains(w.Body.String(), "data-operation-url") != current {
				t.Fatalf("%s: incompatible operation markup for current=%t", path, current)
			}
		}
	}
}

func TestOperationBarRestoresSummaryWithoutAcknowledgement(t *testing.T) {
	a := newTestApp(t)
	job := management.Job{
		ID: "job-1", Status: "failed", Started: "2026-03-01T10:42:11.123Z",
		Action: management.Action{Kind: "container", Operation: "upgrade", ID: strings.Repeat("a", 64)},
		Output: "<script>failed</script>",
	}
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/inventory" {
			_ = json.NewEncoder(w).Encode(management.Inventory{})
			return
		}
		_ = json.NewEncoder(w).Encode(job)
	}))
	defer agent.Close()
	a.cfg.Hosts = []Host{{ID: "local", Name: "Local", URL: agent.URL, Token: strings.Repeat("t", 32), AllowHTTP: true}}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	cookie := session(t, a)
	// Legacy storage must not be required for either dashboard path.
	if _, err := a.db.Exec(`DROP TABLE output_acknowledgements`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/?host=local", "/?host=local&view=cleanup", "/operation-panel?host=local", "/operation-panel?host=local&job=job-1"} {
		r := httptest.NewRequest("GET", "https://docklight.local/docklight"+path, nil)
		if strings.HasPrefix(path, "/operation-panel") {
			r.Header.Set("X-Docklight-Operation-Bar", "1")
		}
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		body := w.Body.String()
		_, bar, ok := strings.Cut(body, `<details class="operation-bar"`)
		summary, _, _ := strings.Cut(bar, "</summary>")
		if w.Code != 200 || !ok || !strings.Contains(summary, `data-status="failed">`) || !strings.Contains(summary, "upgrade container") || !strings.Contains(summary, "2026-03-01 10:42 UTC") || !strings.Contains(summary, ">failed</span>") {
			t.Fatalf("%s: missing collapsed failure summary: %s", path, body)
		}
		if !strings.Contains(body, "&lt;script&gt;failed&lt;/script&gt;") || strings.Contains(body, "/operation/acknowledge") {
			t.Fatalf("%s: lost escaped output or rendered obsolete form", path)
		}
	}
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, formRequest(a, cookie, "/operation/acknowledge", url.Values{"job": {"job-1"}}))
	if w.Code != http.StatusNotFound {
		t.Fatalf("retired acknowledgement route: %d", w.Code)
	}
}

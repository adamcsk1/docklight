package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"docklight/internal/management"
)

func TestContainerLogsRequireExplicitTargetAndSession(t *testing.T) {
	a := newTestApp(t)
	var calls atomic.Int32
	id := strings.Repeat("b", 64)
	token := strings.Repeat("p", 32)
	const text = "<script>container log</script>\n"
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.URL.RequestURI() != "/v1/containers/"+id+"/logs?tail=100&timestamps=true" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("incorrect log target, options or token")
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Docklight-Log-Truncated", "1")
		_, _ = w.Write([]byte(text))
	}))
	defer agent.Close()
	a.cfg.Hosts = []Host{
		{ID: "local", Name: "Local", URL: agent.URL, Token: strings.Repeat("l", 32), AllowHTTP: true},
		{ID: "pi", Name: "Pi", URL: agent.URL, Token: token, AllowHTTP: true},
	}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	cookie := session(t, a)
	handler := a.routes()
	get := func(query string, auth, async bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", a.withBase("/logs?")+query, nil)
		if auth {
			r.AddCookie(cookie)
		}
		if async {
			r.Header.Set("X-Docklight-Fetch", "1")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), token) {
			t.Fatal("cacheable log response or leaked token")
		}
		return w
	}
	target := "host=pi&id=" + id
	if get(target, false, false).Code != 302 || get(target, false, true).Code != 401 {
		t.Fatal("log route did not require a session")
	}
	for _, query := range []string{"id=" + id, "host=pi", "host=missing&id=" + id, "host=pi&id=web",
		target + "&host=local", target + "&id=" + id, target + "&tail=-1", target + "&timestamps=yes", target + "&filter=local"} {
		if got := get(query, true, true).Code; got != 400 {
			t.Errorf("query %q: HTTP %d", query, got)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid log requests contacted an agent")
	}
	if w := get("host=pi&id=invalid", true, false); !strings.Contains(w.Body.String(), `href="/docklight/?host=pi&amp;full=1"`) {
		t.Fatal("manual log error lost the server-rendered dashboard link")
	}
	query := target + "&timestamps=true&tail=100"
	w := get(query, true, true)
	if w.Code != 200 || w.Body.String() != text || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("X-Docklight-Log-Truncated") != "1" {
		t.Fatalf("invalid plain text response: HTTP %d", w.Code)
	}
	w = get(query, true, false)
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<script") || !strings.Contains(body, "&lt;script&gt;container log&lt;/script&gt;") ||
		!strings.Contains(body, "Earlier output truncated") ||
		!strings.Contains(body, `action="/docklight/logs"`) || !strings.Contains(body, `href="/docklight/?host=pi&amp;full=1"`) || calls.Load() != 2 {
		t.Fatal("manual log page failed to escape text, preserve host or isolate requests")
	}
}

func TestContainerLogsRejectInvalidAgentResponses(t *testing.T) {
	a := newTestApp(t)
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("tail") {
		case "100":
			http.Error(w, "private agent error", 502)
		case "500":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("private HTML"))
		case "1000":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("private" + strings.Repeat("x", management.MaxLogBytes)))
		default:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("private partial snapshot"))
		}
	}))
	defer agent.Close()
	a.cfg.Hosts = []Host{{ID: "pi", URL: agent.URL, client: agent.Client()}}
	cookie := session(t, a)
	for _, options := range []string{"&tail=100", "&tail=500", "&tail=1000", ""} {
		r := httptest.NewRequest("GET", a.withBase("/logs?host=pi&id=")+strings.Repeat("a", 64)+options, nil)
		r.AddCookie(cookie)
		r.Header.Set("X-Docklight-Fetch", "1")
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != 502 || strings.Contains(w.Body.String(), "private") || !strings.Contains(w.Body.String(), "logging driver") {
			t.Errorf("invalid agent log response not contained for %q: HTTP %d", options, w.Code)
		}
	}
}

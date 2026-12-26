package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestActionRejectionsAndUncertainOutcomes(t *testing.T) {
	for _, status := range []int{202, 400, 401, 403, 404, 405, 409, 413, 500, 502} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			a := newTestApp(t)
			agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "private-token-diagnostic", status) }))
			defer agent.Close()
			a.cfg.Hosts = []Host{{ID: "local", Name: "Local", URL: agent.URL, Token: strings.Repeat("s", 32), AllowHTTP: true}}
			if err := configureHosts(a.cfg.Hosts); err != nil {
				t.Fatal(err)
			}
			cookie := session(t, a)
			values := url.Values{"host": {"local"}, "kind": {"container"}, "id": {"target"}, "operation": {"stop"}}
			w := httptest.NewRecorder()
			a.routes().ServeHTTP(w, formRequest(a, cookie, "/action", values))
			body := w.Body.String()
			requireDocklightError(t, w, 502, "")
			if (w.Header().Get("X-Docklight-Outcome") == "rejected") != (status >= 400 && status < 500) {
				t.Fatal("only definite agent rejections may unlock the UI without reconnecting")
			}
			if w.Code != 502 || strings.Contains(body, "private-token") || strings.Contains(body, "outcome may be unknown") != (status >= 500 || status == 202) {
				t.Fatalf("misleading rejection: %d %s", w.Code, body)
			}
		})
	}
}

func TestActionTransportFailureKeepsUncertainWarning(t *testing.T) {
	a := newTestApp(t)
	agent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	agent.Close()
	a.cfg.Hosts = []Host{{ID: "local", Name: "Local", URL: agent.URL, Token: strings.Repeat("s", 32), AllowHTTP: true}}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, formRequest(a, session(t, a), "/action", url.Values{"host": {"local"}, "kind": {"container"}, "id": {"target"}, "operation": {"stop"}}))
	requireDocklightError(t, w, 502, "outcome may be unknown")
	if w.Code != 502 || !strings.Contains(w.Body.String(), "outcome may be unknown") {
		t.Fatalf("transport failure misreported: %d %s", w.Code, w.Body.String())
	}
}

func TestRollbackRequiresIndependentConfirmation(t *testing.T) {
	a, actions := presentationApp(t)
	cookie := session(t, a)
	selection := strings.Repeat("c", 64)
	values := url.Values{"host": {"pi"}, "kind": {"container"}, "id": {"stopped-id"}, "operation": {"rollback"}, "scope": {"service"}, "rollback_selection": {selection}}
	for _, confirmed := range []bool{false, true} {
		if confirmed {
			values.Set("confirmed", "yes")
		}
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, formRequest(a, cookie, "/action", values))
		if !confirmed {
			if w.Code != 400 || len(actions) != 0 {
				t.Fatal("unconfirmed rollback sent")
			}
		} else if w.Code != 303 || len(actions) != 1 || (<-actions).RollbackSelection != selection {
			t.Fatalf("rollback selection lost: %d", w.Code)
		}
	}
}

func TestActionValidationExplainsMissingConfirmation(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Hosts = []Host{{ID: "local", Name: "Local"}}
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, formRequest(a, session(t, a), "/action", url.Values{"host": {"local"}, "kind": {"volume"}, "id": {"data"}, "operation": {"delete"}}))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "explicit confirmation required") || strings.Contains(w.Body.String(), "unknown") {
		t.Fatalf("missing validation: %d %s", w.Code, w.Body.String())
	}
}

func TestComposeActionRequiresScopeBeforeSubmission(t *testing.T) {
	a, actions := presentationApp(t)
	cookie := session(t, a)
	for _, operation := range []string{"build", "upgrade", "recreate"} {
		w := httptest.NewRecorder()
		values := url.Values{"host": {"pi"}, "kind": {"container"}, "id": {"stopped-id"}, "operation": {operation}, "scope": {""}}
		a.routes().ServeHTTP(w, formRequest(a, cookie, "/action", values))
		requireDocklightError(t, w, http.StatusBadRequest, "requires service or stack scope")
	}
	if len(actions) != 0 {
		t.Fatal("single-container Compose action reached the agent")
	}
}

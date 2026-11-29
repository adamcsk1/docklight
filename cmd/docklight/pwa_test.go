package main

import (
	"bytes"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"docklight/internal/management"
)

func TestBrowserShellDoesNotWaitForAgents(t *testing.T) {
	for _, base := range []string{"/", "/docklight"} {
		t.Run(base, func(t *testing.T) {
			a := newTestApp(t)
			a.cfg.BaseURL = base
			var calls atomic.Int32
			agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == "/v1/jobs/current" {
					_, _ = w.Write([]byte("null"))
					return
				}
				_ = json.NewEncoder(w).Encode(management.Inventory{Commit: "test-commit"})
			}))
			defer agent.Close()
			a.cfg.Hosts = []Host{{ID: "local", Name: "Local", URL: agent.URL, Token: strings.Repeat("t", 32), AllowHTTP: true}}
			if err := configureHosts(a.cfg.Hosts); err != nil {
				t.Fatal(err)
			}
			cookie := session(t, a)
			handler := a.routes()
			for _, mode := range []string{"shell", "worker", "ajax", "noscript"} {
				destination := a.withBase("/") + "?host=local&view=cleanup"
				if mode == "noscript" {
					destination += "&full=1"
				}
				r := httptest.NewRequest("GET", "https://docklight.local"+destination, nil)
				r.Header.Set("Sec-Fetch-Dest", "document")
				if mode == "worker" {
					r.Header.Set("Sec-Fetch-Dest", "empty")
					r.Header.Set("Accept", "text/html,application/xhtml+xml")
				}
				if mode == "ajax" {
					r.Header.Set("X-Docklight-Page", "1")
				}
				r.AddCookie(cookie)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != 200 {
					t.Fatalf("%s: %d %s", mode, w.Code, w.Body.String())
				}
				if mode == "shell" || mode == "worker" {
					if calls.Load() != 0 || !strings.Contains(w.Body.String(), "data-loading") || !strings.Contains(w.Body.String(), "full=1") || strings.Contains(w.Body.String(), "data-inventory ") {
						t.Fatal("shell must not read an agent; must provide a no-JavaScript link")
					}
				} else if !strings.Contains(w.Body.String(), "data-inventory ") || strings.Contains(w.Body.String(), "data-loading") || calls.Load() == 0 {
					t.Fatalf("%s did not render inventory", mode)
				}
			}
		})
	}
}

func TestAsyncActionsKeepValidationAndReturnDestination(t *testing.T) {
	a, actions := presentationApp(t)
	cookie := session(t, a)
	for _, csrf := range []bool{false, true} {
		values := url.Values{"host": {"pi"}, "kind": {"container"}, "id": {"stopped-id"}, "operation": {"start"}}
		if csrf {
			values.Set("csrf_token", a.csrfToken(cookie.Value))
		}
		r := formRequest(a, nil, "/action", values)
		r.AddCookie(cookie)
		r.Header.Set("X-Docklight-Page", "1")
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if !csrf {
			if w.Code != 403 || len(actions) != 0 {
				t.Fatal("AJAX bypassed CSRF validation")
			}
			continue
		}
		var result map[string]string
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result["location"] != "/docklight/?host=pi&job=presentation-job" || len(actions) != 1 {
			t.Fatalf("async submission: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestPWAMetadataAndAssetsRespectBaseURL(t *testing.T) {
	for _, base := range []string{"/", "/docklight"} {
		t.Run(base, func(t *testing.T) {
			a := newTestApp(t)
			a.cfg.BaseURL = base
			handler := a.routes()
			get := func(path string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest("GET", "https://docklight.local"+a.withBase(path), nil))
				if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("asset %s: %d", path, w.Code)
				}
				return w
			}
			manifest := get("/manifest.webmanifest")
			var data struct {
				ID, Name, Scope, Display string
				StartURL                 string `json:"start_url"`
				Icons                    []struct{ Src, Sizes, Purpose string }
			}
			if json.Unmarshal(manifest.Body.Bytes(), &data) != nil || data.ID != a.withBase("/") || data.Scope != a.withBase("/") || data.StartURL != data.Scope || data.Display != "standalone" || len(data.Icons) != 2 || manifest.Header().Get("Content-Type") != "application/manifest+json" {
				t.Fatalf("invalid manifest: %s", manifest.Body.String())
			}
			for i, size := range []int{192, 512} {
				icon := get(strings.TrimPrefix(data.Icons[i].Src, a.withBase("")))
				config, err := png.DecodeConfig(bytes.NewReader(icon.Body.Bytes()))
				if err != nil || config.Width != size || config.Height != size || data.Icons[i].Purpose != "any maskable" {
					t.Fatal("invalid PWA icon")
				}
			}
			worker := get("/sw.js")
			if strings.Contains(worker.Body.String(), "__ASSET_VERSION__") || !strings.Contains(worker.Header().Get("Content-Type"), "javascript") {
				t.Fatal("service worker version or MIME type missing")
			}
			get("/static/pwa.js")
			get("/static/offline.html")
			login := get("/login")
			if !strings.Contains(login.Body.String(), `href="`+a.withBase("/manifest.webmanifest")+`"`) {
				t.Fatal("manifest not linked")
			}
		})
	}
}

func TestBrowserAsyncUIAndPWA(t *testing.T) {
	if os.Getenv("DOCKLIGHT_UI_BROWSER_TEST") != "1" {
		t.Skip("set DOCKLIGHT_UI_BROWSER_TEST=1 with Playwright installed")
	}
	for _, base := range []string{"/", "/docklight"} {
		t.Run(base, func(t *testing.T) {
			a, _ := presentationApp(t)
			a.cfg.BaseURL = base
			server := httptest.NewServer(a.routes())
			defer server.Close()
			output, err := exec.Command("node", "../../scripts/async-pwa-smoke.cjs", server.URL+a.withBase("")).CombinedOutput()
			t.Log(string(output))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

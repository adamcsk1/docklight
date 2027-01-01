package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (app *App) loginPage(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("docklight_session")
	if err == nil && app.validSession(cookie.Value) {
		http.Redirect(w, r, app.withBase("/"), http.StatusFound)
		return
	}
	app.render(w, r, "login.html", PageData{Title: "Login", SessionExpired: err == nil || r.URL.Query().Get("expired") == "1"})
}

func (app *App) login(w http.ResponseWriter, r *http.Request) {
	remote := clientKey(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	valid, blocked := app.checkPassword(remote, r.PostForm.Get("password"))
	if blocked {
		app.render(w, r, "login.html", PageData{Title: "Login", Error: "Too many failed login attempts. Try again later."})
		return
	}
	if !valid {
		log.Printf("failed admin login from %q", remote)
		app.render(w, r, "login.html", PageData{Title: "Login", Error: "Invalid password", PasswordInvalid: true})
		return
	}
	token, expires := app.createSession()
	http.SetCookie(w, &http.Cookie{Name: "docklight_session", Value: token, Path: app.cookiePath(), Expires: expires, HttpOnly: true, Secure: app.cookieSecure(r), SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, app.withBase("/"), http.StatusFound)
}

func (app *App) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("docklight_session"); err == nil {
		app.sessionMu.Lock()
		delete(app.sessions, cookie.Value)
		app.sessionMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "docklight_session", Value: "", Path: app.cookiePath(), MaxAge: -1, HttpOnly: true, Secure: app.cookieSecure(r), SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, app.withBase("/login"), http.StatusFound)
}

func (app *App) cookieSecure(r *http.Request) bool {
	if app.cfg.CookieSecure || r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (app *App) cookiePath() string {
	if app.cfg.BaseURL == "/" {
		return "/"
	}
	return app.cfg.BaseURL
}

func (app *App) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("docklight_session")
		var session uiSession
		if err == nil {
			session = app.sessionInfo(cookie.Value)
		}
		if session.csrf == "" {
			// Cached clients send X-Docklight-Page but only understand redirects.
			if r.Header.Get("X-Docklight-Fetch") == "1" {
				w.Header().Set("Location", app.withBase("/login"))
				http.Error(w, "session expired", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, app.withBase("/login"), http.StatusFound)
			return
		}
		// In-page reads retain the dashboard's forms and accordion state across polls.
		if r.Method == http.MethodGet && r.Header.Get("X-Docklight-Fetch") == "1" && r.Header.Get("X-Docklight-Page") != "1" {
			w.Header().Set("X-Docklight-View", session.viewID)
		}
		if requestHasSideEffects(r) && !validRequestOrigin(r) {
			http.Error(w, "bad request origin", http.StatusForbidden)
			return
		}
		if requestHasSideEffects(r) && !app.validCSRFToken(cookie.Value, r) {
			http.Error(w, "bad csrf token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (app *App) validCSRFToken(sessionCookie string, r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		return false
	}
	provided := r.PostForm.Get("csrf_token")
	expected := app.csrfToken(sessionCookie)
	return provided != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func requestHasSideEffects(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
}

func validRequestOrigin(r *http.Request) bool {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	origin := r.Header.Get("Origin")
	if origin != "" {
		parsed, err := url.Parse(origin)
		return err == nil && parsed.Scheme == scheme && parsed.User == nil && sameHost(parsed.Host, r.Host)
	}
	referer := r.Header.Get("Referer")
	if referer == "" {
		return false
	}
	parsed, err := url.Parse(referer)
	return err == nil && parsed.Scheme == scheme && parsed.User == nil && sameHost(parsed.Host, r.Host)
}

func sameHost(a, b string) bool {
	return strings.EqualFold(a, b)
}

func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

func (app *App) loginBlocked(key string) bool {
	app.loginMu.Lock()
	defer app.loginMu.Unlock()
	return app.loginBlockedLocked(key)
}

func (app *App) loginBlockedLocked(key string) bool {
	for key, attempt := range app.logins {
		if time.Since(time.Unix(attempt.FirstSeen, 0)) > 15*time.Minute {
			delete(app.logins, key)
		}
	}
	attempt, ok := app.logins[key]
	if !ok {
		return len(app.logins) >= 4096
	}
	if time.Since(time.Unix(attempt.FirstSeen, 0)) > 15*time.Minute {
		delete(app.logins, key)
		return false
	}
	return attempt.Count >= 8
}

func (app *App) checkPassword(key, password string) (valid, blocked bool) {
	app.loginMu.Lock()
	defer app.loginMu.Unlock()
	if app.loginBlockedLocked(key) {
		return false, true
	}
	if subtle.ConstantTimeCompare([]byte(password), []byte(app.cfg.AdminPassword)) == 1 {
		delete(app.logins, key)
		return true, false
	}
	if app.logins == nil {
		app.logins = make(map[string]loginAttempt)
	}
	attempt := app.logins[key]
	if attempt.FirstSeen == 0 || time.Since(time.Unix(attempt.FirstSeen, 0)) > 15*time.Minute {
		attempt = loginAttempt{FirstSeen: time.Now().Unix()}
	}
	attempt.Count++
	app.logins[key] = attempt
	return false, false
}

type uiSession struct {
	csrf, viewID string
	expires      time.Time
}

func (app *App) createSession() (string, time.Time) {
	token := rand.Text()
	// Scope tab preferences to this login without storing either credential in browser storage.
	s := uiSession{csrf: rand.Text(), viewID: rand.Text(), expires: time.Now().Add(24 * time.Hour)}
	app.sessionMu.Lock()
	defer app.sessionMu.Unlock()
	if app.sessions == nil {
		app.sessions = make(map[string]uiSession)
	}
	app.sessions[token] = s
	return token, s.expires
}

func (app *App) sessionCleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			app.sessionMu.Lock()
			maps.DeleteFunc(app.sessions, func(_ string, s uiSession) bool { return !now.Before(s.expires) })
			app.sessionMu.Unlock()
		}
	}
}

func (app *App) validSession(token string) bool {
	return app.csrfToken(token) != ""
}

func (app *App) csrfToken(token string) string {
	return app.sessionInfo(token).csrf
}

func (app *App) sessionInfo(token string) uiSession {
	app.sessionMu.Lock()
	defer app.sessionMu.Unlock()
	s := app.sessions[token]
	if !time.Now().Before(s.expires) {
		return uiSession{}
	}
	return s
}

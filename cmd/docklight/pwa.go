package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

func (app *App) pwaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+app.withBase("/manifest.webmanifest"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": app.withBase("/"), "name": "Docklight", "short_name": "Docklight",
			"start_url": app.withBase("/"), "scope": app.withBase("/"),
			"display": "standalone", "background_color": "#08090b", "theme_color": "#08090b",
			"icons": []map[string]string{
				{"src": app.withBase("/static/icon-192.png"), "sizes": "192x192", "type": "image/png", "purpose": "any maskable"},
				{"src": app.withBase("/static/icon-512.png"), "sizes": "512x512", "type": "image/png", "purpose": "any maskable"},
			},
		})
	})
	// Content-derived versions also work for local builds without a Git commit label.
	hash := sha256.New()
	assets, _ := webFS.ReadDir("static")
	for _, asset := range assets {
		content, _ := webFS.ReadFile("static/" + asset.Name())
		_, _ = hash.Write([]byte(asset.Name()))
		_, _ = hash.Write(content)
	}
	worker, _ := webFS.ReadFile("static/sw.js")
	worker = []byte(strings.ReplaceAll(string(worker), "__ASSET_VERSION__", fmt.Sprintf("%x", hash.Sum(nil))))
	mux.HandleFunc("GET "+app.withBase("/sw.js"), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(worker)
	})
}

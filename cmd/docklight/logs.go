package main

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"docklight/internal/management"
)

func (app *App) containerLogs(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["host"]) != 1 || query.Get("host") == "" || len(query["id"]) != 1 {
		http.Error(w, "explicit host and container required", http.StatusBadRequest)
		return
	}
	h, err := app.host(query.Get("host"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := query.Get("id")
	query.Del("host")
	query.Del("id")
	req, err := management.ParseLogRequest(id, query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	path := "/v1/containers/" + req.ID + "/logs?" + query.Encode()
	var data []byte
	var truncated bool
	err = h.requestWith(r.WithContext(ctx), http.MethodGet, path, nil, func(res *http.Response) error {
		typ, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if res.StatusCode != http.StatusOK || err != nil || typ != "text/plain" {
			return errors.New("unexpected agent log response")
		}
		truncated = res.Header.Get(management.LogTruncatedHeader) == "1"
		var readErr error
		data, readErr = io.ReadAll(io.LimitReader(res.Body, management.MaxLogBytes+1))
		return readErr
	})
	if err != nil || len(data) > management.MaxLogBytes {
		http.Error(w, "Logs unavailable. Check the agent, container and Docker logging driver.", http.StatusBadGateway)
		return
	}
	if r.Header.Get("X-Docklight-Fetch") == "1" {
		if truncated {
			w.Header().Set(management.LogTruncatedHeader, "1")
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(data)
		return
	}
	app.render(w, r, "logs.html", PageData{
		Title: "Container logs", HostID: h.ID, NoScript: true, LogRequest: req, LogOutput: string(data), LogTruncated: truncated,
	})
}

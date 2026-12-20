package management

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// MaxLogBytes bounds the plain-text snapshot at both ends of the agent connection.
const MaxLogBytes = 256 << 10

// LogTruncatedHeader marks a clipped snapshot without adding synthetic log lines.
const LogTruncatedHeader = "X-Docklight-Log-Truncated"

var fullContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// LogRequest selects a bounded snapshot of one container's stdout and stderr.
type LogRequest struct {
	ID, Tail   string
	Timestamps bool
}

// ParseLogRequest validates the same fixed options at the UI and agent boundaries.
func ParseLogRequest(id string, query url.Values) (LogRequest, error) {
	req := LogRequest{ID: id, Tail: "500"}
	if !fullContainerID.MatchString(id) {
		return LogRequest{}, errors.New("full container ID required")
	}
	for key, values := range query {
		if len(values) != 1 {
			return LogRequest{}, errors.New("expected one value per log option")
		}
		switch key {
		case "tail":
			if values[0] != "100" && values[0] != "500" && values[0] != "1000" {
				return LogRequest{}, errors.New("invalid log line limit")
			}
			req.Tail = values[0]
		case "timestamps":
			if values[0] != "true" && values[0] != "false" {
				return LogRequest{}, errors.New("invalid log timestamp option")
			}
			req.Timestamps = values[0] == "true"
		default:
			return LogRequest{}, errors.New("unknown log option")
		}
	}
	return req, nil
}

// A single Docker log line can exceed the entire budget. Keep the newest bytes.
type logTail struct {
	buf       bytes.Buffer
	truncated bool
}

func (t *logTail) Write(p []byte) (int, error) {
	n := len(p)
	if excess := t.buf.Len() + n - MaxLogBytes; excess > 0 {
		t.truncated = true
		t.buf.Next(excess)
		if n > MaxLogBytes {
			p = p[n-MaxLogBytes:]
		}
	}
	t.buf.Write(p)
	return n, nil
}

func (s *Server) containerLogs(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid log query", http.StatusBadRequest)
		return
	}
	req, err := ParseLogRequest(r.PathValue("id"), query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args := []string{"container", "logs", "--tail", req.Tail}
	if req.Timestamps {
		args = append(args, "--timestamps")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var tail logTail
	if err := s.Engine.Run(ctx, "", &tail, append(args, req.ID)...); err != nil {
		http.Error(w, "Logs unavailable. Check the container and its Docker logging driver.", http.StatusBadGateway)
		return
	}
	// Docker accepts names that look like IDs. Verify after reading, before releasing any bytes.
	id, err := s.Engine.capture(ctx, "container", "inspect", "--format", "{{.Id}}", req.ID)
	if err != nil || strings.TrimSpace(id) != req.ID {
		http.Error(w, "Cannot verify the requested container.", http.StatusBadGateway)
		return
	}
	if tail.truncated {
		w.Header().Set(LogTruncatedHeader, "1")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(bytes.ToValidUTF8(tail.buf.Bytes(), []byte("?")))
}

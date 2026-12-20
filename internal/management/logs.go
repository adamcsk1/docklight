package management

import (
	"bytes"
	"context"
	"encoding/json"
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

func withoutLogTimestamp(line []byte) []byte {
	stamp, text, ok := bytes.Cut(line, []byte(" "))
	if _, err := time.Parse(time.RFC3339Nano, string(stamp)); !ok || err != nil {
		return nil
	}
	return text
}

// Docker multiplexes driver errors separately except with a TTY, where the CLI
// can exit successfully with an error in stdout. Verify only ambiguous messages.
func (e *Engine) verifyTTYLogs(ctx context.Context, req LogRequest, data []byte) bool {
	marker := []byte("Error grabbing logs: ")
	if !bytes.Contains(data, marker) {
		return true
	}
	var pending [][]byte
	for line := range bytes.Lines(data) {
		if !bytes.Contains(line, marker) {
			continue
		}
		if req.Timestamps {
			line = withoutLogTimestamp(line)
			if line == nil {
				return false
			}
		}
		pending = append(pending, line)
	}

	// Newer daemons return JSON records. Older ones timestamp application
	// messages but leave driver errors unprefixed, even with --timestamps.
	var probe logTail
	probeCtx := context.WithValue(ctx, dockerAcceptKey{}, "application/jsonl")
	if err := e.Run(probeCtx, "", &probe, "container", "logs", "--tail", req.Tail, "--timestamps", req.ID); err != nil {
		return false
	}
	records := probe.buf.Bytes()
	if probe.truncated {
		_, records, _ = bytes.Cut(records, []byte("\n"))
	}
	for line := range bytes.Lines(records) {
		if line[0] == '{' {
			var record struct{ Source, Line, Error string }
			if json.Unmarshal(line, &record) != nil || record.Error != "" || (record.Source != "stdout" && record.Source != "stderr") {
				return false
			}
			line = []byte(record.Line)
		} else {
			line = withoutLogTimestamp(line)
			// A diagnostic can follow a partial message without a newline.
			if line == nil || bytes.LastIndex(line, marker) > 0 {
				return false
			}
		}
		if len(pending) > 0 && bytes.Equal(pending[0], line) {
			pending = pending[1:]
		}
	}
	if len(pending) != 0 {
		return false
	}
	id, err := e.capture(ctx, "container", "inspect", "--format", "{{.Id}}", req.ID)
	return err == nil && strings.TrimSpace(id) == req.ID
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
	const unavailable = "Logs unavailable. Check the container and its Docker logging driver."
	var tail logTail
	if err := s.Engine.Run(ctx, "", &tail, append(args, req.ID)...); err != nil {
		http.Error(w, unavailable, http.StatusBadGateway)
		return
	}
	// Docker accepts names that look like IDs. Verify after reading, before releasing any bytes.
	raw, err := s.Engine.capture(ctx, "container", "inspect", "--format", "{{.Id}} {{.Config.Tty}}", req.ID)
	target := strings.Fields(raw)
	if err != nil || len(target) != 2 || target[0] != req.ID || (target[1] != "true" && target[1] != "false") {
		http.Error(w, "Cannot verify the requested container.", http.StatusBadGateway)
		return
	}
	if target[1] == "true" && !s.Engine.verifyTTYLogs(ctx, req, tail.buf.Bytes()) {
		http.Error(w, unavailable, http.StatusBadGateway)
		return
	}
	if tail.truncated {
		w.Header().Set(LogTruncatedHeader, "1")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(bytes.ToValidUTF8(tail.buf.Bytes(), []byte("?")))
}

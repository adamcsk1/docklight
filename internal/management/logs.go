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

const dockerLogTimestamp = "2006-01-02T15:04:05.000000000Z07:00 "

var ttyDiagnostic = []byte("Error grabbing logs: ")

// JSON framing and escaping must not displace application text from the tail.
type ttyLogProbe struct {
	record               []byte
	limit                int
	text                 logTail
	timestamps           bool
	plaintextOnly        bool
	maybeSplitUTF8       bool
	bytesSinceDiagnostic int
}

func (p *ttyLogProbe) Write(data []byte) (int, error) {
	n := 0
	for part := range bytes.Lines(data) {
		if len(p.record) == 0 {
			// Legacy output can include a timestamp per fragment, up to 1,000 records.
			p.limit = MaxLogBytes + 1000*len(dockerLogTimestamp)
			if part[0] == '{' {
				// A byte can expand to six JSON characters, plus the record metadata.
				p.limit = 6*MaxLogBytes + 4096
			}
		}
		// Keep one extra byte to detect overflow, draining the rest up to the newline.
		keep := min(len(part), p.limit+1-len(p.record))
		p.record = append(p.record, part[:keep]...)
		n += len(part)
		if part[len(part)-1] == '\n' && !p.flush() {
			return n, errors.New("invalid Docker log record")
		}
	}
	return n, nil
}

func (p *ttyLogProbe) flush() bool {
	line := p.record
	p.record = line[:0]
	if len(line) == 0 {
		return true
	}
	if line[0] == '{' {
		if p.plaintextOnly {
			return false
		}
		var record struct {
			Source, Line, Error string
			Timestamp           time.Time
		}
		if len(line) > p.limit || json.Unmarshal(line, &record) != nil || record.Error != "" || (record.Source != "stdout" && record.Source != "stderr") {
			return false
		}
		// Docker prefixes each fragment, even when it continues the same line.
		if p.timestamps {
			p.text.Write(record.Timestamp.AppendFormat(nil, dockerLogTimestamp))
		}
		// JSON encoding replaces a partial UTF-8 character at a fragment boundary.
		p.maybeSplitUTF8 = p.maybeSplitUTF8 || strings.HasSuffix(record.Line, "\ufffd")
		line = []byte(record.Line)
	} else {
		// A clipped leading line cannot confirm any later message.
		if len(line) > MaxLogBytes && p.text.buf.Len() == 0 && !bytes.Contains(line, ttyDiagnostic) {
			return true
		}
		// Legacy daemons leave driver errors unprefixed, sometimes after partial output.
		stamp, text, ok := bytes.Cut(line, []byte(" "))
		if _, err := time.Parse(time.RFC3339Nano, string(stamp)); !ok || err != nil {
			return false
		}
		if len(line) > p.limit {
			// Neither this clipped line nor earlier output can confirm a pending message.
			p.text.buf.Reset()
			p.bytesSinceDiagnostic = 0
			return true
		}
		// A driver diagnostic cannot span two timestamped application fragments.
		if at := bytes.LastIndex(text, ttyDiagnostic); at > 0 {
			p.bytesSinceDiagnostic = len(text) - at
		} else if p.bytesSinceDiagnostic > 0 {
			p.bytesSinceDiagnostic += len(line)
		}
		if !p.timestamps {
			const fragment = 16 << 10
			prefix := line[:len(stamp)+1]
			for {
				// Only timestamps after the marker count toward its distance from the end.
				if p.bytesSinceDiagnostic > len(text) {
					p.bytesSinceDiagnostic -= len(prefix)
				}
				if len(text) <= fragment || !bytes.HasPrefix(text[fragment:], prefix) {
					break
				}
				p.text.Write(text[:fragment])
				text = text[fragment+len(prefix):]
			}
			line = text
		}
	}
	p.text.Write(line)
	return true
}

func (p *ttyLogProbe) matches(pending [][]byte) bool {
	for line := range bytes.Lines(p.text.buf.Bytes()) {
		if len(pending) > 0 && bytes.Equal(pending[0], line) {
			pending = pending[1:]
		}
	}
	return len(pending) == 0
}

// Docker multiplexes driver errors separately except with a TTY, where the CLI
// can exit successfully with an error in stdout. Verify only ambiguous messages.
func (e *Engine) verifyTTYLogs(ctx context.Context, req LogRequest, data []byte) bool {
	if !bytes.Contains(data, ttyDiagnostic) {
		return true
	}
	var pending [][]byte
	for line := range bytes.Lines(data) {
		if bytes.Contains(line, ttyDiagnostic) {
			pending = append(pending, line)
		}
	}

	for _, accept := range []string{"application/jsonl", "*/*"} {
		probe := ttyLogProbe{timestamps: req.Timestamps, plaintextOnly: accept == "*/*"}
		probeCtx := context.WithValue(ctx, dockerAcceptKey{}, accept)
		if err := e.Run(probeCtx, "", &probe, "container", "logs", "--tail", req.Tail, "--timestamps", req.ID); err != nil || !probe.flush() {
			return false
		}
		if probe.bytesSinceDiagnostic > 0 && probe.bytesSinceDiagnostic <= MaxLogBytes {
			return false
		}
		if probe.matches(pending) {
			id, err := e.capture(ctx, "container", "inspect", "--format", "{{.Id}}", req.ID)
			return err == nil && strings.TrimSpace(id) == req.ID
		}
		// Only a potentially lossy JSON read warrants an exact timestamped plaintext retry.
		if !probe.maybeSplitUTF8 {
			return false
		}
	}
	return false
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
	// A JSON stream would carry driver errors without the plaintext diagnostic prefix.
	rawCtx := context.WithValue(ctx, dockerAcceptKey{}, "*/*")
	if err := s.Engine.Run(rawCtx, "", &tail, append(args, req.ID)...); err != nil {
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

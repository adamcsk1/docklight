package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestContainerLogs(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/containers/" + testID + "/logs"
	for _, tc := range []struct {
		method, path, token string
		status              int
	}{
		{"GET", path, "", 401},
		{"POST", path, testToken, 405},
		{"GET", "/v1/containers/" + testID[:12] + "/logs", testToken, 400},
		{"GET", "/v1/containers/" + testID[:63] + "g/logs", testToken, 400},
		{"GET", path + "?tail=all", testToken, 400},
		{"GET", path + "?tail=100&tail=500", testToken, 400},
		{"GET", path + "?timestamps=1", testToken, 400},
		{"GET", path + "?timestamps=%zz", testToken, 400},
		{"GET", path + "?follow=true", testToken, 400},
	} {
		if got := agentRequest(s, tc.method, tc.path, "", tc.token).Code; got != tc.status {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, got, tc.status)
		}
	}
	if len(f.calls) != 0 {
		t.Fatal("invalid log requests reached Docker")
	}
	if w := agentRequest(s, "GET", "/v1/inventory", "", testToken); w.Code != 200 || !strings.Contains(w.Body.String(), `"Logs":true`) {
		t.Fatal("log capability missing")
	}
	s.busy = true
	for query, options := range map[string]string{
		"":                           "--tail 500",
		"?tail=100&timestamps=false": "--tail 100",
		"?tail=1000&timestamps=true": "--tail 1000 --timestamps",
	} {
		f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
			if args[1] == "inspect" {
				_, err := io.WriteString(out, testID+" false\n")
				return err
			}
			if dir != "" || ctx.Value(dockerAcceptKey{}) != "*/*" || strings.Join(args, " ") != "container logs "+options+" "+testID {
				t.Fatalf("unexpected Docker command: %v", args)
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
				t.Fatal("unbounded log read")
			}
			_, err := io.WriteString(out, "<b>message</b>\n")
			return err
		}
		w := agentRequest(s, "GET", path+query, "", testToken)
		if w.Code != 200 || w.Body.String() != "<b>message</b>\n" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Docklight-Log-Truncated") != "" {
			t.Fatalf("invalid log snapshot: HTTP %d %q", w.Code, w.Body.String())
		}
	}
	if len(s.jobs) != 0 || !s.busy {
		t.Fatal("reading logs changed operation state")
	}
}

func TestContainerLogsOverrideOnlyDockerAccept(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	const config = `{"HttpHeaders":{"accept":"application/jsonl","X-Trace":"from,file"}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ env, want string }{
		{"", `"X-Trace=from,file"`},
		{`Accept=application/jsonl,"X-Trace=from,env", aCcEpT =application/json-seq`, `"X-Trace=from,env"`},
	} {
		t.Setenv("DOCKER_CUSTOM_HEADERS", tc.env)
		for _, accept := range []string{"*/*", "application/jsonl"} {
			got, err := dockerLogHeaders(accept)
			if err != nil || got != tc.want+",Accept="+accept || os.Getenv("DOCKER_CUSTOM_HEADERS") != tc.env {
				t.Fatal("Docker log format changed unrelated headers or the parent environment")
			}
		}
	}
	t.Setenv("DOCKER_CUSTOM_HEADERS", `"unterminated`)
	if _, err := dockerLogHeaders("*/*"); err == nil {
		t.Fatal("ignored malformed Docker headers")
	}
}

func TestContainerLogsRetainNewestBytesAndHideDockerErrors(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/containers/" + testID + "/logs"
	f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
		if args[1] == "inspect" {
			_, err := io.WriteString(out, testID+" false\n")
			return err
		}
		for _, chunk := range []string{"oldest", strings.Repeat("x", MaxLogBytes+1), "\xffnewest\n"} {
			if n, err := io.WriteString(out, chunk); err != nil || n != len(chunk) {
				t.Fatal("log writer rejected a large line")
			}
		}
		return nil
	}
	w := agentRequest(s, "GET", path, "", testToken)
	text := w.Body.String()
	if w.Code != 200 || w.Header().Get("X-Docklight-Log-Truncated") != "1" || len(text) != MaxLogBytes || !utf8.ValidString(text) ||
		!strings.HasPrefix(text, "xxx") || !strings.HasSuffix(text, "?newest\n") {
		t.Fatalf("invalid truncated snapshot: HTTP %d, %d bytes", w.Code, len(text))
	}
	f.e.Run = func(_ context.Context, _ string, out io.Writer, _ ...string) error {
		_, _ = io.WriteString(out, "private output")
		return errors.New("private driver diagnostic")
	}
	w = agentRequest(s, "GET", path, "", testToken)
	if w.Code != 502 || strings.Contains(w.Body.String(), "private") || !strings.Contains(w.Body.String(), "logging driver") {
		t.Fatalf("unsafe or unclear log error: HTTP %d", w.Code)
	}
}

func TestContainerLogsDistinguishTTYDriverErrors(t *testing.T) {
	const stamp = "2026-03-01T10:42:11.123456789Z "
	const message = "Error grabbing logs: private diagnostic\n"
	const stamped = "Error grabbing logs: " + stamp + "private diagnostic\n"
	encode := func(line string) string {
		return fmt.Sprintf(`{"Source":"stdout","Line":%q,"Timestamp":%q}`+"\n", line, strings.TrimSpace(stamp))
	}
	record := encode(message)
	first := fmt.Sprintf("%-16384s", "Error grabbing logs: application")
	last := strings.Repeat("x", 616) + "\r\n"
	split := encode(first) + encode(last)
	early := fmt.Sprintf("%-478s\r\n", "Error grabbing logs: application")
	other := fmt.Sprintf("%-478s\r\n", "ordinary line")
	fragment := strings.Repeat("x", 16<<10)
	crossing := fragment[:len(fragment)-10] + message
	long := strings.Repeat(fragment, 97) + "\r\n"
	longStamped := strings.Repeat(stamp+fragment, 97) + stamp + "\r\n"
	marked := fmt.Sprintf("%-16384s", "Error grabbing logs: outside the retained tail")
	clipped := stamp + fragment + stamp + marked + strings.Repeat(stamp+fragment, 16) + stamp + "\r\n"
	earlier := strings.Repeat(stamp+fragment, 79) + clipped
	old := "warning: " + message
	// Put the first byte of the embedded marker exactly at the start of the plain-text tail.
	filler := MaxLogBytes - 2*len(message) - 1
	padding := strings.Repeat("x", filler%len(other)) + "\n"
	end := padding + strings.Repeat(other, filler/len(other)) + message
	endStamped := padding + strings.Repeat(stamp+other, filler/len(other)) + stamp + message
	for _, tc := range []struct {
		name, output, verification string
		tty, timestamps, success   bool
	}{
		{"structured failure", message, `{"Error":"private diagnostic"}`, true, false, false},
		{"partial failure", "first\n" + message, record + `{"Error":"private diagnostic"}`, true, false, false},
		{"legacy failure", message, message, true, false, false},
		{"legacy partial failure", "first\n" + message, stamp + "first\n" + message, true, false, false},
		{"legacy unterminated line", "partial" + message, stamp + "partial" + message, true, false, false},
		{"legacy appended failure", "Error grabbing logs: partial" + message, stamp + "Error grabbing logs: partial" + message, true, false, false},
		{"timestamped failure", message, message, true, true, false},
		{"changed snapshot", message, stamp + "different\n", true, false, false},
		{"unconfirmed duplicate", message + message, record, true, false, false},
		{"malformed verification", message, `{"Line":`, true, false, false},
		{"malformed trailing record", message, record + "invalid", true, false, false},
		{"legacy changed text", message, stamp + stamped, true, false, false},
		{"application", message, record, true, false, true},
		{"JSON overhead", early + strings.Repeat(other, 499), encode(early) + strings.Repeat(encode(other), 499), true, false, true},
		{"split application", first + last, split, true, false, true},
		{"split timestamped application", stamp + first + stamp + last, split, true, true, true},
		{"split legacy application", first + last, stamp + first + stamp + last, true, false, true},
		{"split legacy timestamped application", stamp + first + stamp + last, stamp + first + stamp + last, true, true, true},
		{"split legacy appended failure", first + message, stamp + first + message, true, false, false},
		{"legacy marker split by timestamp", crossing, stamp + crossing[:len(fragment)] + stamp + crossing[len(fragment):], true, false, true},
		{"legacy clipped marker", fragment + marked + strings.Repeat(fragment, 16) + "\r\n" + message, clipped + stamp + message, true, false, true},
		{"legacy clipped timestamped marker", clipped + stamp + message, clipped + stamp + message, true, true, true},
		{"legacy marker displaced by later lines", old + "x" + end, stamp + old + stamp + "x" + endStamped, true, false, true},
		{"legacy marker still retained", message, stamp + old + stamp + endStamped, true, false, false},
		{"oversized legacy line", long + message, longStamped + stamp + message, true, false, true},
		{"oversized legacy timestamped line", longStamped + stamp + message, longStamped + stamp + message, true, true, true},
		{"oversized legacy clipped marker", earlier + stamp + message, earlier + stamp + message, true, true, true},
		{"oversized legacy line then failure", long + message, longStamped + message, true, false, false},
		{"oversized legacy appended failure", strings.TrimSuffix(long, "\r\n") + message, strings.TrimSuffix(longStamped, stamp+"\r\n") + message, true, false, false},
		{"oversized legacy line displaces match", message, stamp + message + longStamped, true, false, false},
		{"oversized malformed JSON", message, "{" + long + record, true, false, false},
		{"split application followed by failure", first + last, split + `{"Error":"private diagnostic"}`, true, false, false},
		{"clipped verification", message, strings.Repeat("x", MaxLogBytes) + "\n" + record, true, false, true},
		{"application with other lines", "first\n" + message + "last\n", record + `{"Source":"stdout","Line":"last\n"}`, true, false, true},
		{"timestamped application", stamp + message, record, true, true, true},
		{"legacy application", message, stamp + message, true, false, true},
		{"legacy literal timestamp", stamped, stamp + stamped, true, false, true},
		{"ordinary TTY", "application message\n", "", true, false, true},
		{"multiplexed application", message, "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s, err := NewServer(f.e, testToken)
			if err != nil {
				t.Fatal(err)
			}
			reads := 0
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[1] == "inspect" {
					if args[3] == "{{.Id}}" {
						_, err := fmt.Fprintln(out, testID)
						return err
					}
					_, err := fmt.Fprintln(out, testID, tc.tty)
					return err
				}
				reads++
				if reads == 1 {
					_, err := io.WriteString(out, tc.output)
					return err
				}
				if reads > 2 || tc.verification == "" || ctx.Value(dockerAcceptKey{}) != "application/jsonl" || strings.Join(args, " ") != "container logs --tail 1000 --timestamps "+testID {
					t.Fatalf("unexpected verification: %v", args)
				}
				// The CLI can split any record across writes.
				mid := len(tc.verification) / 2
				if _, err := io.WriteString(out, tc.verification[:mid]); err != nil {
					return err
				}
				_, err := io.WriteString(out, tc.verification[mid:])
				return err
			}
			path := fmt.Sprintf("/v1/containers/%s/logs?tail=1000&timestamps=%t", testID, tc.timestamps)
			w := agentRequest(s, "GET", path, "", testToken)
			if tc.success {
				want, truncated := tc.output, ""
				if len(want) > MaxLogBytes {
					want, truncated = want[len(want)-MaxLogBytes:], "1"
				}
				if w.Code != 200 || w.Body.String() != want || w.Header().Get(LogTruncatedHeader) != truncated {
					t.Fatalf("application output changed: HTTP %d, %d bytes", w.Code, w.Body.Len())
				}
			} else if w.Code != 502 || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "first") {
				t.Fatalf("driver error or partial output returned: HTTP %d %q", w.Code, w.Body.String())
			}
		})
	}
}

func TestContainerLogsVerifySplitUTF8(t *testing.T) {
	const stamp = "2026-03-01T10:42:11.123456789Z "
	first := fmt.Sprintf("%-16383s", "Error grabbing logs: application")
	// The local driver keeps both bytes of é, but Docker encodes each fragment as JSON separately.
	const record = `{"Source":"stdout","Line":%q,"Timestamp":"2026-03-01T10:42:11.123456789Z"}` + "\n"
	lossy := fmt.Sprintf(record, first+"\ufffd") + fmt.Sprintf(record, "\ufffd\r\n")
	plain := stamp + first + "\xc3" + stamp + "\xa9\r\n"
	for _, tc := range []struct {
		name, structured, fallback string
		timestamps, success        bool
	}{
		{"exact", lossy, plain, false, true},
		{"timestamped", lossy, plain, true, true},
		{"changed", lossy, strings.Replace(plain, "\xa9", "\xa8", 1), false, false},
		{"JSON instead of plaintext", lossy, fmt.Sprintf(record, first+"é\r\n"), false, false},
		{"driver error", lossy, plain + "Error grabbing logs: private\n", false, false},
		{"structured error", lossy + `{"Error":"private"}`, "", false, false},
		{"incomplete JSON", lossy + `{"Line":`, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e Engine
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			reads := 0
			e.Run = func(probe context.Context, _ string, out io.Writer, args ...string) error {
				if args[1] == "inspect" {
					_, err := fmt.Fprintln(out, testID)
					return err
				}
				reads++
				wantDeadline, _ := ctx.Deadline()
				if got, ok := probe.Deadline(); !ok || !got.Equal(wantDeadline) || strings.Join(args, " ") != "container logs --tail 500 --timestamps "+testID {
					t.Fatal("verification changed the deadline, options or target")
				}
				accept, data := "application/jsonl", tc.structured
				if reads == 2 {
					accept, data = "*/*", tc.fallback
				}
				if reads > 2 || data == "" || probe.Value(dockerAcceptKey{}) != accept {
					t.Fatal("unexpected verification read")
				}
				_, err := io.WriteString(out, data)
				return err
			}
			data := first + "é\r\n"
			if tc.timestamps {
				data = plain
			}
			req := LogRequest{ID: testID, Tail: "500", Timestamps: tc.timestamps}
			if e.verifyTTYLogs(ctx, req, []byte(data)) != tc.success || (reads == 2) != (tc.fallback != "") {
				t.Fatalf("incorrect split UTF-8 verification after %d reads", reads)
			}
		})
	}
}

func TestContainerLogsRejectReplacementDuringTTYVerification(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	const message = "Error grabbing logs: application text\n"
	reads := 0
	f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
		if args[1] == "inspect" {
			if reads == 1 {
				_, err := fmt.Fprintln(out, testID, true)
				return err
			}
			_, err := fmt.Fprintln(out, strings.Repeat("b", 64))
			return err
		}
		reads++
		if reads == 2 {
			_, err := io.WriteString(out, "2026-03-01T10:42:11Z "+message)
			return err
		}
		_, err := io.WriteString(out, message)
		return err
	}
	w := agentRequest(s, "GET", "/v1/containers/"+testID+"/logs", "", testToken)
	if reads != 2 || w.Code != 502 || strings.Contains(w.Body.String(), message) {
		t.Fatal("accepted log verification from a container named after the removed ID")
	}
}

func TestContainerLogsRejectNameMatchingAnID(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
		if args[1] == "inspect" {
			_, err := io.WriteString(out, strings.Repeat("b", 64)+" false\n")
			return err
		}
		_, err := io.WriteString(out, "wrong container")
		return err
	}
	w := agentRequest(s, "GET", "/v1/containers/"+testID+"/logs", "", testToken)
	if w.Code == 200 || strings.Contains(w.Body.String(), "wrong container") {
		t.Fatal("returned logs from a container named after the requested ID")
	}
}

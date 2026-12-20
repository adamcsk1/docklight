package management

import (
	"context"
	"errors"
	"io"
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
				_, err := io.WriteString(out, testID+"\n")
				return err
			}
			if dir != "" || strings.Join(args, " ") != "container logs "+options+" "+testID {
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

func TestContainerLogsRetainNewestBytesAndHideDockerErrors(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/containers/" + testID + "/logs"
	f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
		if args[1] == "inspect" {
			_, err := io.WriteString(out, testID+"\n")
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

func TestContainerLogsRejectNameMatchingAnID(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
		if args[1] == "inspect" {
			_, err := io.WriteString(out, strings.Repeat("b", 64)+"\n")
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

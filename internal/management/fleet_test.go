package management

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFleetSnapshotIsAuthenticatedAndMinimal(t *testing.T) {
	f, s := newMaintenanceServer(t)
	s.jobs["op"] = &storedJob{Job: Job{ID: "op", Status: "running", Action: Action{Kind: "container"}, Output: "private"}}
	calls := 0
	f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
		calls++
		var data string
		switch strings.Join(args, " ") {
		case "info --format {{.ID}} {{.Name}}":
			data = "docker-id nas"
		case "container ls -aq --no-trunc":
			data = "app"
		case "container inspect app":
			data = `[{"Id":"app","Name":"/api","RestartCount":2,"Config":{"Labels":{"com.docker.compose.project":"web","io.docklight.monitor":"false","private":"private"},"Env":["private"]},"State":{"Status":"running","Health":{"Status":"unhealthy","Log":[{"Output":"private"}]}}}]`
		default:
			t.Fatalf("unexpected Docker work: %v", args)
		}
		_, err := io.WriteString(out, data)
		return err
	}
	if w := agentRequest(s, "GET", "/v1/fleet", "", "bad"); w.Code != 401 || calls != 0 {
		t.Fatal("unauthorized collection")
	}
	w := agentRequest(s, "GET", "/v1/fleet", "", testToken)
	var snapshot FleetSnapshot
	if w.Code != 200 || calls != 3 || strings.Contains(w.Body.String(), "private") || json.Unmarshal(w.Body.Bytes(), &snapshot) != nil ||
		snapshot.NodeID != s.maintenance.NodeID || snapshot.HostID != "docker-id" || snapshot.LastOperation != "op" || !snapshot.Busy || len(snapshot.Containers) != 1 {
		t.Fatalf("unexpected snapshot: %s", w.Body)
	}
	if c := snapshot.Containers[0]; c.Project != "web" || !c.Excluded || c.Name != "api" || c.Diagnostics.Health != "unhealthy" || c.Diagnostics.RestartCount != 2 {
		t.Fatalf("missing diagnostics: %+v", c)
	}
	f.e.Run = func(context.Context, string, io.Writer, ...string) error { return errors.New("private") }
	if w := agentRequest(s, "GET", "/v1/fleet", "", testToken); w.Code != 502 || strings.Contains(w.Body.String(), "private") {
		t.Fatal("failed snapshot leaked diagnostics")
	}
}

func TestFleetOperationFinishingDuringInspect(t *testing.T) {
	for _, started := range []bool{false, true} {
		f, s := newMaintenanceServer(t)
		job := &storedJob{Job: Job{ID: "stop", Status: "running", Action: Action{Kind: "container", Operation: "stop"}}}
		if started {
			s.jobs[job.ID] = job
		}
		f.e.Run = func(_ context.Context, _ string, out io.Writer, args ...string) error {
			switch strings.Join(args, " ") {
			case "info --format {{.ID}} {{.Name}}":
				_, _ = io.WriteString(out, "docker-id nas")
			case "container ls -aq --no-trunc":
				_, _ = io.WriteString(out, "app")
			case "container inspect app":
				_, _ = io.WriteString(out, `[{"Id":"app","State":{"Status":"running"}}]`)
				s.mu.Lock()
				job.Status = "success"
				s.jobs[job.ID] = job
				s.mu.Unlock()
			default:
				t.Fatalf("unexpected Docker work: %v", args)
			}
			return nil
		}
		for _, wantBusy := range []bool{true, false} {
			w := agentRequest(s, "GET", "/v1/fleet", "", testToken)
			var snapshot FleetSnapshot
			if json.Unmarshal(w.Body.Bytes(), &snapshot) != nil || snapshot.Busy != wantBusy || snapshot.LastOperation != job.ID {
				t.Fatalf("started before inspect=%t, want busy=%t: %s", started, wantBusy, w.Body)
			}
		}
	}
}

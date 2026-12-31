package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "test-token-with-at-least-32-characters"

var testID = strings.Repeat("a", 64)

type fixture struct {
	e          *Engine
	containers []inspectContainer
	mu         sync.Mutex
	calls      [][]string
	failPull   bool
	failBuild  bool
	failConfig bool
	buildable  map[string]bool
	prepared   string
	override   map[string]map[string]map[string]any
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	file := filepath.Join(root, "compose.yml")
	if err := os.WriteFile(file, []byte("services: {}"), 0600); err != nil {
		t.Fatal(err)
	}
	f := &fixture{e: &Engine{Root: root, DataDir: t.TempDir(), Timeout: time.Second}}
	c := inspectContainer{ID: testID, Name: "/web", Image: "sha256:" + strings.Repeat("b", 64)}
	c.Config.Image = "example:latest"
	c.Config.Labels = map[string]string{ProjectLabel: "web", ServiceLabel: "web", WorkingDirLabel: root, FilesLabel: file}
	c.State.Status = "running"
	c.Mounts = append(c.Mounts, struct{ Type, Name string }{"volume", "used-volume"})
	c.NetworkSettings.Networks = map[string]struct{}{"used-network": {}}
	f.containers = []inspectContainer{c}
	f.prepared = c.Image
	f.e.Run = f.run
	return f
}
func (f *fixture) run(ctx context.Context, dir string, out io.Writer, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{}, args...))
	write := func(v any) error { return json.NewEncoder(out).Encode(v) }
	if reflect.DeepEqual(args[:min(2, len(args))], []string{"container", "ls"}) {
		for _, c := range f.containers {
			if _, err := fmt.Fprintln(out, c.ID); err != nil {
				return err
			}
		}
		return nil
	}
	if reflect.DeepEqual(args[:min(2, len(args))], []string{"container", "inspect"}) {
		if len(args) == 5 && args[2] == "--format" {
			for _, c := range f.containers {
				if c.ID == args[4] || c.Name == "/"+args[4] {
					_, err := fmt.Fprintln(out, c.ID, c.Name, c.State.Status)
					return err
				}
			}
			return errors.New("container not found")
		}
		return write(f.containers)
	}
	if len(args) > 1 && args[1] == "ls" {
		if args[0] == "image" && strings.HasPrefix(args[len(args)-1], "docklight-retained:") {
			return nil
		}
		_, err := io.WriteString(out, "unused used")
		return err
	}
	if len(args) > 1 && args[1] == "inspect" {
		switch args[0] {
		case "image":
			if args[2] == "--format" {
				_, err := fmt.Fprintln(out, f.containers[0].Image)
				return err
			}
			return write([]map[string]any{{"ID": f.containers[0].Image, "RepoTags": []string{"example:latest"}}, {"ID": "unused-image", "RepoTags": []string{"unused:latest"}}})
		case "volume":
			return write([]map[string]string{{"Name": "used-volume"}, {"Name": "unused-volume"}})
		case "network":
			return write([]map[string]string{{"ID": "used-network-id", "Name": "used-network"}, {"ID": "unused-network-id", "Name": "unused-network"}, {"ID": "bridge-id", "Name": "bridge"}})
		}
	}
	if args[0] == "image" && args[1] == "pull" {
		if f.failPull {
			return errors.New("registry unavailable")
		}
		_, err := fmt.Fprintln(out, "Digest:", f.prepared)
		return err
	}
	if args[0] == "buildx" && args[1] == "bake" {
		if f.failBuild {
			return errors.New("compilation failed")
		}
		results := map[string]any{}
		for _, c := range f.containers {
			results[c.Config.Labels[ServiceLabel]] = map[string]string{"containerimage.digest": f.prepared}
		}
		data, _ := json.Marshal(results)
		return os.WriteFile(args[slices.Index(args, "--metadata-file")+1], data, 0600)
	}
	if args[0] == "compose" {
		if i := slices.Index(args, "--print"); i >= 0 {
			targets := map[string]any{}
			for _, c := range f.containers {
				service := c.Config.Labels[ServiceLabel]
				if slices.Contains(args[i+1:], service) {
					targets[service] = map[string]any{"labels": map[string]string{ServiceLabel: service}, "tags": []string{c.Config.Image}}
				}
			}
			return write(map[string]any{"target": targets})
		}
		if slices.Contains(args, "--force-recreate") {
			for i := range f.containers {
				f.containers[i].ID = fmt.Sprintf("%064x", i+1)
			}
		}
		for i, arg := range args {
			if arg == "--output" {
				if f.failConfig {
					return errors.New("secret config diagnostic")
				}
				services := map[string]any{}
				for _, c := range f.containers {
					service := map[string]any{"image": c.Config.Image}
					if f.buildable[c.Config.Labels[ServiceLabel]] {
						service["build"] = map[string]string{"context": f.e.Root}
					}
					services[c.Config.Labels[ServiceLabel]] = service
				}
				b, _ := json.Marshal(map[string]any{"services": services})
				_, _ = io.WriteString(out, "warning: not JSON\n")
				return os.WriteFile(args[i+1], b, 0600)
			}
			if arg == "-f" && strings.Contains(args[i+1], "recreate-") {
				b, err := os.ReadFile(args[i+1])
				if err != nil {
					return err
				}
				if err = json.Unmarshal(b, &f.override); err != nil {
					return err
				}
			}
		}
	}
	_, err := io.WriteString(out, "completed\n")
	return err
}

func TestBuildAndMixedUpgrade(t *testing.T) {
	for _, operation := range []string{"build", "upgrade"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%v", operation, fail), func(t *testing.T) {
				f := newFixture(t)
				worker := f.containers[0]
				worker.Config.Labels = map[string]string{}
				for k, v := range f.containers[0].Config.Labels {
					worker.Config.Labels[k] = v
				}
				worker.ID = strings.Repeat("c", 64)
				worker.Config.Labels[ServiceLabel] = "worker"
				worker.Config.Image = "worker:dev"
				f.containers = append(f.containers, worker)
				f.buildable = map[string]bool{"worker": true}
				f.failBuild, f.failPull = fail, fail
				err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: operation, Scope: "stack"}, io.Discard)
				if (err != nil) != fail {
					t.Fatalf("error: %v", err)
				}
				var steps []string
				for _, call := range f.calls {
					for _, arg := range call {
						if arg == "build" || arg == "bake" || arg == "pull" || arg == "up" {
							steps = append(steps, arg)
							want := "web"
							if operation == "build" {
								want = "worker"
							}
							if arg == "pull" {
								want = "example:latest"
							}
							if arg != "bake" && call[len(call)-1] != want {
								t.Fatalf("wrong service: %v", call)
							}
							if arg == "up" && (!slices.Contains(call, "--no-build") || !slices.Contains(call, "--no-deps")) {
								t.Fatalf("unsafe up: %v", call)
							}
						}
						if arg == "down" || arg == "--force-recreate" || arg == "--with-dependencies" {
							t.Fatalf("unsafe step %v", call)
						}
					}
				}
				want := []string{"pull"}
				if operation == "build" {
					want = []string{"build", "bake"}
				}
				if !fail {
					want = append(want, "up")
				}
				if !reflect.DeepEqual(steps, want) {
					t.Fatalf("steps %v, want %v", steps, want)
				}
			})
		}
	}
}

func TestBuildDiscoveryAndFailure(t *testing.T) {
	f := newFixture(t)
	f.buildable = map[string]bool{"web": true}
	f.containers = append(f.containers, f.containers[0])
	inv, err := f.e.Inventory(context.Background())
	if err != nil || !inv.Containers[0].Buildable {
		t.Fatalf("inventory: %+v %v", inv, err)
	}
	count := 0
	for _, call := range f.calls {
		if slices.Contains(call, "config") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("discovered project %d times", count)
	}
	f.failConfig = true
	inv, err = f.e.Inventory(context.Background())
	if err != nil || inv.Containers[0].BuildError == "" || inv.Containers[0].Buildable {
		t.Fatalf("failed discovery: %+v %v", inv, err)
	}
	if strings.Contains(inv.Containers[0].BuildError, "secret") {
		t.Fatal("leaked resolved config diagnostic")
	}
	f.calls = nil
	if err = f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: "build", Scope: "service"}, io.Discard); err == nil {
		t.Fatal("built without valid config")
	}
	for _, call := range f.calls {
		if slices.Contains(call, "build") || slices.Contains(call, "up") {
			t.Fatalf("mutated: %v", call)
		}
	}
	files, _ := filepath.Glob(filepath.Join(f.e.DataDir, ".compose-*"))
	if len(files) != 0 {
		t.Fatalf("resolved secrets left behind: %v", files)
	}
}

func TestNoMatchingComposeServicesNeverDeploys(t *testing.T) {
	for _, operation := range []string{"build", "upgrade"} {
		f := newFixture(t)
		f.buildable = map[string]bool{"web": operation == "upgrade"}
		err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: operation, Scope: "service"}, io.Discard)
		if err == nil {
			t.Fatalf("%s accepted empty selection", operation)
		}
		for _, call := range f.calls {
			if call[0] == "compose" && !slices.Contains(call, "config") {
				t.Fatalf("empty selection mutated: %v", call)
			}
		}
	}
}

func TestBuildJobUsesSeparateTimeout(t *testing.T) {
	f := newFixture(t)
	f.buildable = map[string]bool{"web": true}
	f.e.Timeout = time.Nanosecond
	f.e.BuildTimeout = time.Minute
	run := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < 30*time.Second {
			return errors.New("build used ordinary timeout")
		}
		return run(ctx, dir, out, args...)
	}
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	w := agentRequest(s, "POST", "/v1/jobs", `{"kind":"container","id":"`+testID+`","operation":"build","scope":"service"}`, testToken)
	if w.Code != 202 {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	var job Job
	if err = json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		s.mu.Lock()
		status := s.jobs[job.ID].Status
		output := s.jobs[job.ID].Output
		s.mu.Unlock()
		if status == "success" {
			return
		}
		if status == "failed" {
			t.Fatal(output)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("build job did not finish")
}

func TestOperationHistoryEndpointRemoved(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	w := agentRequest(s, "GET", "/v1/jobs", "", testToken)
	if w.Code != 405 {
		t.Fatalf("history endpoint remains: HTTP %d %s", w.Code, w.Body.String())
	}
	if len(f.calls) != 0 {
		t.Fatalf("history request touched Docker: %v", f.calls)
	}
}

func TestRecreatePinsExactImageAndNeverPullsBuildsOrDowns(t *testing.T) {
	f := newFixture(t)
	if err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: "recreate", Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := f.override["services"]["web"]; got["image"] != f.containers[0].Image || got["pull_policy"] != "never" {
		t.Fatalf("wrong override: %#v", got)
	}
	for _, call := range f.calls {
		for _, arg := range call {
			if arg == "pull" || arg == "down" || arg == "--build" {
				t.Fatalf("unsafe recreate: %v", call)
			}
		}
	}
	last := ""
	for _, call := range f.calls {
		if slices.Contains(call, "up") {
			last = strings.Join(call, " ")
		}
	}
	for _, flag := range []string{"--force-recreate", "--no-build", "--pull never", "--no-deps"} {
		if !strings.Contains(last, flag) {
			t.Fatalf("missing %s: %s", flag, last)
		}
	}
	// Compose records the now-removed override; subsequent actions must still work.
	f.containers[0].Config.Labels[FilesLabel] += "," + filepath.Join(f.e.DataDir, "recreate-old.json")
	if err := f.e.Execute(context.Background(), Action{Kind: "container", ID: f.containers[0].ID, Operation: "upgrade", Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradePullFailureNeverRunsUp(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "pull-fails"}[fail], func(t *testing.T) {
			f := newFixture(t)
			f.failPull = fail
			err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: "upgrade", Scope: "service"}, io.Discard)
			if (err != nil) != fail {
				t.Fatalf("unexpected error: %v", err)
			}
			var steps []string
			for _, call := range f.calls {
				if call[0] == "compose" || call[0] == "image" {
					for _, arg := range call {
						if arg == "pull" || arg == "up" {
							steps = append(steps, arg)
						}
					}
				}
			}
			want := []string{"pull", "up"}
			if fail {
				want = []string{"pull"}
			}
			if !reflect.DeepEqual(steps, want) {
				t.Fatalf("steps %v", steps)
			}
		})
	}
}

func TestProtectedAndUnsafeActionsNeverMutate(t *testing.T) {
	cases := []struct {
		name   string
		action Action
		modify func(*fixture)
	}{
		{"unknown action", Action{Kind: "container", ID: testID, Operation: "exec"}, nil},
		{"delete without confirmation", Action{Kind: "container", ID: testID, Operation: "delete"}, nil},
		{"running deletion", Action{Kind: "container", ID: testID, Operation: "delete", Confirmed: true}, nil},
		{"restart stopped", Action{Kind: "container", ID: testID, Operation: "restart"}, func(f *fixture) { f.containers[0].State.Status = "exited" }},
		{"restart auto-remove", Action{Kind: "container", ID: testID, Operation: "restart"}, func(f *fixture) { f.containers[0].HostConfig.AutoRemove = true }},
		{"restart auto-remove replica last", Action{Kind: "container", ID: testID, Operation: "restart", Scope: "service"}, func(f *fixture) {
			second := f.containers[0]
			second.ID, second.Name, second.HostConfig.AutoRemove = "second", "/web-2", true
			f.containers = append(f.containers, second)
		}},
		{"restart infinite stop timeout", Action{Kind: "container", ID: testID, Operation: "restart"}, func(f *fixture) { f.containers[0].Config.StopTimeout = -1 }},
		{"restart infinite stop timeout last", Action{Kind: "container", ID: testID, Operation: "restart", Scope: "stack"}, func(f *fixture) {
			second := f.containers[0]
			second.ID, second.Name, second.Config.StopTimeout = "second", "/web-2", -1
			f.containers = append(f.containers, second)
		}},
		{"restart without service label", Action{Kind: "container", ID: testID, Operation: "restart", Scope: "service"}, func(f *fixture) { delete(f.containers[0].Config.Labels, ServiceLabel) }},
		{"restart stack via one-off task", Action{Kind: "container", ID: testID, Operation: "restart", Scope: "stack"}, func(f *fixture) { f.containers[0].Config.Labels[OneOffLabel] = "true" }},
		{"partial ID", Action{Kind: "container", ID: testID[:12], Operation: "stop"}, nil},
		{"protected UI", Action{Kind: "container", ID: testID, Operation: "stop"}, func(f *fixture) { f.containers[0].Config.Labels[RoleLabel] = "ui" }},
		{"protected agent", Action{Kind: "container", ID: testID, Operation: "recreate", Scope: "stack"}, func(f *fixture) { f.containers[0].Config.Labels[RoleLabel] = "agent" }},
		{"standalone recreate", Action{Kind: "container", ID: testID, Operation: "recreate", Scope: "service"}, func(f *fixture) { delete(f.containers[0].Config.Labels, ProjectLabel) }},
		{"out of root", Action{Kind: "container", ID: testID, Operation: "upgrade", Scope: "service"}, func(f *fixture) { f.containers[0].Config.Labels[WorkingDirLabel] = t.TempDir() }},
		{"no scope recreate", Action{Kind: "container", ID: testID, Operation: "recreate"}, nil},
		{"no scope build", Action{Kind: "container", ID: testID, Operation: "build"}, nil},
		{"protected build", Action{Kind: "container", ID: testID, Operation: "build", Scope: "service"}, func(f *fixture) { f.containers[0].Config.Labels[RoleLabel] = "agent" }},
		{"used image", Action{Kind: "image", ID: "sha256:" + strings.Repeat("b", 64), Operation: "delete", Confirmed: true}, nil},
		{"stopped volume reference", Action{Kind: "volume", ID: "used-volume", Operation: "delete", Confirmed: true}, func(f *fixture) { f.containers[0].State.Status = "exited" }},
		{"used network", Action{Kind: "network", ID: "used-network-id", Operation: "delete", Confirmed: true}, nil},
		{"built-in network", Action{Kind: "network", ID: "bridge-id", Operation: "delete", Confirmed: true}, nil},
		{"resource injection", Action{Kind: "volume", ID: "--force", Operation: "delete", Confirmed: true}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.modify != nil {
				tc.modify(f)
			}
			if err := f.e.Execute(context.Background(), tc.action, io.Discard); err == nil {
				t.Fatal("unsafe action accepted")
			}
			for _, call := range f.calls {
				if call[0] == "compose" && !slices.Contains(call, "config") || len(call) > 1 && (call[1] == "rm" || call[1] == "stop" || call[1] == "restart") {
					t.Fatalf("mutation before validation: %v", call)
				}
			}
		})
	}
}

func TestUnusedDeletionAndStoppedContainerPreserveVolumes(t *testing.T) {
	for kind, id := range map[string]string{"image": "unused-image", "volume": "unused-volume", "network": "unused-network-id", "container": testID} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.containers[0].State.Status = "exited"
			if err := f.e.Execute(context.Background(), Action{Kind: kind, ID: id, Operation: "delete", Confirmed: true}, io.Discard); err != nil {
				t.Fatal(err)
			}
			want := []string{kind, "rm", id}
			if kind == "image" {
				want = []string{kind, "rm", "--no-prune", id}
			}
			got := f.calls[len(f.calls)-1]
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v want %v", got, want)
			}
		})
	}
}

func TestRestartTargetsRunningContainersOnly(t *testing.T) {
	f := newFixture(t)
	add := func(id, project, service, state string) {
		c := inspectContainer{ID: id, Name: "/" + id}
		c.Config.Labels = map[string]string{ProjectLabel: project, ServiceLabel: service}
		c.State.Status = state
		f.containers = append(f.containers, c)
	}
	add("replica", "web", "web", "running")
	f.containers[len(f.containers)-1].Config.StopTimeout = 30
	add("stopped", "web", "web", "exited")
	f.containers[len(f.containers)-1].Config.StopTimeout = -1
	add("paused", "web", "worker", "paused")
	add("worker", "web", "worker", "running")
	add("other", "other", "web", "running")
	add("solo", "", "", "running")
	add("task", "web", "web", "running")
	f.containers[len(f.containers)-1].Config.Labels["com.docker.compose.oneoff"] = "True"
	add("temporary-task", "web", "web", "running")
	f.containers[len(f.containers)-1].Config.Labels[OneOffLabel] = "True"
	f.containers[len(f.containers)-1].HostConfig.AutoRemove = true
	add("infinite-task", "web", "web", "running")
	f.containers[len(f.containers)-1].Config.Labels[OneOffLabel] = "True"
	f.containers[len(f.containers)-1].Config.StopTimeout = -1
	add("no-service", "web", "", "running")
	inv, err := f.e.Inventory(t.Context())
	if err != nil || !inv.Capabilities.Restart {
		t.Fatalf("restart capability missing: %v", err)
	}
	for _, c := range inv.Containers {
		if c.OneOff != (c.ID == "task" || c.ID == "temporary-task" || c.ID == "infinite-task") || c.AutoRemove != (c.ID == "temporary-task") {
			t.Fatalf("wrong task or auto-remove status for %s", c.ID)
		}
		if c.InfiniteStopTimeout != (c.ID == "infinite-task" || c.ID == "stopped") {
			t.Fatalf("wrong stop timeout status for %s", c.ID)
		}
	}
	for _, tc := range []struct {
		id, scope string
		want      []string
	}{
		{"solo", "", []string{"solo"}},
		{"task", "", []string{"task"}},
		{testID, "", []string{testID}},
		{testID, "service", []string{testID, "replica"}},
		{testID, "stack", []string{testID, "replica", "worker"}},
	} {
		f.calls = nil
		if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "restart", ID: tc.id, Scope: tc.scope}, io.Discard); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, call := range f.calls {
			if call[0] == "container" && call[1] == "restart" {
				got = append(got, call[2:]...)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("restart %s %s: %v", tc.id, tc.scope, got)
		}
	}
}

func TestRestartRejectsStaleInventoryBeforeMutation(t *testing.T) {
	for _, change := range []string{"missing", "id-as-name"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			removed := strings.Repeat("c", 64)
			f.containers[0].Name = "/" + removed
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[1] == "ls" {
					_, err := fmt.Fprintln(out, testID, removed)
					return err
				}
				if args[1] == "inspect" && args[2] != "--format" && change == "id-as-name" {
					return json.NewEncoder(out).Encode([]inspectContainer{f.containers[0], f.containers[0]})
				}
				if args[1] == "restart" {
					t.Fatal("restart dispatched from a stale inventory")
				}
				return f.run(ctx, dir, out, args...)
			}
			if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "restart", ID: testID, Scope: "service"}, io.Discard); err == nil {
				t.Fatal("accepted inconsistent container IDs")
			}
		})
	}
}

func TestRestartRechecksLaterReplica(t *testing.T) {
	for _, change := range []string{"exited", "paused", "removed", "id-as-name", "renamed"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			second := f.containers[0]
			second.ID, second.Name = strings.Repeat("c", 64), "/web-2"
			f.containers = append(f.containers, second)
			var restarted []string
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[1] == "restart" {
					restarted = append(restarted, args[2:]...)
					switch change {
					case "removed":
						f.containers = f.containers[:1]
					case "id-as-name":
						f.containers[1].ID, f.containers[1].Name = strings.Repeat("d", 64), "/"+second.ID
					case "renamed":
						f.containers[1].Name = "/docklight"
					default:
						f.containers[1].State.Status = change
					}
				}
				return f.run(ctx, dir, out, args...)
			}
			var out bytes.Buffer
			err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "restart", ID: testID, Scope: "service"}, &out)
			skip := change == "exited" || change == "paused"
			if !slices.Equal(restarted, []string{testID}) || (err == nil) != skip {
				t.Fatalf("restarted %v, error %v, output %q", restarted, err, out.String())
			}
			if skip && !strings.Contains(out.String(), "Skipped "+second.ID+": "+change) {
				t.Fatalf("missing skip reason: %q", out.String())
			}
		})
	}
}

func TestRestartKeepsEarlierFailureOnVerificationError(t *testing.T) {
	f := newFixture(t)
	second := f.containers[0]
	second.ID, second.Name = strings.Repeat("c", 64), "/web-2"
	f.containers = append(f.containers, second)
	refused := errors.New("restart refused")
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[1] == "restart" {
			f.containers = f.containers[:1]
			return refused
		}
		return f.run(ctx, dir, out, args...)
	}
	err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "restart", ID: testID, Scope: "stack"}, io.Discard)
	if !errors.Is(err, refused) || !strings.Contains(err.Error(), second.ID) {
		t.Fatalf("lost a restart or verification failure: %v", err)
	}
}

func TestServiceAndStackScopeProtectionAndReplicaImages(t *testing.T) {
	f := newFixture(t)
	other := f.containers[0]
	other.ID = strings.Repeat("c", 64)
	other.Config.Labels = map[string]string{}
	for k, v := range f.containers[0].Config.Labels {
		other.Config.Labels[k] = v
	}
	other.Config.Labels[ServiceLabel] = "other"
	other.Config.Labels[RoleLabel] = "ui"
	f.containers = append(f.containers, other)
	if err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: "stop", Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := f.calls[len(f.calls)-1]; !reflect.DeepEqual(got, []string{"container", "stop", testID}) {
		t.Fatalf("wrong service target: %v", got)
	}
	if err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: "stop", Scope: "stack"}, io.Discard); err == nil {
		t.Fatal("stack protection bypassed")
	}
	f.containers[1].State.Status = "exited"
	if err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Operation: "restart", Scope: "stack"}, io.Discard); err == nil || slices.Contains(f.calls[len(f.calls)-1], "restart") {
		t.Fatal("restart skipped a protected target instead of rejecting the whole scope")
	}
	f.containers[1].State.Status = "running"
	delete(f.containers[1].Config.Labels, RoleLabel)
	f.containers[1].Config.Labels[ServiceLabel] = "web"
	f.containers[1].Image = "different-image"
	if err := f.e.Execute(context.Background(), Action{Kind: "container", ID: testID, Operation: "recreate", Scope: "service"}, io.Discard); err == nil {
		t.Fatal("mixed replica images accepted")
	}
}

func agentRequest(s *Server, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
func TestAgentAuthAndStrictRequests(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "wrong", testToken + "x"} {
		w := agentRequest(s, "GET", "/v1/inventory", "", token)
		if w.Code != 401 {
			t.Fatalf("unauthenticated: %d", w.Code)
		}
	}
	if len(f.calls) > 0 {
		t.Fatal("Docker called before auth")
	}
	for _, body := range []string{`{"kind":"container","id":"x","operation":"exec"}`, `{"kind":"volume","id":"x","operation":"delete","confirmed":true,"shell":"id"}`, `{} {}`, strings.Repeat("x", 5000)} {
		w := agentRequest(s, "POST", "/v1/jobs", body, testToken)
		if w.Code != 400 {
			t.Fatalf("bad payload accepted: %d", w.Code)
		}
	}
	if w := agentRequest(s, "GET", "/v1/inventory", "", testToken); w.Code != 200 {
		t.Fatalf("inventory: %d %s", w.Code, w.Body.String())
	}
}

func waitJob(t *testing.T, s *Server, id string) Job {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w := agentRequest(s, "GET", "/v1/jobs/"+id, "", testToken)
		var j Job
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
			t.Fatal(err)
		}
		if j.Status != "running" {
			return j
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("job never completed")
	return Job{}
}
func TestJobsSerializePersistAndResumeAfterRestart(t *testing.T) {
	f := newFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	run := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if len(args) > 1 && args[1] == "stop" {
			close(started)
			<-release
		}
		return run(ctx, dir, out, args...)
	}
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"kind":"container","id":"` + testID + `","operation":"stop"}`
	w := agentRequest(s, "POST", "/v1/jobs", body, testToken)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	var j Job
	_ = json.Unmarshal(w.Body.Bytes(), &j)
	<-started
	if w = agentRequest(s, "POST", "/v1/jobs", body, testToken); w.Code != 409 {
		t.Fatalf("concurrent mutation accepted: %d", w.Code)
	}
	close(release)
	j = waitJob(t, s, j.ID)
	if j.Status != "success" || !strings.Contains(j.Output, "completed") {
		t.Fatalf("job: %#v", j)
	}
	restarted, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, restarted, j.ID); got.Status != "success" {
		t.Fatalf("lost result: %#v", got)
	}
	s.mu.Lock()
	s.jobs[j.ID].Status = "running"
	if err = s.save(s.jobs[j.ID]); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	restarted, err = NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, restarted, j.ID); got.Status != "failed" || !strings.Contains(got.Output, "outcome unknown") {
		t.Fatalf("stale job: %#v", got)
	}
}

func TestJobOutputBoundedAndShellQuoting(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	s.jobs["id"] = &storedJob{}
	b := bytes.Repeat([]byte("x"), maxOutput*2)
	if _, err = (jobWriter{s, "id"}).Write(b); err != nil {
		t.Fatal(err)
	}
	if len(s.jobs["id"].Output) > maxOutput+100 {
		t.Fatal("unbounded output")
	}
	if shellQuote("a'b") != "'a'\"'\"'b'" {
		t.Fatal("unsafe shell quoting")
	}
}

func TestManagementUpdateUsesDetachedCurrentAgentImageAndTargetOnly(t *testing.T) {
	f := newFixture(t)
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if len(hostname) < 12 {
		t.Skip("hostname too short for container identification fixture")
	}
	agent := f.containers[0]
	agent.ID = hostname + strings.Repeat("d", 64)
	agent.Image = "sha256:current-agent-image"
	agent.Config.Labels = map[string]string{RoleLabel: "agent"}
	f.containers[0].Config.Labels[RoleLabel] = "ui"
	f.containers = append(f.containers, agent)
	base := f.e.Run
	var launch []string
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if len(args) > 4 && args[0] == "container" && args[1] == "ls" {
			return nil
		}
		if args[0] == "run" {
			launch = append([]string{}, args...)
			return nil
		}
		return base(ctx, dir, out, args...)
	}
	a := Action{Kind: "container", ID: testID, Operation: "update", Confirmed: true}
	if err = f.e.Update(context.Background(), a, io.Discard); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(launch, " ")
	for _, required := range []string{"run -d", "--volumes-from " + agent.ID + ":ro", "--entrypoint /bin/sh " + agent.Image, "io.docklight.role=updater", "'pull' '--policy' 'always' 'web'", "'--no-deps'", "'--pull' 'never'"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("missing %q: %s", required, joined)
		}
	}
	if strings.Contains(joined, "--rm") || strings.Contains(joined, " down ") {
		t.Fatal("helper must survive for result inspection and never down stack")
	}
	f.containers[0].Config.Labels[RoleLabel] = "unrelated"
	if err = f.e.Update(context.Background(), a, io.Discard); err == nil {
		t.Fatal("ordinary container accepted for management update")
	}
}

func TestUpdateRecoveryBlocksMutationsUntilHelperCompletes(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	j := &storedJob{Job: Job{ID: "eab47565-129a-432d-a773-65a400ebc0f1", Status: "running"}, Helper: "docklight-update-test"}
	if err = s.save(j); err != nil {
		t.Fatal(err)
	}
	status := "running"
	fail := false
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if fail {
			return errors.New("Docker unavailable")
		}
		if args[0] == "inspect" {
			return json.NewEncoder(out).Encode(map[string]any{"Status": status, "ExitCode": 0})
		}
		if args[0] == "logs" {
			_, err := io.WriteString(out, "updated successfully")
			return err
		}
		return f.run(ctx, dir, out, args...)
	}
	s, err = NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"kind":"container","id":"` + testID + `","operation":"stop"}`
	for _, unavailable := range []bool{false, true} {
		fail = unavailable
		if w := agentRequest(s, "POST", "/v1/jobs", body, testToken); w.Code != 409 {
			t.Fatalf("unresolved update allowed mutation: %d", w.Code)
		}
	}
	fail = false
	status = "exited"
	w := agentRequest(s, "GET", "/v1/jobs/"+j.ID, "", testToken)
	var result Job
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "success" || !strings.Contains(result.Output, "updated successfully") {
		t.Fatalf("lost helper result: %#v", result)
	}
}

func TestFailedOperationAndMissingJob(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	w := agentRequest(s, "POST", "/v1/jobs", `{"kind":"container","id":"missing","operation":"stop"}`, testToken)
	var j Job
	if err = json.Unmarshal(w.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, s, j.ID); got.Status != "failed" || !strings.Contains(got.Output, "no longer exists") {
		t.Fatalf("failed operation: %#v", got)
	}
	if w = agentRequest(s, "GET", "/v1/jobs/not-a-job", "", testToken); w.Code != 404 {
		t.Fatal("missing job returned success")
	}
}

func TestUncertainHelperLaunchKeepsHostLocked(t *testing.T) {
	f := newFixture(t)
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if len(hostname) < 12 {
		t.Skip("short hostname")
	}
	agent := f.containers[0]
	agent.ID = hostname + strings.Repeat("c", 64)
	agent.Config.Labels = map[string]string{RoleLabel: "agent"}
	f.containers[0].Config.Labels[RoleLabel] = "ui"
	f.containers = append(f.containers, agent)
	base := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "run" {
			return context.DeadlineExceeded
		}
		if len(args) > 4 && args[0] == "container" && args[1] == "ls" {
			return nil
		}
		return base(ctx, dir, out, args...)
	}
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	w := agentRequest(s, "POST", "/v1/jobs", `{"kind":"container","id":"`+testID+`","operation":"update","confirmed":true}`, testToken)
	var j Job
	if err = json.Unmarshal(w.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, s, j.ID)
	if j.Status != "updating" || !strings.Contains(j.Output, "uncertain") {
		t.Fatalf("unsafe failed launch: %#v", j)
	}
	w = agentRequest(s, "POST", "/v1/jobs", `{"kind":"container","id":"`+testID+`","operation":"stop"}`, testToken)
	if w.Code != 409 {
		t.Fatal("uncertain helper allowed another mutation")
	}
}

func TestHelperCleanupRequiresOwnershipAndTerminalState(t *testing.T) {
	for _, tc := range []struct {
		role, target, state string
		ok                  bool
	}{{"updater", testID, "exited", true}, {"updater", testID, "dead", true}, {"updater", testID, "running", false}, {"ui", testID, "exited", false}, {"updater", "other", "exited", false}} {
		t.Run(tc.role+tc.target[:3]+tc.state, func(t *testing.T) {
			f := newFixture(t)
			c := f.containers[0]
			c.Config.Labels[RoleLabel] = tc.role
			c.Config.Labels["io.docklight.update.target"] = tc.target
			c.State.Status = tc.state
			removed := false
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "inspect" {
					return json.NewEncoder(out).Encode(c)
				}
				if !reflect.DeepEqual(args, []string{"container", "rm", "helper"}) {
					t.Fatalf("unsafe helper cleanup %v", args)
				}
				removed = true
				return nil
			}
			err := f.e.removeFinishedHelper(context.Background(), "helper", testID)
			if (err == nil) != tc.ok || removed != tc.ok {
				t.Fatalf("cleanup err=%v removed=%v", err, removed)
			}
		})
	}
}

func TestJobPersistenceFailureNeverRunsDocker(t *testing.T) {
	f := newFixture(t)
	s, err := NewServer(f.e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(f.e.DataDir, "maintenance.json")); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(f.e.DataDir); err != nil {
		t.Fatal(err)
	}
	w := agentRequest(s, "POST", "/v1/jobs", `{"kind":"container","id":"`+testID+`","operation":"stop"}`, testToken)
	if w.Code != 500 || len(f.calls) != 0 {
		t.Fatalf("operation ran without durable job: HTTP %d, calls %v", w.Code, f.calls)
	}
}

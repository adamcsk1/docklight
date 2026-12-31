package management

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Explicit opt-in must point at a disposable Docker-in-Docker daemon, never a real host.
func TestDockerIntegration(t *testing.T) {
	host := os.Getenv("DOCKLIGHT_TEST_DOCKER_HOST")
	if host == "" {
		t.Skip("set DOCKLIGHT_TEST_DOCKER_HOST to disposable DinD daemon")
	}
	ctx := context.Background()
	// Compose's Buildx subprocess must use the same isolated daemon as the CLI.
	t.Setenv("DOCKER_HOST", host)
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("BUILDX_BUILDER", "default")
	run := func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		return Command(ctx, dir, out, append([]string{"--host", host}, args...)...)
	}
	docker := func(args ...string) string {
		t.Helper()
		var b bytes.Buffer
		if err := run(ctx, "", &b, args...); err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, b.String())
		}
		return strings.TrimSpace(b.String())
	}
	// Verify this endpoint was deliberately created for these tests.
	if got := docker("info", "--format", "{{.Name}}"); got != "docklight-isolated-test" {
		t.Fatalf("refusing destructive tests against non-test daemon %q; start DinD with --hostname docklight-isolated-test", got)
	}
	root := t.TempDir()
	file := filepath.Join(root, "compose.yml")
	content := "services:\n  web:\n    image: docklight-test-image:mutable\n    command: [sh, -c, 'echo log-stdout; echo log-stderr >&2; exec sleep 3600']\n    environment:\n      DEPLOYMENT: ${DEPLOYMENT:-wrong}\n    volumes: [data:/data]\nvolumes:\n  data: {}\n"
	envFile := filepath.Join(root, "production.env")
	if err := os.WriteFile(envFile, []byte("DEPLOYMENT=production\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	docker("pull", "alpine:3.23")
	docker("tag", "alpine:3.23", "docklight-test-image:mutable")
	project := "docklight-integration"
	docker("compose", "-p", project, "-f", file, "--env-file", envFile, "up", "-d")
	t.Cleanup(func() {
		var out bytes.Buffer
		_ = run(ctx, root, &out, "compose", "-p", project, "-f", file, "--profile", "*", "down", "-v")
	})
	id := docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	e := &Engine{Root: root, DataDir: t.TempDir(), Run: run}
	original := docker("inspect", "--format", "{{.Image}}", id)
	fleet, err := e.fleetSnapshot(ctx)
	if err != nil || fleet.Hostname != "docklight-isolated-test" || fleet.HostID == "" || len(fleet.Containers) != 1 || fleet.Containers[0].ID != id || fleet.Containers[0].Project != project || fleet.Containers[0].Diagnostics.StartedAt.IsZero() {
		t.Fatalf("unexpected fleet snapshot: %+v, %v", fleet, err)
	}
	// Move the mutable tag to a genuinely different image without changing the container.
	docker("pull", "busybox:1.37")
	docker("tag", "busybox:1.37", "docklight-test-image:mutable")
	snapshot, err := e.ImageSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundDeployed := false
	for _, c := range snapshot.Containers {
		if c.ID == id {
			foundDeployed = true
			if c.ImageID != original || c.OS != "linux" || c.Architecture == "" || c.Error != "" {
				t.Fatalf("deployed image snapshot followed mutable local tag: %+v", c)
			}
		}
	}
	if !foundDeployed {
		t.Fatal("deployed container missing from image update snapshot")
	}
	var output bytes.Buffer
	started := docker("inspect", "--format", "{{.State.StartedAt}}", id)
	if err := e.Execute(ctx, Action{Kind: "container", ID: id, Operation: "restart", Scope: "service"}, &output); err != nil {
		t.Fatalf("restart: %v\n%s", err, output.String())
	}
	if docker("inspect", "--format", "{{.State.StartedAt}}", id) == started || docker("inspect", "--format", "{{.Image}}", id) != original {
		t.Fatal("restart did not restart the same container with its original image")
	}
	for _, flag := range []string{"--rm", "--stop-timeout=-1"} {
		t.Run(flag, func(t *testing.T) {
			task := docker("run", "-d", flag, "--init", "-v", "/scratch", "alpine:3.23", "sleep", "3600")
			t.Cleanup(func() { _ = run(ctx, "", io.Discard, "container", "rm", "-fv", task) })
			started := docker("inspect", "--format", "{{.State.StartedAt}}", task)
			err := e.Execute(ctx, Action{Kind: "container", ID: task, Operation: "restart"}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), flag) || docker("inspect", "--format", "{{.State.StartedAt}}", task) != started {
				t.Fatalf("container with %s was not protected: %v", flag, err)
			}
		})
	}
	if err := e.Execute(ctx, Action{Kind: "container", ID: id, Operation: "recreate", Scope: "service"}, &output); err != nil {
		t.Fatalf("recreate: %v\n%s", err, output.String())
	}
	newID := docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	if newID == id {
		t.Fatal("container not recreated")
	}
	if got := docker("inspect", "--format", "{{.Image}}", newID); got != original {
		t.Fatalf("image changed: %s -> %s", original, got)
	}
	if got := docker("inspect", "--format", "{{json .Config.Env}}", newID); !strings.Contains(got, "DEPLOYMENT=production") {
		t.Fatalf("custom environment lost after recreate: %s", got)
	}
	// The transient override must not break the next management operation.
	inv, err := e.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range inv.Containers {
		if c.ID == newID && !c.ComposeAvailable {
			t.Fatal("recreated Compose target unavailable")
		}
	}
	if err = e.Execute(ctx, Action{Kind: "container", ID: newID, Operation: "upgrade", Scope: "service"}, &output); err == nil {
		t.Fatal("nonexistent registry image unexpectedly pulled")
	}
	if current := docker("compose", "-p", project, "-f", file, "ps", "-q", "web"); current != newID {
		t.Fatal("failed pull replaced container")
	}
	// A successful upgrade uses the original Compose file, not the recreate override.
	if err = os.WriteFile(file, []byte(strings.ReplaceAll(content, "docklight-test-image:mutable", "busybox:1.37")), 0600); err != nil {
		t.Fatal(err)
	}
	// Move the tag before the agent can inspect it, keeping the pulled digest local.
	docker("tag", "busybox:1.37", "busybox:hold")
	e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		err := run(ctx, dir, out, args...)
		if err == nil && args[0] == "image" && args[1] == "pull" {
			docker("tag", "alpine:3.23", "busybox:1.37")
		}
		return err
	}
	if err = e.Execute(ctx, Action{Kind: "container", ID: newID, Operation: "upgrade", Scope: "service"}, &output); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, output.String())
	}
	e.Run = run
	if docker("image", "inspect", "--format", "{{.Id}}", "busybox:1.37") != original {
		t.Fatal("configured tag did not move during deployment")
	}
	docker("tag", "busybox:hold", "busybox:1.37")
	docker("image", "rm", "busybox:hold")
	newID = docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	if got := docker("inspect", "--format", "{{.Image}}", newID); got == original {
		t.Fatal("upgrade kept old image")
	}
	snapshot, err = e.ImageSnapshot(ctx)
	if err != nil || len(snapshot.Containers) != 1 || snapshot.Containers[0].Image != "busybox:1.37" || snapshot.Containers[0].Skip != "" || snapshot.Containers[0].Error != "" {
		t.Fatalf("lost configured tag after upgrade: %+v, %v", snapshot.Containers, err)
	}
	if err = e.Execute(ctx, Action{Kind: "image", ID: original, Operation: "delete", Confirmed: true}, &output); err == nil {
		t.Fatal("deleted previous working image")
	}
	if err = e.Execute(ctx, Action{Kind: "container", ID: newID, Operation: "stop"}, &output); err != nil {
		t.Fatal(err)
	}
	t.Run("container-logs", func(t *testing.T) {
		server, err := NewServer(e, testToken)
		if err != nil {
			t.Fatal(err)
		}
		w := agentRequest(server, "GET", "/v1/containers/"+newID+"/logs?tail=100&timestamps=true", "", testToken)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Z log-stdout") || !strings.Contains(w.Body.String(), "Z log-stderr") {
			t.Fatalf("stopped container logs: HTTP %d %q", w.Code, w.Body.String())
		}
		const message = "Error grabbing logs: application text"
		// A split first line and enough ordinary lines to exceed 256 KiB only in JSON.
		tty := docker("run", "-td", "alpine:3.23", "sh", "-c", `
			printf 'Error grabbing logs: %16980s\n' first
			for i in $(seq 1 497); do printf '%448d\n' "$i"; done
			echo "$1"`, "sh", message)
		t.Cleanup(func() { _ = run(ctx, "", io.Discard, "container", "rm", "-f", tty) })
		docker("wait", tty)
		// Inherited format preferences must not turn the display read into JSON.
		t.Setenv("DOCKER_CUSTOM_HEADERS", "Accept=application/jsonl")
		for _, option := range []string{"", "?timestamps=true"} {
			w = agentRequest(server, "GET", "/v1/containers/"+tty+"/logs"+option, "", testToken)
			text := w.Body.String()
			if w.Code != 200 || w.Header().Get(LogTruncatedHeader) != "" || strings.Count(text, "Error grabbing logs: ") != 2 ||
				!strings.Contains(text, "first") || !strings.HasSuffix(strings.TrimSpace(text), message) {
				t.Fatalf("legitimate TTY message lost: HTTP %d, %d bytes", w.Code, w.Body.Len())
			}
		}
		// The original container is gone, but Docker still resolves its ID as a name.
		alias := docker("run", "-d", "--name", id, "alpine:3.23", "echo", "different container")
		t.Cleanup(func() { _ = run(ctx, "", io.Discard, "container", "rm", "-f", alias) })
		docker("wait", alias)
		w = agentRequest(server, "GET", "/v1/containers/"+id+"/logs", "", testToken)
		if w.Code == 200 || strings.Contains(w.Body.String(), "different container") {
			t.Fatal("returned logs from a different container named after the removed ID")
		}
	})
	inv, err = e.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var volumeID string
	for _, r := range inv.Resources {
		if r.Kind == "volume" && strings.Contains(r.Name, project) {
			volumeID = r.ID
		}
	}
	if volumeID == "" {
		b, _ := json.Marshal(inv)
		t.Fatalf("missing volume: %s", b)
	}
	if err = e.Execute(ctx, Action{Kind: "volume", ID: volumeID, Operation: "delete", Confirmed: true}, &output); err == nil {
		t.Fatal("deleted stopped-container volume")
	}
	if err = e.Execute(ctx, Action{Kind: "container", ID: newID, Operation: "delete", Confirmed: true}, &output); err != nil {
		t.Fatal(err)
	}
	docker("volume", "inspect", volumeID)
	if err = e.Execute(ctx, Action{Kind: "volume", ID: volumeID, Operation: "delete", Confirmed: true}, &output); err != nil {
		t.Fatalf("unused volume: %v", err)
	}
	// Compile first; failed builds must preserve the running container.
	t.Setenv("COMPOSE_COMPATIBILITY", "1")
	platform := docker("image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", "alpine:3.23")
	content = "services:\n  web:\n    profiles: [jobs]\n    platform: " + platform + "\n    build: .\n    command: [sh, -c, 'sleep 3600']\n"
	if err = os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(root, "Dockerfile")
	writeBuild := func(version string) {
		t.Helper()
		if err := os.WriteFile(dockerfile, []byte("FROM alpine:3.23\nLABEL test.version="+version+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeBuild("one")
	docker("compose", "-p", project, "-f", file, "up", "-d", "--build", "web")
	id = docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	original = docker("inspect", "--format", "{{.Image}}", id)
	inv, err = e.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range inv.Containers {
		if c.ID == id {
			found = c.Buildable
		}
	}
	if !found {
		t.Fatal("local service not discovered as buildable")
	}
	snapshot, err = e.ImageSnapshot(ctx)
	if err != nil || len(snapshot.Containers) != 1 || snapshot.Containers[0].Skip == "" {
		t.Errorf("fresh Compose build exposed to registry checks: %+v %v", snapshot.Containers, err)
	}
	writeBuild("two")
	if err = e.Execute(ctx, Action{Kind: "container", ID: id, Operation: "build", Scope: "service"}, &output); err != nil {
		t.Fatalf("build: %v\n%s", err, output.String())
	}
	newID = docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	if newID == id || docker("inspect", "--format", "{{.Image}}", newID) == original {
		t.Fatal("build did not deploy new image")
	}
	if id, err := e.localImageID(ctx, original); err != nil || id != original {
		t.Fatal("rebuilding the same tag discarded the previous local image")
	}
	snapshot, err = e.ImageSnapshot(ctx)
	if err != nil || len(snapshot.Containers) != 1 || snapshot.Containers[0].Image != project+"_web" || snapshot.Containers[0].Skip == "" {
		t.Fatalf("implicit local build name exposed to registry checks: %+v %v", snapshot.Containers, err)
	}
	// A restored fallback may only have the name that the next build will move.
	docker("stop", newID)
	docker("tag", original, project+"_web")
	docker("image", "rm", "--no-prune", retentionTag(original))
	writeBuild("three")
	if err = e.Execute(ctx, Action{Kind: "container", ID: newID, Operation: "build", Scope: "service"}, &output); err != nil {
		t.Fatalf("retry with restored fallback: %v\n%s", err, output.String())
	}
	newID = docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	if id, err := e.localImageID(ctx, retentionTag(original)); err != nil || id != original {
		t.Fatal("retry did not pin the restored fallback before moving its only tag")
	}
	if err = os.WriteFile(dockerfile, []byte("FROM alpine:3.23\nRUN exit 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = e.Execute(ctx, Action{Kind: "container", ID: newID, Operation: "build", Scope: "service"}, &output); err == nil {
		t.Fatal("broken build succeeded")
	}
	if got := docker("compose", "-p", project, "-f", file, "ps", "-q", "web"); got != newID {
		t.Fatal("failed build replaced running container")
	}
	inv, err = e.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rollback *RollbackTarget
	for _, c := range inv.Containers {
		if c.ID == newID {
			rollback = c.Rollback
		}
	}
	if rollback == nil || rollback.ImageID != original {
		t.Fatal("previous build unavailable for rollback")
	}
	if err = e.Execute(ctx, Action{Kind: "container", Operation: "rollback", ID: newID, Scope: "service", Confirmed: true, RollbackSelection: rollback.Selection}, &output); err != nil {
		t.Fatalf("rollback: %v\n%s", err, output.String())
	}
	newID = docker("compose", "-p", project, "-f", file, "ps", "-q", "web")
	if docker("inspect", "--format", "{{.Image}}", newID) != original {
		t.Fatal("rollback did not restore original build")
	}
	snapshot, err = e.ImageSnapshot(ctx)
	if err != nil || len(snapshot.Containers) != 1 || snapshot.Containers[0].Image != project+"_web" || snapshot.Containers[0].Skip == "" {
		t.Fatalf("rollback lost the local build's name or registry exclusion: %+v %v", snapshot.Containers, err)
	}
	t.Run("bulk-cleanup", func(t *testing.T) {
		writeBuild("cleanup")
		docker("build", "-t", "docklight-cleanup-unused:latest", root)
		unusedImage := docker("image", "inspect", "--format", "{{.Id}}", "docklight-cleanup-unused:latest")
		usedVolume := docker("volume", "create", "cleanup-used-volume")
		unusedVolume := docker("volume", "create", "cleanup-unused-volume")
		usedNetwork := docker("network", "create", "cleanup-used-network")
		unusedNetwork := docker("network", "create", "cleanup-unused-network")
		keeper := docker("create", "--network", usedNetwork, "--mount", "type=volume,source="+usedVolume+",target=/data", "alpine:3.23", "true")
		other := docker("create", "busybox:1.37", "true")
		t.Cleanup(func() {
			_ = run(ctx, "", io.Discard, "image", "rm", unusedImage)
			_ = run(ctx, "", io.Discard, "container", "rm", keeper, other)
			_ = run(ctx, "", io.Discard, "volume", "rm", usedVolume, unusedVolume)
			_ = run(ctx, "", io.Discard, "network", "rm", usedNetwork, unusedNetwork)
		})
		for _, kind := range []string{"image", "volume", "network"} {
			var out bytes.Buffer
			if err := e.Execute(ctx, Action{Kind: kind, ID: "unused", Operation: "delete-unused", Confirmed: true}, &out); err != nil {
				t.Fatalf("%s cleanup: %v\n%s", kind, err, &out)
			}
			if !strings.Contains(out.String(), "Deleted "+kind+" ") || !strings.Contains(out.String(), "Cleanup totals:") {
				t.Fatalf("missing real %s deletion: %s", kind, &out)
			}
		}
		for kind, id := range map[string]string{"image": unusedImage, "volume": unusedVolume, "network": unusedNetwork} {
			if err := run(ctx, "", io.Discard, kind, "inspect", id); err == nil {
				t.Fatalf("unused %s %s survived cleanup", kind, id)
			}
		}
		docker("volume", "inspect", usedVolume)
		docker("network", "inspect", usedNetwork)
		for _, name := range []string{"bridge", "host", "none"} {
			docker("network", "inspect", name)
		}
		docker("image", "inspect", "alpine:3.23", "busybox:1.37")
		docker("container", "inspect", keeper, other, newID)
	})
}

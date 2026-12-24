package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func simulateUpgrade(f *fixture, next, status string) {
	old := f.containers[0].Image
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "image" && args[1] == "inspect" {
			if args[2] == "--format" {
				_, err := fmt.Fprintln(out, next)
				return err
			}
			return json.NewEncoder(out).Encode([]map[string]string{{"ID": old}, {"ID": next}})
		}
		return f.run(ctx, dir, out, args...)
	}
	afterUp(f, func() {
		f.containers[0].Image = next
		f.containers[0].ID = strings.Repeat("d", 64)
		f.containers[0].State.Status = status
	})
}

func TestRetentionPinsBeforeReplacingMutableTag(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		f := newFixture(t)
		old := f.containers[0].Image
		pinned, prepared := false, false
		f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
			if args[0] == "image" && args[1] == "ls" {
				if conflict {
					fmt.Fprintln(out, "sha256:"+strings.Repeat("c", 64))
				}
				return nil
			}
			if args[0] == "image" && args[1] == "tag" {
				if conflict || prepared || args[2] != old {
					t.Fatalf("unsafe tag: %v", args)
				}
				pinned = true
			}
			if args[0] == "compose" && slices.Contains(args, "pull") {
				prepared = true
			}
			return f.run(ctx, dir, out, args...)
		}
		err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Scope: "service", Operation: "upgrade"}, io.Discard)
		if (err != nil) != conflict || pinned == conflict || prepared == conflict {
			t.Fatalf("conflict=%v pinned=%v prepared=%v err=%v", conflict, pinned, prepared, err)
		}
	}
}

func TestRetentionHandlesPreexistingImageLoss(t *testing.T) {
	for _, scenario := range []string{"missing", "missing with fallback", "still local", "inventory unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			old := f.containers[0].Image
			next := "sha256:" + strings.Repeat("c", 64)
			target, err := f.e.composeTarget(f.containers[0])
			if err != nil {
				t.Fatal(err)
			}
			key, fallback := target.serviceKey("web"), ""
			if scenario == "missing with fallback" {
				fallback = "sha256:" + strings.Repeat("e", 64)
				if err := f.e.saveState(retentionFile, retention{key: {old: fallback}}); err != nil {
					t.Fatal(err)
				}
			}
			simulateUpgrade(f, next, "running")
			run := f.e.Run
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" {
					switch args[1] {
					case "tag":
						return fmt.Errorf("cannot tag image")
					case "ls":
						if args[len(args)-1] == retentionTag(old) {
							return nil
						}
						switch scenario {
						case "inventory unavailable":
							return fmt.Errorf("cannot list images")
						case "still local":
							fmt.Fprintln(out, old)
						}
						_, err := fmt.Fprintln(out, next)
						return err
					}
				}
				return run(ctx, dir, out, args...)
			}
			var output bytes.Buffer
			err = f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Scope: "service", Operation: "upgrade"}, &output)
			if !strings.HasPrefix(scenario, "missing") {
				if err == nil || strings.Contains(output.String(), "upgrade selected") {
					t.Fatalf("unexpected deployment after tag failure: %v %s", err, &output)
				}
				return
			}
			if err != nil || f.containers[0].Image != next || !strings.Contains(output.String(), old) {
				t.Fatalf("missing image blocked upgrade or went unreported: %v %s", err, &output)
			}
			records, err := f.e.retainedImages()
			if err != nil || records[key][next] != fallback {
				t.Fatalf("incorrect recovery image: %v %v", records, err)
			}
		})
	}
}

func TestRetentionRotationAndFailedDeployment(t *testing.T) {
	f := newFixture(t)
	c := &f.containers[0]
	target, err := f.e.composeTarget(*c)
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	first, second, third := c.Image, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
	for _, step := range []struct {
		next, state, want string
		complete          bool
	}{
		{second, "running", first, true},
		{second, "running", first, true},
		{third, "running", second, false},
		{third, "exited", first, true},
		{first, "running", third, true},
	} {
		c.State.Status = step.state
		images := map[string]string{"web": step.next}
		records, err := f.e.retainBeforeDeploy(target, f.containers, images, map[string]bool{c.Image: true})
		if err != nil {
			t.Fatal(err)
		}
		if step.complete {
			if err = f.e.finishRetention(target, images, records); err != nil {
				t.Fatal(err)
			}
			c.Image = step.next
		}
		got, err := f.e.retainedImages()
		if err != nil || got[key][step.next] != step.want || (step.complete && len(got[key]) != 1) || (!step.complete && got[key][second] != first) {
			t.Fatalf("after %+v: %v %v", step, got, err)
		}
	}
}

func TestReleasedImageCleanupVerifiesRetentionAlias(t *testing.T) {
	for _, moved := range []bool{false, true} {
		f := newFixture(t)
		id := "sha256:" + strings.Repeat("c", 64)
		tag := retentionTag(id)
		var removed []string
		f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
			if args[0] == "image" && args[1] == "inspect" {
				if args[2] == "--format" {
					current := id
					if moved {
						current = f.containers[0].Image
					}
					_, err := fmt.Fprintln(out, current)
					return err
				}
				return json.NewEncoder(out).Encode([]map[string]any{{"ID": id, "RepoTags": []string{"example:old", tag}}})
			}
			if args[0] == "image" && args[1] == "rm" {
				if len(args) != 4 || args[2] != "--no-prune" {
					t.Fatal(args)
				}
				removed = append(removed, args[3])
			}
			return f.run(ctx, dir, out, args...)
		}
		err := f.e.Execute(t.Context(), Action{Kind: "image", Operation: "delete", ID: id, Confirmed: true}, io.Discard)
		if (err != nil) != moved || moved && len(removed) > 0 || !moved && !slices.Equal(removed, []string{tag, id}) {
			t.Fatalf("moved=%v removed=%v err=%v", moved, removed, err)
		}
	}
}

func TestCorruptRetentionBlocksImageRemovalAndDeployment(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(filepath.Join(f.e.DataDir, retentionFile), []byte(`{"bad":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []Action{
		{Kind: "image", Operation: "delete-unused", ID: "unused", Confirmed: true},
		{Kind: "container", Operation: "upgrade", ID: testID, Scope: "service"},
	} {
		if f.e.Execute(t.Context(), action, io.Discard) == nil {
			t.Fatal("ignored corrupt state")
		}
	}
	for _, call := range f.calls {
		if slices.Contains(call, "rm") || slices.Contains(call, "up") {
			t.Fatalf("unsafe command: %v", call)
		}
	}
	inv, err := f.e.Inventory(t.Context())
	if err != nil || len(inv.Containers) != 1 || !slices.ContainsFunc(inv.Resources, func(r Resource) bool { return r.ID == "unused-image" && r.Protected }) {
		t.Fatalf("corrupt retention should isolate images, not hide inventory: %v", err)
	}
	if err := f.e.Execute(t.Context(), Action{Kind: "volume", ID: "unused-volume", Operation: "delete", Confirmed: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionRecoversAfterPartialReplicaChange(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		f := newFixture(t)
		c := f.containers[0]
		target, err := f.e.composeTarget(c)
		if err != nil {
			t.Fatal(err)
		}
		key := target.serviceKey("web")
		previous, broken, next := c.Image, "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
		if err := f.e.saveState(retentionFile, retention{key: {broken: previous}}); err != nil {
			t.Fatal(err)
		}
		c.Image, c.State.Status = broken, "exited"
		f.containers = append(f.containers, c)
		if reverse {
			slices.Reverse(f.containers)
		}
		records, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": next}, map[string]bool{previous: true, broken: true})
		if err != nil || records[key][next] != previous {
			t.Errorf("lost previous working image in mixed replicas, reverse=%v: %v %v", reverse, records, err)
		}
	}
}

func TestRetainWorkingImageAcrossRestartAndCleanup(t *testing.T) {
	for _, status := range []string{"running", "exited"} {
		t.Run(status, func(t *testing.T) {
			f := newFixture(t)
			old := f.containers[0].Image
			simulateUpgrade(f, "sha256:"+strings.Repeat("c", 64), status)
			err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Scope: "service", Operation: "upgrade"}, io.Discard)
			if (err == nil) != (status == "running") {
				t.Fatal(err)
			}
			e := &Engine{DataDir: f.e.DataDir, Root: f.e.Root, Run: f.e.Run}
			inv, err := e.Inventory(t.Context())
			if err != nil || !slices.ContainsFunc(inv.Resources, func(r Resource) bool { return r.ID == old && r.Protected }) {
				t.Errorf("previous image unprotected: %+v %v", inv.Resources, err)
			}
			if e.Execute(t.Context(), Action{Kind: "image", Operation: "delete", ID: old, Confirmed: true}, io.Discard) == nil {
				t.Error("single deletion succeeded")
			}
			if err := e.Execute(t.Context(), Action{Kind: "image", Operation: "delete-unused", ID: "unused", Confirmed: true}, io.Discard); err != nil {
				t.Fatal(err)
			}
			for _, call := range f.calls {
				if call[0] == "image" && call[1] == "rm" {
					t.Fatalf("removed %v", call)
				}
			}
		})
	}
}

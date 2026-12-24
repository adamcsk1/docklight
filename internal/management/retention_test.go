package management

import (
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
		records, err := f.e.retainBeforeDeploy(target, f.containers, images)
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

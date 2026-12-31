package management

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRollbackSelection(t *testing.T) {
	for _, scenario := range []string{"confirmed", "unconfirmed", "stack", "missing", "forged", "changed replicas", "protected", "one-off", "wrong local image", "failed verification"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			current := f.containers[0].Image
			previous := "sha256:" + strings.Repeat("c", 64)
			target, err := f.e.composeTarget(f.containers[0])
			if err != nil {
				t.Fatal(err)
			}
			key := target.serviceKey("web")
			if err := f.e.saveState(retentionFile, map[string]map[string]string{key: {current: previous}}); err != nil {
				t.Fatal(err)
			}
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" && args[1] == "inspect" {
					if args[2] == "--format" {
						if args[len(args)-1] != previous {
							t.Fatal("looked up a tag instead of the retained image ID")
						}
						id := previous
						if scenario == "wrong local image" {
							id = current
						}
						_, err := fmt.Fprintln(out, id)
						return err
					}
					return json.NewEncoder(out).Encode([]map[string]string{{"ID": current}, {"ID": previous}})
				}
				return f.run(ctx, dir, out, args...)
			}
			inv, err := f.e.Inventory(t.Context())
			if err != nil || inv.Containers[0].Rollback == nil || inv.Containers[0].Rollback.ImageID != previous {
				t.Fatalf("missing recovery target: %+v %v", inv.Containers, err)
			}
			a := Action{Kind: "container", ID: testID, Operation: "rollback", Scope: "service", Confirmed: true, RollbackSelection: inv.Containers[0].Rollback.Selection}
			switch scenario {
			case "unconfirmed":
				a.Confirmed = false
			case "stack":
				a.Scope = "stack"
			case "missing":
				a.RollbackSelection = ""
			case "forged":
				a.RollbackSelection = strings.Repeat("0", 64)
			case "changed replicas":
				replica := f.containers[0]
				replica.ID = strings.Repeat("e", 64)
				f.containers = append(f.containers, replica)
			case "protected":
				f.containers[0].Config.Labels[RoleLabel] = "agent"
			case "one-off":
				f.containers[0].Config.Labels[OneOffLabel] = "True"
			}
			afterUp(f, func() {
				f.containers[0].Image = previous
				if scenario == "failed verification" {
					f.containers[0].State.Status = "exited"
				}
			})
			err = f.e.Execute(t.Context(), a, io.Discard)
			if (err == nil) != (scenario == "confirmed") {
				t.Fatalf("rollback: %v", err)
			}
			up := false
			for _, args := range f.calls {
				if args[0] != "compose" || slices.Contains(args, "config") {
					continue
				}
				if !slices.Contains(args, "up") || !slices.Contains(args, "--no-build") || !slices.Contains(args, "--no-deps") || !strings.Contains(strings.Join(args, " "), "--pull never") || args[len(args)-1] != "web" || f.override["services"]["web"]["image"] != previous {
					t.Fatalf("unsafe rollback: %v", args)
				}
				up = true
			}
			if up != (scenario == "confirmed" || scenario == "failed verification") {
				t.Fatalf("unexpected deployment: %v", up)
			}
			records, err := f.e.retainedImages()
			if err != nil || (records[key].Images == nil) != (scenario == "confirmed") {
				t.Fatalf("unexpected retention: %v %v", records, err)
			}
		})
	}
}

func TestRollbackHiddenForInconsistentComposeTargets(t *testing.T) {
	f := newFixture(t)
	simulateUpgrade(f, "sha256:"+strings.Repeat("c", 64), "running")
	if err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Operation: "upgrade", Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	replica := f.containers[0]
	replica.ID = strings.Repeat("e", 64)
	replica.Config.Labels = maps.Clone(replica.Config.Labels)
	dir, err := os.MkdirTemp(f.e.Root, "other")
	if err != nil {
		t.Fatal(err)
	}
	replica.Config.Labels[WorkingDirLabel] = dir
	f.containers = append(f.containers, replica)
	inv, err := f.e.Inventory(t.Context())
	if err != nil || len(inv.Containers) != 2 {
		t.Fatalf("inventory: %v", err)
	}
	for _, c := range inv.Containers {
		if !c.ComposeAvailable || c.Rollback != nil {
			t.Fatalf("rollback offered across different Compose directories: %+v", c.Rollback)
		}
	}
}

func TestRollbackMixedReplicas(t *testing.T) {
	for _, scenario := range []string{"shared", "original present", "earlier fallback", "conflict", "ambiguous", "unrelated"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			c := f.containers[0]
			target, err := f.e.composeTarget(c)
			if err != nil {
				t.Fatal(err)
			}
			good := c.Image
			a, b := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
			pairs := map[string]string{a: good, b: good}
			switch scenario {
			case "original present", "earlier fallback":
				b = good
				pairs = map[string]string{a: good}
				if scenario == "earlier fallback" {
					pairs[good] = "sha256:" + strings.Repeat("e", 64)
				}
			case "conflict":
				pairs[b] = "sha256:" + strings.Repeat("e", 64)
			case "ambiguous":
				pairs = map[string]string{a: b, b: a}
			case "unrelated":
				delete(pairs, b)
			}
			f.containers[0].Image, f.containers[0].State.Status = a, "exited"
			c.ID, c.Image = strings.Repeat("f", 64), b
			f.containers = append(f.containers, c)
			if err := f.e.saveState(retentionFile, retention{target.serviceKey("web"): {Name: "web/web", Images: pairs}}); err != nil {
				t.Fatal(err)
			}
			if scenario == "earlier fallback" {
				next := map[string]string{"web": "sha256:" + strings.Repeat("9", 64)}
				if _, err := f.e.retainBeforeDeploy(target, f.containers, next, map[string]bool{good: true, a: true}); err != nil {
					t.Fatal(err)
				}
				// If Compose fails after removing the broken replica, only the original remains.
				records, err := f.e.retainedImages()
				if err != nil {
					t.Fatal(err)
				}
				if choice := records.target(target, "web", map[string]string{c.ID: good}); choice == nil || choice.ImageID != pairs[good] {
					t.Fatal("retry lost the original replica's rollback target")
				}
			}
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if i := slices.Index(args, "--output"); i >= 0 {
					return os.WriteFile(args[i+1], []byte(`{"services":{"web":{"image":"example:latest","scale":0}}}`), 0600)
				}
				if slices.Contains(args, "up") && strings.Count(strings.Join(args, " "), "--scale web=2") != 1 {
					t.Fatalf("rollback must pin the current replica count exactly once: %v", args)
				}
				if args[0] == "image" && args[1] == "inspect" {
					if args[2] == "--format" {
						_, err := fmt.Fprintln(out, good)
						return err
					}
					return json.NewEncoder(out).Encode([]map[string]string{{"ID": good}, {"ID": a}, {"ID": b}})
				}
				return f.run(ctx, dir, out, args...)
			}
			inv, err := f.e.Inventory(t.Context())
			if err != nil || len(inv.Containers) != 2 {
				t.Fatalf("inventory: %v", err)
			}
			rollback := inv.Containers[0].Rollback
			if scenario == "conflict" || scenario == "ambiguous" || scenario == "unrelated" {
				if rollback != nil || inv.Containers[1].Rollback != nil {
					t.Fatal("offered rollback without a unique shared target")
				}
				return
			}
			if rollback == nil || rollback.ImageID != good || inv.Containers[1].Rollback != rollback {
				t.Fatal("mixed service cannot recover directly")
			}
			action := Action{Kind: "container", Operation: "rollback", Scope: "service", ID: testID, Confirmed: true, RollbackSelection: rollback.Selection}
			f.containers[0].Image, f.containers[1].Image = b, a
			if err := f.e.Execute(t.Context(), action, io.Discard); err == nil || f.override != nil {
				t.Fatal("accepted changed replica images with the same IDs")
			}
			f.containers[0].Image, f.containers[1].Image = a, b
			slices.Reverse(f.containers)
			afterUp(f, func() {
				for i := range f.containers {
					f.containers[i].Image, f.containers[i].State.Status = good, "running"
				}
			})
			if err := f.e.Execute(t.Context(), action, io.Discard); err != nil || f.override["services"]["web"]["image"] != good {
				t.Fatalf("restore failed: %v", err)
			}
		})
	}
}

func TestRollbackAfterDisconnectedRetry(t *testing.T) {
	f := newFixture(t)
	c := &f.containers[0]
	target, err := f.e.composeTarget(*c)
	if err != nil {
		t.Fatal(err)
	}
	old, earlier := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
	next, current := "sha256:"+strings.Repeat("e", 64), c.Image
	if err := f.e.saveState(retentionFile, retention{target.serviceKey("web"): {Images: map[string]string{old: earlier}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": next}, map[string]bool{current: true}); err != nil {
		t.Fatal(err)
	}
	// Only the disconnected recovery image remains local after a failed deployment.
	c.Image, c.State.Status = next, "exited"
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "image" && args[1] == "inspect" {
			return json.NewEncoder(out).Encode([]map[string]string{{"ID": earlier}})
		}
		return f.run(ctx, dir, out, args...)
	}
	inv, err := f.e.Inventory(t.Context())
	if err != nil || len(inv.Containers) != 1 || inv.Containers[0].Rollback != nil ||
		!slices.ContainsFunc(inv.Resources, func(r Resource) bool { return r.ID == earlier && r.Protected }) {
		t.Fatalf("expected cleanup protection without a rollback offer: %+v %v", inv, err)
	}
}

func TestRollbackAfterRepeatedPartialDeployments(t *testing.T) {
	f := newFixture(t)
	c := f.containers[0]
	target, err := f.e.composeTarget(c)
	if err != nil {
		t.Fatal(err)
	}
	good, next := c.Image, "sha256:"+strings.Repeat("e", 64)
	c.ID = strings.Repeat("f", 64)
	f.containers = append(f.containers, c)
	pairs := map[string]string{}
	for i, ch := range []string{"c", "d"} {
		broken := "sha256:" + strings.Repeat(ch, 64)
		f.containers[i].Image, f.containers[i].State.Status = broken, "exited"
		pairs[broken] = good
	}
	if err := f.e.saveState(retentionFile, map[string]map[string]string{target.serviceKey("web"): pairs}); err != nil {
		t.Fatal(err)
	}
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "image" && args[1] == "inspect" {
			if args[2] == "--format" {
				_, err := fmt.Fprintln(out, next)
				return err
			}
			return json.NewEncoder(out).Encode([]map[string]string{{"ID": good}, {"ID": next}})
		}
		return f.run(ctx, dir, out, args...)
	}
	afterUp(f, func() {
		for i := range f.containers {
			f.containers[i].ID = fmt.Sprintf("%064x", i+10)
			f.containers[i].Image, f.containers[i].State.Status = next, "running"
		}
	})
	if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "upgrade", ID: testID, Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	restarted := &Engine{Root: f.e.Root, DataDir: f.e.DataDir, Run: f.e.Run}
	inv, err := restarted.Inventory(t.Context())
	if err != nil || len(inv.Containers) != 2 {
		t.Fatalf("inventory after restart: %v", err)
	}
	for _, replica := range inv.Containers {
		if replica.Rollback == nil || replica.Rollback.ImageID != good || replica.Rollback.Selection != inv.Containers[0].Rollback.Selection {
			t.Fatalf("missing shared rollback after restart: %+v", replica.Rollback)
		}
	}
}

func TestRollbackDiscoveryPrioritizesRecovery(t *testing.T) {
	f := newFixture(t)
	simulateUpgrade(f, "sha256:"+strings.Repeat("c", 64), "running")
	if err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Operation: "upgrade", Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	slow := f.containers[0]
	slow.ID = strings.Repeat("f", 64)
	slow.Config.Labels = maps.Clone(slow.Config.Labels)
	slow.Config.Labels[ProjectLabel] = "slow"
	f.containers = append([]inspectContainer{slow}, f.containers...)
	run := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if slices.Contains(args, "config") && slices.Contains(args, "slow") {
			<-ctx.Done()
			return ctx.Err()
		}
		return run(ctx, dir, out, args...)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	inv, err := f.e.Inventory(ctx)
	if err != nil || len(inv.Containers) != 2 || inv.Containers[1].Project != "web" || inv.Containers[1].Rollback == nil {
		t.Fatalf("unrelated discovery hid recovery: %+v %v", inv.Containers, err)
	}
}

func TestRollbackDiscoveryRotatesAfterTimeout(t *testing.T) {
	t.Run("stable", func(t *testing.T) { checkRollbackRotation(t, false) })
	t.Run("reordered", func(t *testing.T) { checkRollbackRotation(t, true) })
}

func checkRollbackRotation(t *testing.T, reorder bool) {
	f := newFixture(t)
	c := f.containers[0]
	previous := "sha256:" + strings.Repeat("c", 64)
	slow := c
	slow.ID, slow.Config.Labels = strings.Repeat("e", 64), maps.Clone(c.Config.Labels)
	slow.Config.Labels[ProjectLabel] = "slow"
	f.containers = []inspectContainer{slow, c}
	records := map[string]map[string]string{}
	for _, replica := range f.containers {
		target, err := f.e.composeTarget(replica)
		if err != nil {
			t.Fatal(err)
		}
		records[target.serviceKey("web")] = map[string]string{c.Image: previous}
	}
	if err := f.e.saveState(retentionFile, records); err != nil {
		t.Fatal(err)
	}
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "image" && args[1] == "inspect" {
			return json.NewEncoder(out).Encode([]map[string]string{{"ID": previous}})
		}
		if slices.Contains(args, "config") && slices.Contains(args, "slow") {
			<-ctx.Done()
			return ctx.Err()
		}
		return f.run(ctx, dir, out, args...)
	}
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		inv, err := f.e.Inventory(ctx)
		cancel()
		if err != nil || len(inv.Containers) != 2 || inv.Containers[0].Rollback != nil {
			t.Fatalf("invalid discovery: %+v %v", inv.Containers, err)
		}
		if inv.Containers[1].Rollback != nil {
			return
		}
		if reorder {
			slices.Reverse(f.containers)
		}
	}
	t.Fatal("reconnecting never reached the second recovery project")
}

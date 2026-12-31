package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
			if slices.Contains(args, "pull") {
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

func TestRetentionRestoredFallbackDuringBuild(t *testing.T) {
	for _, scenario := range []string{"restored", "lost during verification", "tag conflict"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			f.buildable = map[string]bool{"web": true}
			c := &f.containers[0]
			target, err := f.e.composeTarget(*c)
			if err != nil {
				t.Fatal(err)
			}
			key := target.serviceKey("web")
			earlier, restored := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("c", 64)
			c.State.Status = "exited"
			f.prepared = "sha256:" + strings.Repeat("d", 64)
			if err := f.e.saveState(retentionFile, retention{key: {Images: map[string]string{c.Image: restored, restored: earlier}}}); err != nil {
				t.Fatal(err)
			}
			// The fallback was restored under the build's mutable tag alone.
			pinned, built, available := false, false, true
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				switch {
				case args[0] == "image" && args[1] == "ls" && args[len(args)-1] == retentionTag(restored) && scenario == "tag conflict":
					_, err := fmt.Fprintln(out, earlier)
					return err
				case args[0] == "image" && args[1] == "tag" && args[2] == restored:
					pinned = !built && args[3] == retentionTag(restored)
				case args[0] == "buildx":
					built, available = true, pinned
				case args[0] == "image" && args[1] == "inspect":
					if args[2] != "--format" {
						return json.NewEncoder(out).Encode([]map[string]string{{"ID": earlier}})
					}
					id := args[len(args)-1]
					if id == restored && !available {
						return errors.New("image no longer local")
					}
					_, err := fmt.Fprintln(out, id)
					return err
				}
				return f.run(ctx, dir, out, args...)
			}
			afterUp(f, func() {
				c.Image, c.State.Status = f.prepared, "running"
				if scenario == "lost during verification" {
					available = false
				}
			})
			err = f.e.Execute(t.Context(), Action{Kind: "container", Operation: "build", ID: c.ID, Scope: "service"}, io.Discard)
			if scenario == "tag conflict" {
				if err == nil || built || pinned {
					t.Fatalf("conflicting retention tag: built=%v pinned=%v err=%v", built, pinned, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			restarted := &Engine{Root: f.e.Root, DataDir: f.e.DataDir, Run: f.e.Run}
			records, err := restarted.retainedImages()
			if err != nil || records[key].Images[f.prepared] != restored {
				t.Fatalf("wrong fallback after restart: %v %v", records, err)
			}
			if scenario == "restored" {
				if !available || !slices.Equal(records[key].protectedImages(), []string{restored}) {
					t.Fatalf("build displaced restored fallback: available=%v record=%v", available, records[key])
				}
				return
			}
			if err := restarted.Execute(t.Context(), Action{Kind: "image", Operation: "delete", ID: earlier, Confirmed: true}, io.Discard); err == nil {
				t.Error("single cleanup removed the last usable recovery image")
			}
			if err := restarted.Execute(t.Context(), Action{Kind: "image", Operation: "delete-unused", ID: "unused", Confirmed: true}, io.Discard); err != nil {
				t.Fatal(err)
			}
			for _, call := range f.calls {
				if call[0] == "image" && call[1] == "rm" {
					t.Fatalf("cleanup reached Docker after fallback loss: %v", call)
				}
			}
		})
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
				if err := f.e.saveState(retentionFile, map[string]map[string]string{key: {old: fallback}}); err != nil {
					t.Fatal(err)
				}
			}
			simulateUpgrade(f, next, "running")
			run := f.e.Run
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" {
					if fallback != "" && (args[1] == "ls" && args[len(args)-1] == retentionTag(fallback) || args[1] == "inspect" && args[len(args)-1] == fallback) {
						_, err := fmt.Fprintln(out, fallback)
						return err
					}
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
			if err != nil || records[key].Images[next] != fallback {
				t.Fatalf("incorrect recovery image: %v %v", records, err)
			}
		})
	}
}

func inspectLocalImages(ids ...string) Runner {
	return func(_ context.Context, _ string, out io.Writer, args ...string) error {
		id := args[len(args)-1]
		if args[0] != "image" || args[1] != "inspect" || !slices.Contains(ids, id) {
			return fmt.Errorf("unexpected image lookup: %v", args)
		}
		_, err := fmt.Fprintln(out, id)
		return err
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
	f.e.Run = inspectLocalImages(first, second, third)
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
		pinned := map[string]bool{c.Image: true}
		records, err := f.e.retainBeforeDeploy(target, f.containers, images, pinned)
		if err != nil {
			t.Fatal(err)
		}
		if step.complete {
			if err = f.e.finishRetention(t.Context(), target, images, records, pinned); err != nil {
				t.Fatal(err)
			}
			c.Image = step.next
		}
		got, err := f.e.retainedImages()
		pairs := got[key].Images
		if err != nil || pairs[step.next] != step.want || (step.complete && len(pairs) != 1) || (!step.complete && pairs[second] != first) {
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
		if err := f.e.saveState(retentionFile, map[string]map[string]string{key: {broken: previous}}); err != nil {
			t.Fatal(err)
		}
		c.Image, c.State.Status = broken, "exited"
		f.containers = append(f.containers, c)
		if reverse {
			slices.Reverse(f.containers)
		}
		records, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": next}, map[string]bool{previous: true, broken: true})
		if err != nil || records[key].Images[next] != previous {
			t.Errorf("lost previous working image in mixed replicas, reverse=%v: %v %v", reverse, records, err)
		}
	}
}

func TestRetentionPreservesConflictingReplicaFallbacks(t *testing.T) {
	f := newFixture(t)
	c := f.containers[0]
	target, err := f.e.composeTarget(c)
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	a, b := c.Image, "sha256:"+strings.Repeat("c", 64)
	other, previous := "sha256:"+strings.Repeat("d", 64), "sha256:"+strings.Repeat("e", 64)
	if err := f.e.saveState(retentionFile, retention{key: {Images: map[string]string{a: b, other: previous}}}); err != nil {
		t.Fatal(err)
	}
	for i, image := range []string{b, other} {
		c.ID, c.Image = fmt.Sprintf("%064x", i+1), image
		f.containers = append(f.containers, c)
	}
	next := "sha256:" + strings.Repeat("f", 64)
	pinned := map[string]bool{a: true, b: true, other: true}
	records, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": next}, pinned)
	pairs := records[key].Images
	if err != nil || pairs[a] != b || pairs[other] != previous || pairs[next] != "" {
		t.Fatalf("replaced conflicting recovery records with a guess: %v %v", pairs, err)
	}
	// Retrying an already deployed image must not select its fallback by accident.
	retry := map[string]string{"web": a}
	records, err = f.e.retainBeforeDeploy(target, f.containers, retry, pinned)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.finishRetention(t.Context(), target, retry, records, pinned); err != nil {
		t.Fatal(err)
	}
	records, err = f.e.retainedImages()
	if err != nil || records[key].Images[a] != b || records[key].Images[other] != previous {
		t.Fatalf("verified retry dropped conflicting recovery records: %v %v", records, err)
	}
	// Once replicas converge on a, a no-op retry still needs a usable fallback.
	f.containers = f.containers[:1]
	simulateUpgrade(f, a, "running") // The local store no longer resolves b.
	if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "upgrade", ID: testID, Scope: "service"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	records, err = f.e.retainedImages()
	if err != nil || records[key].Images[other] != previous {
		t.Fatalf("retry with an unavailable fallback dropped the other recovery image: %v %v", records, err)
	}
}

func TestRetentionKeepsEarlierImageUntilRetryVerified(t *testing.T) {
	f := newFixture(t)
	current := f.containers[0]
	target, err := f.e.composeTarget(current)
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	earlier, partial, next := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
	// B retained A before an interrupted rollout left replicas on B and C.
	pairs := map[string]string{current.Image: earlier, partial: current.Image}
	if err := f.e.saveState(retentionFile, retention{key: {Images: pairs}}); err != nil {
		t.Fatal(err)
	}
	broken := current
	broken.ID, broken.Image, broken.State.Status = strings.Repeat("f", 64), partial, "exited"
	f.containers = append(f.containers, broken)
	upErr := errors.New("compose up failed")
	failUp := true
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if failUp && args[0] == "compose" && slices.Contains(args, "up") {
			return upErr
		}
		if args[0] == "image" && args[1] == "inspect" {
			if args[2] == "--format" {
				id := f.prepared
				if args[len(args)-1] == current.Image {
					id = current.Image
				}
				_, err := fmt.Fprintln(out, id)
				return err
			}
			return json.NewEncoder(out).Encode([]map[string]string{{"ID": earlier}})
		}
		return f.run(ctx, dir, out, args...)
	}
	upgrade := Action{Kind: "container", Operation: "upgrade", ID: broken.ID, Scope: "service"}
	retry := func(image string) {
		t.Helper()
		f.prepared = image
		if err := f.e.Execute(t.Context(), upgrade, io.Discard); !errors.Is(err, upErr) {
			t.Fatalf("expected failure at Compose up: %v", err)
		}
		restarted := &Engine{Root: f.e.Root, DataDir: f.e.DataDir, Run: f.e.Run}
		records, err := restarted.retainedImages()
		if err != nil {
			t.Fatal(err)
		}
		got := records[key].Images
		if got[current.Image] != earlier || got[partial] != current.Image || got[image] != current.Image {
			t.Errorf("retry of %s lost a recovery mapping: %v", image, got)
		}
		if err := restarted.Execute(t.Context(), Action{Kind: "image", Operation: "delete", ID: earlier, Confirmed: true}, io.Discard); err == nil {
			t.Error("single cleanup removed the earlier image")
		}
		if err := restarted.Execute(t.Context(), Action{Kind: "image", Operation: "delete-unused", ID: "unused", Confirmed: true}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	retry(partial)
	retry(next)
	// The last B replica can disappear while C is still unhealthy.
	f.containers = []inspectContainer{broken}
	retry(next)
	for _, call := range f.calls {
		if call[0] == "image" && call[1] == "rm" {
			t.Fatalf("cleanup reached Docker before verification: %v", call)
		}
	}
	failUp = false
	afterUp(f, func() {
		f.containers[0].Image, f.containers[0].State.Status = next, "running"
	})
	if err := f.e.Execute(t.Context(), upgrade, io.Discard); err != nil {
		t.Fatal(err)
	}
	records, err := f.e.retainedImages()
	if err != nil || len(records[key].Images) != 1 || records[key].Images[next] != current.Image {
		t.Fatalf("wrong protection after verified retry: %v %v", records, err)
	}
}

func TestRetentionRejectsChainWithoutSharedFallback(t *testing.T) {
	f := newFixture(t)
	a, b := "sha256:"+strings.Repeat("a", 64), f.containers[0].Image
	c, d := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
	for _, missing := range []string{"", a, c, d} {
		if err := f.e.saveState(retentionFile, retention{testID: {Images: map[string]string{d: c, c: b, b: a}, Missing: missing}}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.e.retainedImages(); err == nil {
			t.Fatalf("accepted unrelated recovery chain with missing image %q", missing)
		}
	}
}

func TestRetentionPreservesRecoveryWhenSharedFallbackMissing(t *testing.T) {
	f := newFixture(t)
	c := f.containers[0]
	target, err := f.e.composeTarget(c)
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	missing, partial := c.Image, "sha256:"+strings.Repeat("c", 64)
	previous, next := "sha256:"+strings.Repeat("d", 64), "sha256:"+strings.Repeat("e", 64)
	if err := f.e.saveState(retentionFile, retention{key: {Images: map[string]string{partial: missing, missing: previous}}}); err != nil {
		t.Fatal(err)
	}
	c.ID, c.Image = strings.Repeat("f", 64), partial
	f.containers = append(f.containers, c)
	pinned := map[string]bool{missing: false, partial: true}
	if _, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": next}, pinned); err != nil {
		t.Fatal(err)
	}
	// A failed up leaves the original replicas and the earlier usable image.
	records, err := f.e.retainedImages()
	pairs := records[key].Images
	if err != nil || pairs[partial] != missing || pairs[missing] != previous || pairs[next] != "" {
		t.Errorf("lost previous protection in favor of a missing image: %v %v", pairs, err)
	}
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "image" && args[1] == "inspect" {
			return json.NewEncoder(out).Encode([]map[string]string{{"ID": previous}})
		}
		return f.run(ctx, dir, out, args...)
	}
	if err := f.e.Execute(t.Context(), Action{Kind: "image", Operation: "delete", ID: previous, Confirmed: true}, io.Discard); err == nil {
		t.Error("cleanup removed the earlier recovery image")
	}
	// A successful retry of the partial image must not compact away protection either.
	retry := map[string]string{"web": partial}
	records, err = f.e.retainBeforeDeploy(target, f.containers, retry, pinned)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.finishRetention(t.Context(), target, retry, records, pinned); err != nil {
		t.Fatal(err)
	}
	records, err = f.e.retainedImages()
	if err != nil || records[key].Images[missing] != previous {
		t.Fatal("a retry discarded the earlier recovery image")
	}
}

func TestRetentionAfterLastFallbackReplicaIsReplaced(t *testing.T) {
	for _, scenario := range []string{"no-op", "unhealthy retry", "fallback restored"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			current := f.containers[0].Image
			target, err := f.e.composeTarget(f.containers[0])
			if err != nil {
				t.Fatal(err)
			}
			key := target.serviceKey("web")
			fallback, earlier := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
			// A partial deployment finished on current, but Docker lost its fallback.
			if err := f.e.saveState(retentionFile, retention{key: {Images: map[string]string{current: fallback, fallback: earlier}}}); err != nil {
				t.Fatal(err)
			}
			if scenario == "unhealthy retry" {
				f.containers[0].State.Status = "exited"
				f.prepared = "sha256:" + strings.Repeat("e", 64)
			}
			simulateUpgrade(f, f.prepared, "running")
			run := f.e.Run
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" && args[1] == "tag" && args[2] == fallback && scenario != "fallback restored" {
					return fmt.Errorf("image no longer local")
				}
				if args[0] == "image" && args[1] == "inspect" && args[len(args)-1] == fallback {
					if scenario != "fallback restored" {
						return fmt.Errorf("image no longer local")
					}
					_, err := fmt.Fprintln(out, fallback)
					return err
				}
				return run(ctx, dir, out, args...)
			}
			if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "upgrade", ID: testID, Scope: "service"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			records, err := f.e.retainedImages()
			pairs := records[key].Images
			want := earlier
			if scenario == "fallback restored" {
				want = ""
			}
			if err != nil || pairs[current] != fallback || pairs[fallback] != want {
				t.Fatalf("incorrect recovery protection after retry: %v %v", pairs, err)
			}
		})
	}
}

func TestRetentionProtectsEarlierImageDuringFreshDeployment(t *testing.T) {
	f := newFixture(t)
	current := f.containers[0].Image
	target, err := f.e.composeTarget(f.containers[0])
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	missing, earlier := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
	if err := f.e.saveState(retentionFile, retention{key: {Images: map[string]string{current: missing, missing: earlier}}}); err != nil {
		t.Fatal(err)
	}
	// All replicas recovered, but their immediate fallback is still unavailable.
	next := "sha256:" + strings.Repeat("e", 64)
	images := map[string]string{"web": next}
	pinned := map[string]bool{current: true, missing: false}
	records, err := f.e.retainBeforeDeploy(target, f.containers, images, pinned)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.e.retainedImages()
	if err != nil || saved[key].Images[next] != current || saved[key].Images[current] != missing || saved[key].Images[missing] != earlier {
		t.Fatalf("lost a usable recovery image before verification: %v %v", saved, err)
	}
	if err := f.e.finishRetention(t.Context(), target, images, records, pinned); err != nil {
		t.Fatal(err)
	}
	saved, err = f.e.retainedImages()
	if err != nil || len(saved[key].Images) != 1 || saved[key].Images[next] != current {
		t.Fatalf("did not rotate to the verified recovery image: %v %v", saved, err)
	}
}

func TestRetentionAfterDisconnectedRetry(t *testing.T) {
	f := newFixture(t)
	c := &f.containers[0]
	target, err := f.e.composeTarget(*c)
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	earlier, missing := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("c", 64)
	retry, next := "sha256:"+strings.Repeat("d", 64), "sha256:"+strings.Repeat("e", 64)
	if err := f.e.saveState(retentionFile, retention{key: {Images: map[string]string{c.Image: missing, missing: earlier}}}); err != nil {
		t.Fatal(err)
	}
	c.State.Status = "exited"
	unavailable := map[string]bool{missing: true}
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "image" && args[1] == "tag" && unavailable[args[2]] {
			return errors.New("image no longer local")
		}
		if args[0] == "image" && args[1] == "inspect" {
			if args[2] != "--format" {
				return json.NewEncoder(out).Encode([]map[string]string{{"ID": earlier}})
			}
			id := args[len(args)-1]
			if unavailable[id] {
				return errors.New("image no longer local")
			}
			if !imageIDPattern.MatchString(id) {
				id = f.prepared
			}
			_, err := fmt.Fprintln(out, id)
			return err
		}
		return f.run(ctx, dir, out, args...)
	}
	var status string
	afterUp(f, func() {
		c.ID, c.Image, c.State.Status = strings.TrimPrefix(f.prepared, "sha256:"), f.prepared, status
	})
	deploy := func(image, state string) error {
		f.prepared, status = image, state
		return f.e.Execute(t.Context(), Action{Kind: "container", Operation: "upgrade", ID: c.ID, Scope: "service"}, io.Discard)
	}
	// A successful retry on a new image has no link to the missing fallback.
	if err := deploy(retry, "running"); err != nil {
		t.Fatal(err)
	}
	if err := deploy(next, "exited"); err == nil || !strings.Contains(err.Error(), "deployment verification failed") {
		t.Fatalf("expected a failure during verification: %v", err)
	}
	f.e = &Engine{Root: f.e.Root, DataDir: f.e.DataDir, Run: f.e.Run}
	checkProtection := func() {
		t.Helper()
		records, err := f.e.retainedImages()
		if err != nil || records[key].Images[next] != retry || records[key].Images[retry] != "" ||
			!slices.Equal(records.inactive(nil, nil)[0].Images, []string{earlier, missing, retry}) {
			t.Fatalf("incorrect rollback mappings after restart: %v %v", records, err)
		}
		if err := f.e.Execute(t.Context(), Action{Kind: "image", Operation: "delete", ID: earlier, Confirmed: true}, io.Discard); err == nil {
			t.Error("single cleanup removed the earlier image")
		}
		if err := f.e.Execute(t.Context(), Action{Kind: "image", Operation: "delete-unused", ID: "unused", Confirmed: true}, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, call := range f.calls {
			if call[0] == "image" && call[1] == "rm" {
				t.Fatalf("cleanup reached Docker before recovery was verified: %v", call)
			}
		}
	}
	checkProtection()
	unavailable[retry] = true
	if err := deploy(next, "running"); err != nil {
		t.Fatal(err)
	}
	checkProtection()
	delete(unavailable, retry)
	if err := deploy(next, "running"); err != nil {
		t.Fatal(err)
	}
	records, err := f.e.retainedImages()
	if err != nil || records[key].Images[next] != retry || !slices.Equal(records.inactive(nil, nil)[0].Images, []string{retry}) {
		t.Fatalf("expected only the verified fallback: %v %v", records, err)
	}
}

func TestRetentionRejectsInvalidTemporaryProtection(t *testing.T) {
	f := newFixture(t)
	record := retainedService{Images: map[string]string{f.containers[0].Image: "sha256:" + testID}, UntilVerified: []string{"example:latest"}}
	if err := f.e.saveState(retentionFile, retention{testID: record}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.retainedImages(); err == nil {
		t.Fatal("accepted a mutable tag as a protected image ID")
	}
}

func TestRetentionRepeatedPartialRollout(t *testing.T) {
	f := newFixture(t)
	c := f.containers[0]
	target, err := f.e.composeTarget(c)
	if err != nil {
		t.Fatal(err)
	}
	key := target.serviceKey("web")
	good := c.Image
	failed, partial, next := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64), "sha256:"+strings.Repeat("e", 64)
	prepare := func(image string) {
		t.Helper()
		if _, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": image}, map[string]bool{good: true, failed: true, partial: true}); err != nil {
			t.Fatal(err)
		}
	}
	prepare(failed)
	f.containers[0].Image, f.containers[0].State.Status = failed, "exited"
	prepare(partial)
	c.Image, c.ID = partial, strings.Repeat("f", 64)
	f.containers = append(f.containers, c)
	prepare(next)
	restarted := &Engine{DataDir: f.e.DataDir, Run: inspectLocalImages(good)}
	records, err := restarted.retainedImages()
	pairs := records[key].Images
	if err != nil || pairs[next] != good || pairs[failed] != good || pairs[partial] != good {
		t.Fatalf("lost shared fallback before up: %v %v", records, err)
	}
	// Another failure can leave an original replica alongside two failed builds.
	c.Image, c.ID = good, strings.Repeat("9", 64)
	f.containers = append(f.containers, c)
	next = "sha256:" + strings.Repeat("8", 64)
	prepare(next)
	records, err = restarted.retainedImages()
	if err != nil || records[key].Images[next] != good {
		t.Fatalf("lost fallback with an original replica: %v %v", records, err)
	}
	if err := restarted.finishRetention(t.Context(), target, map[string]string{"web": next}, records, map[string]bool{good: true}); err != nil {
		t.Fatal(err)
	}
	records, err = restarted.retainedImages()
	if err != nil || len(records[key].Images) != 1 || records[key].Images[next] != good {
		t.Fatalf("incorrect fallback after verification: %v %v", records, err)
	}
}

func TestIdentifyRetiredService(t *testing.T) {
	f := newFixture(t)
	c := &f.containers[0]
	target, err := f.e.composeTarget(*c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.retainBeforeDeploy(target, f.containers, map[string]string{"web": "sha256:" + strings.Repeat("c", 64)}, map[string]bool{c.Image: true}); err != nil {
		t.Fatal(err)
	}
	c.Config.Labels[FilesLabel] = filepath.Join(f.e.Root, "unmounted.yml")
	c.Config.Labels[ProjectLabel] = "unrelated"
	inv, err := f.e.Inventory(t.Context())
	if err != nil || len(inv.InactiveRetention) != 1 || inv.InactiveRetention[0].Name != "web/web" {
		t.Fatalf("cannot identify the retired service: %+v %v", inv.InactiveRetention, err)
	}
	c.Config.Labels[ProjectLabel] = "web"
	if f.e.Execute(t.Context(), Action{Kind: "retention", Operation: "release", ID: inv.InactiveRetention[0].ID, Confirmed: true}, io.Discard) == nil {
		t.Fatal("released protection for a temporarily unmounted project")
	}
	// The same service returned with a different, accessible Compose file.
	file := filepath.Join(f.e.Root, "new.yml")
	if err := os.WriteFile(file, []byte("services: {web: {image: web:latest}}"), 0600); err != nil {
		t.Fatal(err)
	}
	c.Config.Labels[FilesLabel] = file
	c.State.Status = "exited"
	current, err := f.e.Inventory(t.Context())
	if err != nil || len(current.InactiveRetention) != 0 {
		t.Errorf("stopped service mistaken for a retired service: %+v %v", current.InactiveRetention, err)
	}
	if f.e.Execute(t.Context(), Action{Kind: "retention", Operation: "release", ID: inv.InactiveRetention[0].ID, Confirmed: true}, io.Discard) == nil {
		t.Fatal("stale confirmation released protection after the service returned")
	}
}

func TestReleaseInactiveRetention(t *testing.T) {
	f := newFixture(t)
	c := f.containers[0]
	target, err := f.e.composeTarget(c)
	if err != nil {
		t.Fatal(err)
	}
	active, retired := target.serviceKey("web"), target.serviceKey("removed")
	previous := "sha256:" + strings.Repeat("d", 64)
	records := map[string]map[string]string{active: {c.Image: previous}, retired: {c.Image: previous}}
	if err := f.e.saveState(retentionFile, records); err != nil {
		t.Fatal(err)
	}
	inv, err := f.e.Inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.InactiveRetention) != 1 || !slices.Equal(inv.InactiveRetention[0].Images, []string{previous}) {
		t.Fatalf("missing release selection: %+v", inv.InactiveRetention)
	}
	a := Action{Kind: "retention", Operation: "release", ID: inv.InactiveRetention[0].ID}
	if f.e.Execute(t.Context(), a, io.Discard) == nil {
		t.Fatal("released without confirmation")
	}
	a.Confirmed = true
	c.Config.Labels[ServiceLabel] = "removed"
	if f.e.Execute(t.Context(), a, io.Discard) == nil {
		t.Fatal("released after service returned")
	}
	c.Config.Labels[ServiceLabel] = "web"
	file := c.Config.Labels[FilesLabel]
	c.Config.Labels[FilesLabel] = filepath.Join(f.e.Root, "unmounted.yml")
	if f.e.Execute(t.Context(), a, io.Discard) == nil {
		t.Fatal("released despite unresolved Compose identity")
	}
	c.Config.Labels[FilesLabel] = file
	records[retired][c.Image] = "sha256:" + strings.Repeat("e", 64)
	if err := f.e.saveState(retentionFile, records); err != nil {
		t.Fatal(err)
	}
	if f.e.Execute(t.Context(), a, io.Discard) == nil {
		t.Fatal("released a changed record")
	}
	records[retired][c.Image] = previous
	if err := f.e.saveState(retentionFile, records); err != nil {
		t.Fatal(err)
	}
	if err := f.e.Execute(t.Context(), a, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, err := f.e.retainedImages()
	if err != nil || len(got) != 1 || got[active].Images[c.Image] != previous {
		t.Fatalf("wrong protection removed: %v %v", got, err)
	}
	for _, args := range f.calls {
		if slices.Contains(args, "rm") {
			t.Fatalf("release deleted a Docker resource: %v", args)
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

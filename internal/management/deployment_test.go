package management

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func afterUp(f *fixture, change func()) {
	run := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		err := run(ctx, dir, out, args...)
		if err == nil && args[0] == "compose" && slices.Contains(args, "up") {
			change()
		}
		return err
	}
}

func TestDeploymentVerifiesEveryReplica(t *testing.T) {
	for _, issue := range []string{"missing", "extra", "wrong image", "exited", "unhealthy", "missing health", "old replica"} {
		t.Run(issue, func(t *testing.T) {
			f := newFixture(t)
			second := f.containers[0]
			second.ID = strings.Repeat("c", 64)
			f.containers = append(f.containers, second)
			op := "upgrade"
			if issue == "old replica" {
				op = "recreate"
			}
			afterUp(f, func() {
				c := &f.containers[1]
				switch issue {
				case "missing":
					f.containers = f.containers[:1]
				case "extra":
					second.ID = strings.Repeat("d", 64)
					f.containers = append(f.containers, second)
				case "wrong image":
					c.Image = "sha256:" + strings.Repeat("e", 64)
				case "exited":
					c.State.Status = "exited"
				case "unhealthy":
					c.State.Health = &struct{ Status string }{"unhealthy"}
				case "missing health":
					c.Config.Healthcheck = &struct{ Test []string }{[]string{"CMD", "true"}}
				case "old replica":
					c.ID = second.ID
				}
			})
			err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: op, ID: testID, Scope: "service"}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "verification") {
				t.Fatalf("unverified deployment: %v", err)
			}
		})
	}
}

func TestDeploymentWaitsForHealthWithinJobDeadline(t *testing.T) {
	f := newFixture(t)
	f.buildable = map[string]bool{"web": true}
	afterUp(f, func() { f.containers[0].State.Health = &struct{ Status string }{"starting"} })
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	err := f.e.Execute(ctx, Action{Kind: "container", Operation: "build", ID: testID, Scope: "service"}, &out)
	if err == nil || ctx.Err() == nil || !strings.Contains(out.String(), "Verifying") {
		t.Fatalf("starting treated as ready or deadline lost: %v, %s", err, out.String())
	}
}

func TestDeploymentRechecksReplicasAfterPreparation(t *testing.T) {
	for _, issue := range []string{"replacement", "extra", "removed", "protected"} {
		t.Run(issue, func(t *testing.T) {
			f := newFixture(t)
			f.buildable = map[string]bool{"web": true}
			run := f.e.Run
			prepared, deployed := false, false
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "compose" && slices.Contains(args, "up") {
					deployed = true
				}
				err := run(ctx, dir, out, args...)
				if args[0] == "image" && args[1] == "inspect" {
					prepared = true
					switch issue {
					case "replacement":
						f.containers[0].ID = strings.Repeat("c", 64)
					case "extra":
						extra := f.containers[0]
						extra.ID = strings.Repeat("c", 64)
						f.containers = append(f.containers, extra)
					case "removed":
						f.containers = nil
					case "protected":
						f.containers[0].Config.Labels[RoleLabel] = "agent"
					}
				}
				return err
			}
			err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Scope: "service", Operation: "build"}, io.Discard)
			if !prepared || deployed || err == nil {
				t.Fatalf("changed selection reached Compose up: %t, %v", deployed, err)
			}
		})
	}
}

func TestDeploymentRejectsScaleChangeDuringPull(t *testing.T) {
	f := newFixture(t)
	pulled, deployed := false, false
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "compose" {
			if i := slices.Index(args, "--output"); pulled && i >= 0 {
				return os.WriteFile(args[i+1], []byte(`{"services":{"web":{"image":"example:latest","deploy":{"replicas":0}}}}`), 0600)
			}
			pulled = pulled || slices.Contains(args, "pull")
			deployed = deployed || slices.Contains(args, "up")
		}
		return f.run(ctx, dir, out, args...)
	}
	err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Scope: "service", Operation: "upgrade"}, io.Discard)
	if !pulled || deployed || err == nil {
		t.Fatalf("changed Compose scale reached up: pulled=%v deployed=%v err=%v", pulled, deployed, err)
	}
}

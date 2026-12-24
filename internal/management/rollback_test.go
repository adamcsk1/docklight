package management

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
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
			if err := f.e.saveState(retentionFile, retention{key: {current: previous}}); err != nil {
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
			if err != nil || (records[key] == nil) != (scenario == "confirmed") {
				t.Fatalf("unexpected retention: %v %v", records, err)
			}
		})
	}
}

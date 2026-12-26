package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
			deployed = deployed || slices.Contains(args, "up")
		}
		pulled = pulled || slices.Contains(args, "pull")
		return f.run(ctx, dir, out, args...)
	}
	err := f.e.Execute(t.Context(), Action{Kind: "container", ID: testID, Scope: "service", Operation: "upgrade"}, io.Discard)
	if !pulled || deployed || err == nil {
		t.Fatalf("changed Compose scale reached up: pulled=%v deployed=%v err=%v", pulled, deployed, err)
	}
}

func TestDeploymentPinsPreparedImageWhenTagMoves(t *testing.T) {
	for _, op := range []string{"upgrade", "build"} {
		t.Run(op, func(t *testing.T) {
			f := newFixture(t)
			f.buildable = map[string]bool{"web": op == "build"}
			prepared, moved := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
			f.prepared = prepared
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" && args[1] == "inspect" && args[2] == "--format" {
					_, err := fmt.Fprintln(out, prepared)
					return err
				}
				return f.run(ctx, dir, out, args...)
			}
			afterUp(f, func() {
				// A second build moved the mutable tag after inspection, before Compose up.
				c := &f.containers[0]
				c.Image = moved
				if id := f.override["services"]["web"]["image"]; id == prepared {
					c.Image = prepared
				}
			})
			if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: op, ID: testID, Scope: "service"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if f.containers[0].Image != prepared {
				t.Fatal("deployed the moved tag")
			}
		})
	}
}

func TestDeploymentTagMovesBeforeInspection(t *testing.T) {
	for _, operation := range []string{"upgrade", "build"} {
		t.Run(operation, func(t *testing.T) {
			f := newFixture(t)
			f.buildable = map[string]bool{"web": operation == "build"}
			ref := f.containers[0].Config.Image
			prepared, moved := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64)
			f.prepared = prepared
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" && args[1] == "inspect" {
					// The configured tag already points at an unrelated image.
					id := moved
					if name := args[len(args)-1]; name == prepared || name == ref+"@"+prepared {
						id = prepared
					}
					_, err := fmt.Fprintln(out, id)
					return err
				}
				return f.run(ctx, dir, out, args...)
			}
			afterUp(f, func() {
				f.containers[0].Image = f.override["services"]["web"]["image"].(string)
			})
			if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: operation, ID: testID, Scope: "service"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if f.containers[0].Image != prepared {
				t.Fatal("deployed the replacement tag instead of the preparation result")
			}
		})
	}
}

func TestDeploymentPinsScaleAgainstLateComposeEdits(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		want           int
	}{
		{"implicit", "", 1},
		{"scale", `,"scale":2`, 2},
		{"deploy", `,"deploy":{"replicas":3}`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if i := slices.Index(args, "--output"); i >= 0 {
					return os.WriteFile(args[i+1], []byte(`{"services":{"web":{"image":"example:latest"`+tc.settings+`}}}`), 0600)
				}
				if slices.Contains(args, "up") {
					// The file now says zero; only an explicit CLI override preserves the selection.
					i := slices.Index(args, "--scale")
					if i < 0 || args[i+1] != fmt.Sprintf("web=%d", tc.want) {
						f.containers = nil
					} else {
						f.containers = slices.Repeat(f.containers, tc.want)
					}
				}
				return f.run(ctx, dir, out, args...)
			}
			if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "recreate", ID: testID, Scope: "service"}, io.Discard); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeploymentRejectsUnboundResults(t *testing.T) {
	for _, issue := range []string{"missing digest", "two digests", "wrong pin", "missing build result", "wrong local ID"} {
		t.Run(issue, func(t *testing.T) {
			f := newFixture(t)
			operation := "upgrade"
			switch issue {
			case "missing build result", "wrong local ID":
				f.buildable = map[string]bool{"web": true}
				operation = "build"
				f.prepared = "sha256:" + strings.Repeat("c", 64)
			case "wrong pin":
				f.containers[0].Config.Image += "@sha256:" + strings.Repeat("d", 64)
			}
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if args[0] == "image" && args[1] == "pull" {
					if issue == "missing digest" {
						return nil
					}
					if issue == "two digests" {
						fmt.Fprintln(out, "Digest:", f.prepared)
					}
				}
				if i := slices.Index(args, "--metadata-file"); i >= 0 && issue == "missing build result" {
					return os.WriteFile(args[i+1], []byte(`{"other":{}}`), 0600)
				}
				if slices.Contains(args, "up") {
					t.Fatal("unverified image reached Compose up")
				}
				return f.run(ctx, dir, out, args...)
			}
			if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: operation, ID: testID, Scope: "service"}, io.Discard); err == nil {
				t.Fatal("accepted unverified image")
			}
		})
	}
}

func TestBuildMatchesServiceLabelsAndClassicStoreIDs(t *testing.T) {
	f := newFixture(t)
	c := &f.containers[0]
	c.Config.Labels[ServiceLabel] = "api.web"
	f.buildable = map[string]bool{"api.web": true}
	manifest := "sha256:" + strings.Repeat("c", 64)
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if slices.Contains(args, "--print") {
			_, err := io.WriteString(out, `{"target":{"api_web":{"labels":{"com.docker.compose.service":"api.web"},"tags":["example:latest"],"args":{"PRIVATE":"private-value"}}}}`)
			return err
		}
		if i := slices.Index(args, "--metadata-file"); i >= 0 {
			data := fmt.Appendf(nil, `{"api_web":{"containerimage.digest":%q,"containerimage.config.digest":%q}}`, manifest, c.Image)
			return os.WriteFile(args[i+1], data, 0600)
		}
		if args[0] == "image" && args[1] == "inspect" && args[len(args)-1] == manifest {
			return fmt.Errorf("manifest is not a local ID")
		}
		return f.run(ctx, dir, out, args...)
	}
	var log bytes.Buffer
	if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "build", ID: testID, Scope: "service"}, &log); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "private-value") || f.override["services"]["api.web"]["image"] != c.Image {
		t.Fatal("leaked the build plan or selected the wrong image")
	}
}

func TestDeploymentUsesSelectedProfile(t *testing.T) {
	f := newFixture(t)
	f.containers[0].Config.Labels[ProjectLabel] = "app"
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if i := slices.Index(args, "--output"); i >= 0 && !slices.Contains(args, "web") && !slices.Contains(args, "*") {
			return os.WriteFile(args[i+1], []byte(`{"services":{"api":{"image":"api:1"}}}`), 0600)
		}
		return f.run(ctx, dir, out, args...)
	}
	f.buildable = map[string]bool{"web": true}
	inv, err := f.e.Inventory(t.Context())
	if err != nil || !inv.Containers[0].Buildable {
		t.Errorf("profile service missing from inventory: %v", err)
	}
	if err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "recreate", Scope: "service", ID: testID}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestImplicitBuildImageUsesComposeName(t *testing.T) {
	for _, name := range []string{"web_web", "web-web", "missing"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.containers[0].Config.Image = name
			up := false
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if slices.Contains(args, "--images") {
					_, err := fmt.Fprintln(out, "dependency:latest\n"+name)
					return err
				}
				if i := slices.Index(args, "--output"); i >= 0 {
					return os.WriteFile(args[i+1], []byte(`{"services":{"web":{"build":{"context":"."}}}}`), 0600)
				}
				up = up || slices.Contains(args, "up")
				return f.run(ctx, dir, out, args...)
			}
			for _, operation := range []string{"build", "recreate"} {
				up = false
				err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: operation, Scope: "service", ID: testID}, io.Discard)
				if (err != nil) != (name == "missing") || up != (name != "missing") {
					t.Fatalf("%s: up=%v err=%v", operation, up, err)
				}
				if !up {
					continue
				}
				labels := f.override["services"]["web"]["labels"].(map[string]any)
				if labels[composeImageLabel] != name || labels["io.docklight.updates"] != "false" {
					t.Fatalf("%s lost the local build's name or registry exclusion", operation)
				}
			}
		})
	}
}

func TestDeploymentChecksPlatform(t *testing.T) {
	for _, scenario := range []string{"changed during pull", "wrong manifest", "wrong variant", "wrong digest", "missing descriptor", "matching", "classic", "alias"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			pulled, deployed := false, false
			manifest := "sha256:" + strings.Repeat("a", 64)
			requested := "linux/arm/v7"
			if scenario == "alias" {
				requested = "linux/x86_64"
			}
			f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
				if i := slices.Index(args, "--platform"); i >= 0 {
					if deployed || args[i+1] != requested || args[len(args)-1] != f.containers[0].Image {
						t.Fatalf("expected immutable image and requested platform before up: %v", args)
					}
					id, platform := manifest, "linux/arm/v7"
					if scenario == "classic" {
						id = f.containers[0].Image
					} else if scenario == "alias" {
						platform = "linux/amd64"
					}
					_, err := fmt.Fprintln(out, id, platform)
					return err
				}
				if i := slices.Index(args, "--output"); i >= 0 {
					platform := requested
					if pulled && scenario == "changed during pull" {
						platform = "linux/arm64"
					}
					return os.WriteFile(args[i+1], fmt.Appendf(nil, `{"services":{"web":{"image":"example:latest","platform":%q}}}`, platform), 0600)
				}
				pulled = pulled || slices.Contains(args, "pull")
				if slices.Contains(args, "up") {
					deployed = true
					var d imageDescriptor
					if err := json.Unmarshal([]byte(`{"platform":{"os":"linux","architecture":"arm","variant":"v7"}}`), &d); err != nil {
						t.Fatal(err)
					}
					d.Digest = manifest
					if scenario == "alias" {
						d.Platform.Architecture, d.Platform.Variant = "amd64", ""
					} else if scenario == "wrong manifest" {
						d.Platform.Architecture, d.Platform.Variant = "arm64", "v8"
					} else if scenario == "wrong variant" {
						d.Platform.Variant = "v6"
					} else if scenario == "wrong digest" {
						d.Digest = "sha256:" + strings.Repeat("c", 64)
					}
					if scenario != "missing descriptor" && scenario != "classic" {
						f.containers[0].ImageManifestDescriptor = &d
					}
				}
				return f.run(ctx, dir, out, args...)
			}
			err := f.e.Execute(t.Context(), Action{Kind: "container", Operation: "upgrade", ID: testID, Scope: "service"}, io.Discard)
			if !pulled || deployed != (scenario != "changed during pull") || (err == nil) != (scenario == "matching" || scenario == "classic" || scenario == "alias") {
				t.Fatalf("pull=%v up=%v err=%v", pulled, deployed, err)
			}
		})
	}
}

package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"
)

// ValidateAction checks the fixed API's action shape, not current Docker state.
func ValidateAction(a Action) error {
	if a.ID == "" || len(a.ID) > 256 || strings.ContainsAny(a.ID, "\x00\r\n") {
		return errors.New("invalid target")
	}
	if a.Scope != "" && a.Scope != "service" && a.Scope != "stack" {
		return errors.New("invalid scope")
	}
	if a.Operation != "rollback" && a.RollbackSelection != "" {
		return errors.New("unexpected rollback selection")
	}
	switch a.Kind {
	case "container":
		switch a.Operation {
		case "start", "stop", "restart", "delete", "update":
		case "rollback":
			if a.Scope != "service" || !a.Confirmed || !imageIDPattern.MatchString("sha256:"+a.RollbackSelection) {
				return errors.New("rollback requires a confirmed service and retained image selection")
			}
		case "recreate", "upgrade", "build":
			// Compose always redeploys every replica of a selected service.
			if a.Scope == "" {
				return errors.New("Compose recreation requires service or stack scope")
			}
		default:
			return errors.New("unknown operation")
		}
	case "retention":
		if a.Operation != "release" || a.Scope != "" || !a.Confirmed || !imageIDPattern.MatchString("sha256:"+a.ID) {
			return errors.New("release requires a confirmed recovery record")
		}
	case "image", "volume", "network":
		if (a.Operation != "delete" && a.Operation != "delete-unused") || a.Scope != "" || (a.Operation == "delete-unused" && a.ID != "unused") {
			return errors.New("invalid resource operation")
		}
	default:
		return errors.New("unknown resource kind")
	}
	if (a.Operation == "delete" || a.Operation == "delete-unused" || a.Operation == "update") && !a.Confirmed {
		return errors.New("explicit confirmation required")
	}
	return nil
}

func (e *Engine) Execute(ctx context.Context, a Action, out io.Writer) error {
	if err := ValidateAction(a); err != nil {
		return err
	}
	if a.Kind == "retention" {
		return e.releaseRetention(ctx, a.ID, out)
	}
	if a.Kind != "container" {
		if a.Operation == "delete-unused" {
			return e.deleteUnused(ctx, a, out)
		}
		return e.deleteResource(ctx, a, out)
	}
	containers, err := e.containers(ctx)
	if err != nil {
		return err
	}
	var target *inspectContainer
	for i := range containers {
		if containers[i].ID == a.ID {
			target = &containers[i]
			break
		}
	}
	if target == nil {
		return errors.New("container no longer exists")
	}
	if a.Operation == "update" {
		return errors.New("use dedicated update helper")
	}
	var selected []inspectContainer
	for _, c := range containers {
		match := c.ID == target.ID
		if a.Scope != "" {
			if target.Config.Labels[ProjectLabel] == "" {
				return errors.New("standalone containers have no Compose scope")
			}
			match = c.Config.Labels[ProjectLabel] == target.Config.Labels[ProjectLabel]
			if a.Scope == "service" {
				match = match && c.Config.Labels[ServiceLabel] == target.Config.Labels[ServiceLabel]
			}
		}
		if match {
			if protected(c) {
				return errors.New("management containers require dedicated update action")
			}
			// Compose run tasks share the service labels but are not replicas.
			if a.Operation == "restart" && a.Scope != "" && (c.Config.Labels[ServiceLabel] == "" || c.oneOff()) {
				if c.ID == a.ID {
					return errors.New("select This container to restart a container that is not a service replica")
				}
				fmt.Fprintf(out, "Skipped %s: not a service replica\n", c.ID)
				continue
			}
			if a.Operation == "restart" && c.State.Status == "running" {
				// A failed start can remove an --rm container and its anonymous volumes.
				if c.HostConfig.AutoRemove {
					return fmt.Errorf("cannot restart %s: Docker auto-removal (--rm) is enabled", c.ID)
				}
				if c.Config.StopTimeout < 0 {
					return fmt.Errorf("cannot restart %s: Docker could wait indefinitely for shutdown (--stop-timeout=%d)", c.ID, c.Config.StopTimeout)
				}
			}
			if a.Operation == "delete" && c.State.Status != "exited" && c.State.Status != "created" && c.State.Status != "dead" {
				return errors.New("stop containers before deletion")
			}
			selected = append(selected, c)
		}
	}
	switch a.Operation {
	case "restart":
		return e.restart(ctx, selected, out)
	case "start", "stop", "delete":
		op := a.Operation
		if op == "delete" {
			op = "rm"
		}
		args := []string{"container", op}
		for _, c := range selected {
			args = append(args, c.ID)
		}
		return e.Run(ctx, "", out, args...)
	case "recreate", "upgrade", "build", "rollback":
		t, err := e.composeTarget(*target)
		if err != nil {
			return err
		}
		images := map[string]string{}
		replicas := map[string]int{}
		replaced := map[string]bool{}
		for _, c := range selected {
			if c.oneOff() {
				if c.ID == a.ID {
					return errors.New("select a service replica instead of a Compose one-off")
				}
				continue
			}
			other, err := e.composeTarget(c)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(t, other) {
				return errors.New("inconsistent Compose configuration within project")
			}
			service := c.Config.Labels[ServiceLabel]
			if previous := images[service]; (a.Operation == "recreate" || a.Operation == "rollback") && previous != "" && previous != c.Image {
				return errors.New("replicas use different images; cannot preserve exact image")
			}
			images[service] = c.Image
			replicas[service]++
			if a.Operation == "recreate" || a.Operation == "rollback" {
				replaced[c.ID] = true
			}
		}
		var services []string
		for service := range images {
			services = append(services, service)
		}
		sort.Strings(services)
		args := t.args()
		config, err := e.deploymentConfig(ctx, t, services, a.Operation == "build")
		if err != nil {
			return err
		}
		up := []string{"up", "-d", "--no-deps", "--no-build", "--pull", "never"}
		var filtered []string
		for _, service := range services {
			definition, ok := config[service]
			if !ok {
				return fmt.Errorf("service %s missing from Compose configuration", service)
			}
			if (a.Operation == "upgrade" || a.Operation == "build") && (definition.Build != nil) != (a.Operation == "build") {
				delete(images, service)
				continue
			}
			if a.Operation == "rollback" {
				// An image rollback must not also apply a pending scale change.
				up = append(up, "--scale", fmt.Sprintf("%s=%d", service, replicas[service]))
			} else if definition.Scale != nil {
				replicas[service] = *definition.Scale
			} else if definition.Deploy.Replicas != nil {
				replicas[service] = *definition.Deploy.Replicas
			} else if replicas[service] > 1 {
				// Preserve services previously scaled from the command line.
				up = append(up, "--scale", fmt.Sprintf("%s=%d", service, replicas[service]))
			}
			if replicas[service] < 1 {
				return fmt.Errorf("cannot deploy %s with zero replicas", service)
			}
			filtered = append(filtered, service)
		}
		services = filtered
		if len(services) == 0 {
			return errors.New("no matching services: use Build for local images or Upgrade for registry images")
		}
		var retained retention
		var pinned map[string]bool
		if a.Operation == "upgrade" || a.Operation == "build" {
			pinned, err = e.pinImages(ctx, selected, images, out)
			if err != nil {
				return err
			}
			step := []string{"pull", "--ignore-buildable", "--policy", "always"}
			if a.Operation == "build" {
				step = []string{"build"}
			}
			fmt.Fprintf(out, "%s selected Compose services: %s\n", a.Operation, strings.Join(services, ", "))
			if err = e.Run(ctx, t.Dir, out, append(append([]string{}, args...), append(step, services...)...)...); err != nil {
				return err
			}
			// Compose reads the files again for up, potentially hours after build started.
			latest, err := e.deploymentConfig(ctx, t, services, a.Operation == "build")
			if err != nil {
				return err
			}
			for _, service := range services {
				if definition, ok := latest[service]; !ok || !reflect.DeepEqual(definition, config[service]) {
					return fmt.Errorf("%s: Compose image, platform, build or scale changed; refresh and retry", service)
				}
				id, err := e.localImageID(ctx, config[service].Image)
				if err != nil {
					return fmt.Errorf("cannot identify prepared image for %s: %w", service, err)
				}
				images[service] = id
			}
		} else if a.Operation == "rollback" {
			retained, err = e.retainedImages()
			if err != nil {
				return err
			}
			service := services[0]
			ids := make([]string, 0, len(replaced))
			for id := range replaced {
				ids = append(ids, id)
			}
			rollback := retained.target(t, service, images[service], ids)
			if rollback == nil || rollback.Selection != a.RollbackSelection {
				return errors.New("rollback selection changed; refresh and confirm again")
			}
			if id, err := e.localImageID(ctx, rollback.ImageID); err != nil || id != rollback.ImageID {
				return errors.New("retained image no longer available")
			}
			fmt.Fprintf(out, "Restoring %s to %s\n", service, rollback.ImageID)
			images[service] = rollback.ImageID
		}
		// A tag can move between inspection and up. Keep it only for update checks.
		override := map[string]map[string]any{}
		for s, id := range images {
			override[s] = map[string]any{
				"image": id, "pull_policy": "never",
				"labels": map[string]string{composeImageLabel: config[s].Image},
			}
		}
		f, err := os.CreateTemp(e.DataDir, "recreate-*.json")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if err := json.NewEncoder(f).Encode(map[string]any{"services": override}); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		args = append(args, "-f", f.Name())
		if a.Operation == "recreate" || a.Operation == "rollback" {
			up = append(up, "--force-recreate")
		}
		for _, service := range services {
			definition := config[service]
			if definition.Platform == "" {
				continue
			}
			// Docker resolves aliases such as linux/x86_64 to the manifest's canonical platform.
			const format = `{{.Id}} {{.Os}}/{{.Architecture}}{{with index . "Variant"}}/{{.}}{{end}}`
			raw, err := e.capture(ctx, "image", "inspect", "--platform", definition.Platform, "--format", format, "--", images[service])
			fields := strings.Fields(raw)
			if err != nil || len(fields) != 2 || !imageIDPattern.MatchString(fields[0]) {
				return fmt.Errorf("%s: cannot identify local image for platform %s", service, definition.Platform)
			}
			definition.platformID, definition.Platform = fields[0], fields[1]
			config[service] = definition
		}
		if err := e.refreshDeployment(ctx, t, selected, images); err != nil {
			return err
		}
		up = append(up, services...)
		if a.Operation == "upgrade" || a.Operation == "build" {
			retained, err = e.retainBeforeDeploy(t, selected, images, pinned)
			if err != nil {
				return fmt.Errorf("cannot protect previous images: %w", err)
			}
		}
		if err := e.Run(ctx, t.Dir, out, append(args, up...)...); err != nil {
			return err
		}
		fmt.Fprintln(out, "Verifying Compose deployment...")
		if err := e.verifyDeployment(ctx, t, config, images, replicas, replaced, out); err != nil {
			return fmt.Errorf("deployment verification failed: %w", err)
		}
		if a.Operation == "rollback" {
			delete(retained, t.serviceKey(services[0]))
			return e.saveState(retentionFile, retained)
		}
		return e.finishRetention(t, images, retained)
	}
	return errors.New("unsupported action")
}

func (e *Engine) restart(ctx context.Context, selected []inspectContainer, out io.Writer) error {
	var failures []error
	attempted := false
	for _, c := range selected {
		// Docker processes a batch serially and starts stopped containers. Check each
		// original target after the previous restart, as close to dispatch as possible.
		state := c.State.Status
		if state == "running" {
			if err := ctx.Err(); err != nil {
				failures = append(failures, fmt.Errorf("restart stopped before %s: %w", c.ID, err))
				break
			}
			raw, err := e.capture(ctx, "container", "inspect", "--format", "{{.Id}} {{.Name}} {{.State.Status}}", c.ID)
			if err != nil {
				failures = append(failures, fmt.Errorf("cannot verify restart target %s: %w", c.ID, err))
				break
			}
			fields := strings.Fields(raw)
			if len(fields) != 3 || fields[0] != c.ID || fields[1] != c.Name {
				failures = append(failures, fmt.Errorf("restart target %s changed", c.ID))
				break
			}
			state = fields[2]
		}
		if state != "running" {
			fmt.Fprintf(out, "Skipped %s: %s\n", c.ID, state)
			continue
		}
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		attempted = true
		// Docker finishes an accepted restart even if the CLI disconnects. Keep the host locked until it returns.
		if err := e.Run(context.WithoutCancel(ctx), "", out, "container", "restart", c.ID); err != nil {
			failures = append(failures, fmt.Errorf("restart %s: %w", c.ID, err))
		}
	}
	if !attempted && len(failures) == 0 {
		return errors.New("no running containers to restart")
	}
	return errors.Join(failures...)
}

func (e *Engine) deleteResource(ctx context.Context, a Action, out io.Writer) error {
	r, err := e.resourceForDeletion(ctx, a)
	if err != nil {
		return err
	}
	if r == nil {
		return errors.New("resource is in use, protected or no longer exists")
	}
	return e.removeResource(ctx, *r, out)
}

func (e *Engine) removeResource(ctx context.Context, r Resource, out io.Writer) error {
	if r.Kind == "image" {
		// Once released, our extra reference must not turn a single-tag
		// image into a multi-tag deletion requiring --force.
		tag := retentionTag(r.ID)
		if names := strings.Split(r.Name, ", "); len(names) == 2 && (names[0] == tag || names[1] == tag) {
			if id, err := e.localImageID(ctx, tag); err != nil || id != r.ID {
				return errors.New("retention tag changed; refresh and retry")
			}
			if err := e.Run(ctx, "", out, "image", "rm", "--no-prune", tag); err != nil {
				return err
			}
		}
		// Docker otherwise also removes untagged parents, including retained images.
		return e.Run(ctx, "", out, "image", "rm", "--no-prune", r.ID)
	}
	return e.Run(ctx, "", out, r.Kind, "rm", r.ID)
}

func (e *Engine) resourceForDeletion(ctx context.Context, a Action) (*Resource, error) {
	// Include stopped-container references and recheck immediately before removal.
	containers, err := e.containers(ctx)
	if err != nil {
		return nil, err
	}
	inv, _, err := e.inventory(ctx, containers)
	if err != nil {
		return nil, err
	}
	for _, r := range inv.Resources {
		if r.Kind == a.Kind && r.ID == a.ID {
			if r.Protected || len(r.UsedBy) > 0 {
				return nil, nil
			}
			return &r, nil
		}
	}
	return nil, nil
}

func (e *Engine) deleteUnused(ctx context.Context, a Action, out io.Writer) error {
	containers, err := e.containers(ctx)
	if err != nil {
		return err
	}
	inv, _, err := e.inventory(ctx, containers)
	if err != nil {
		return err
	}
	if a.Kind == "image" && inv.RetentionError != "" {
		return errors.New(inv.RetentionError)
	}
	var candidates []Resource
	for _, r := range inv.Resources {
		if r.Kind == a.Kind && !r.Protected && len(r.UsedBy) == 0 {
			candidates = append(candidates, r)
		}
	}
	deleted, skipped, failed := 0, 0, 0
	defer func() {
		fmt.Fprintf(out, "Cleanup totals: %d deleted, %d skipped, %d failed, %d unprocessed.\n", deleted, skipped, failed, len(candidates)-deleted-skipped-failed)
	}()
	if len(candidates) == 0 {
		fmt.Fprintln(out, "Nothing to remove.")
		return nil
	}
	fmt.Fprintf(out, "Removing %d unused %s resources; newly appearing resources are excluded.\n", len(candidates), a.Kind)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := e.resourceForDeletion(ctx, Action{Kind: a.Kind, ID: candidate.ID})
		if err != nil {
			return fmt.Errorf("cannot verify %s %s; cleanup stopped: %w", a.Kind, candidate.ID, err)
		}
		if r == nil {
			skipped++
			fmt.Fprintf(out, "Skipped %s %s: in use, protected or no longer exists.\n", a.Kind, candidate.ID)
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Fprintf(out, "Removing %s %s (%s).\n", r.Kind, r.ID, r.Name)
		if err := e.removeResource(ctx, *r, out); err != nil {
			failed++
			fmt.Fprintf(out, "Failed %s %s: %v\n", r.Kind, r.ID, err)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		deleted++
		fmt.Fprintf(out, "Deleted %s %s.\n", r.Kind, r.ID)
	}
	if failed > 0 {
		return fmt.Errorf("cleanup incomplete: %d resource deletions failed", failed)
	}
	return nil
}

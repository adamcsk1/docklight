package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"time"
)

var imageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (e *Engine) localImageID(ctx context.Context, ref string) (string, error) {
	id, err := e.capture(ctx, "image", "inspect", "--format", "{{.Id}}", "--", ref)
	id = strings.TrimSpace(id)
	if err != nil || !imageIDPattern.MatchString(id) {
		return "", errors.New("local image ID unavailable")
	}
	return id, nil
}

// A build or pull can take minutes. Refresh the original replicas before up,
// rejecting any change in membership rather than redeploying a new selection.
func (e *Engine) refreshDeployment(ctx context.Context, target composeTarget, selected []inspectContainer, images map[string]string) error {
	pending := map[string]int{}
	for i, c := range selected {
		if _, ok := images[c.Config.Labels[ServiceLabel]]; ok && !c.oneOff() {
			pending[c.ID] = i
		}
	}
	current, err := e.containers(ctx, "--filter", "label="+ProjectLabel+"="+target.Project)
	if err != nil {
		return err
	}
	for _, c := range current {
		service := c.Config.Labels[ServiceLabel]
		if _, ok := images[service]; !ok || c.Config.Labels[ProjectLabel] != target.Project || c.oneOff() {
			continue
		}
		i, ok := pending[c.ID]
		if !ok || protected(c) || selected[i].Image != c.Image || selected[i].Config.Labels[ServiceLabel] != service {
			return fmt.Errorf("%s: deployment targets changed; refresh and retry", service)
		}
		selected[i] = c
		delete(pending, c.ID)
	}
	if len(pending) != 0 {
		return errors.New("deployment target disappeared; refresh and retry")
	}
	return ctx.Err()
}

// A containerd image ID can be shared by all platforms in an index.
func (c inspectContainer) matchesPlatform(service composeService) bool {
	want := service.Platform
	if want == "" {
		return true
	}
	d := c.ImageManifestDescriptor
	if d == nil {
		// Classic images have a single platform and no manifest descriptor.
		return c.Image == service.platformID
	}
	if d.Digest != service.platformID {
		return false
	}
	p := d.Platform
	if p == nil {
		return true // Docker already selected this exact manifest for --platform.
	}
	base := p.OS + "/" + p.Architecture
	if want == base {
		return true
	}
	variant := p.Variant
	if variant == "" {
		switch p.Architecture {
		case "amd64":
			variant = "v1"
		case "arm64":
			variant = "v8"
		}
	}
	return variant != "" && want == base+"/"+variant
}

func (e *Engine) verifyDeployment(ctx context.Context, target composeTarget, config map[string]composeService, images map[string]string, replicas map[string]int, replaced map[string]string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var previous map[string]string
	for {
		containers, err := e.containers(ctx, "--filter", "label="+ProjectLabel+"="+target.Project)
		if err != nil {
			return err
		}
		counts := map[string]int{}
		starts := map[string]string{}
		starting := false
		withoutProbe := 0
		for _, c := range containers {
			service := c.Config.Labels[ServiceLabel]
			if _, ok := images[service]; !ok || c.Config.Labels[ProjectLabel] != target.Project || c.oneOff() {
				continue
			}
			t, err := e.composeTarget(c)
			if _, old := replaced[c.ID]; err != nil || !reflect.DeepEqual(t, target) || protected(c) || old {
				return fmt.Errorf("%s: unexpected replica %s", service, c.ID)
			}
			if c.Image != images[service] {
				return fmt.Errorf("%s: unexpected image on %s", service, c.ID)
			}
			if !c.matchesPlatform(config[service]) {
				return fmt.Errorf("%s: unexpected or unavailable image platform on %s", service, c.ID)
			}
			if c.State.Status != "running" {
				return fmt.Errorf("%s: %s is %s", service, c.ID, c.State.Status)
			}
			switch health := c.diagnostics().Health; health {
			case "starting":
				starting = true
			case "healthy":
			case "none":
				withoutProbe++
			default:
				return fmt.Errorf("%s: %s is unhealthy or health unavailable", service, c.ID)
			}
			counts[service]++
			starts[c.ID] = c.State.StartedAt
		}
		for service := range images {
			if counts[service] != replicas[service] {
				return fmt.Errorf("%s: found %d replicas, expected %d", service, counts[service], replicas[service])
			}
		}
		if previous != nil && !reflect.DeepEqual(starts, previous) {
			return errors.New("replica replaced or restarted during verification")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !starting && (previous != nil || withoutProbe == 0) {
			fmt.Fprintf(out, "Verified %d running replicas and image IDs (%d without a health check).\n", len(starts), withoutProbe)
			return nil
		}
		previous = starts
		delay := 500 * time.Millisecond
		if starting {
			delay = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

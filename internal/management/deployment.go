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

func (e *Engine) verifyDeployment(ctx context.Context, target composeTarget, images map[string]string, replicas map[string]int, replaced map[string]bool, out io.Writer) error {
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
			if err != nil || !reflect.DeepEqual(t, target) || protected(c) || replaced[c.ID] {
				return fmt.Errorf("%s: unexpected replica %s", service, c.ID)
			}
			if c.Image != images[service] {
				return fmt.Errorf("%s: unexpected image on %s", service, c.ID)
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

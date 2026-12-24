package management

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const retentionFile = "retained-images.json"

func retentionTag(id string) string {
	return "docklight-retained:" + strings.TrimPrefix(id, "sha256:")
}

// Containerd can drop the old image as soon as BuildKit moves its only tag.
// One local reference per image keeps it addressable without copying layers.
func (e *Engine) pinImages(ctx context.Context, selected []inspectContainer, images map[string]string) error {
	if _, err := e.retainedImages(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, c := range selected {
		if c.oneOff() || images[c.Config.Labels[ServiceLabel]] == "" || seen[c.Image] {
			continue
		}
		seen[c.Image] = true
		if !imageIDPattern.MatchString(c.Image) {
			return errors.New("invalid deployed image ID")
		}
		tag := retentionTag(c.Image)
		existing, err := e.capture(ctx, "image", "ls", "-q", "--no-trunc", tag)
		if err != nil {
			return err
		}
		switch strings.TrimSpace(existing) {
		case c.Image:
			continue
		case "":
			if err := e.Run(ctx, "", io.Discard, "image", "tag", c.Image, tag); err != nil {
				return fmt.Errorf("cannot retain local image %s: %w", c.Image, err)
			}
		default:
			return fmt.Errorf("another image already uses %s", tag)
		}
	}
	return nil
}

// Service identity -> deployed image -> previous working image. Keep the old
// mapping too until verification, since Compose can fail before replacing it.
type retention map[string]map[string]string

func (records retention) target(t composeTarget, service, current string, ids []string) *RollbackTarget {
	key := t.serviceKey(service)
	previous := records[key][current]
	if previous == "" {
		return nil
	}
	slices.Sort(ids)
	selection, _ := json.Marshal(append([]string{key, current, previous}, ids...))
	return &RollbackTarget{ImageID: previous, Selection: fmt.Sprintf("%x", sha256.Sum256(selection))}
}

func (e *Engine) addRollbackTargets(containers []inspectContainer, inv *Inventory, records retention) {
	local := map[string]bool{}
	for _, resource := range inv.Resources {
		if resource.Kind == "image" {
			local[resource.ID] = true
		}
	}
	groups := map[[2]string][]int{}
	for i, c := range inv.Containers {
		if c.Project != "" && c.Service != "" && !c.OneOff {
			key := [2]string{c.Project, c.Service}
			groups[key] = append(groups[key], i)
		}
	}
	for _, group := range groups {
		first := inv.Containers[group[0]]
		var ids []string
		for _, i := range group {
			c := inv.Containers[i]
			if c.Protected || !c.ComposeAvailable || c.BuildError != "" || c.ImageID != first.ImageID {
				break
			}
			ids = append(ids, c.ID)
		}
		if len(ids) != len(group) {
			continue
		}
		t, err := e.composeTarget(containers[group[0]])
		if err != nil {
			continue
		}
		if target := records.target(t, first.Service, first.ImageID, ids); target != nil && local[target.ImageID] {
			for _, i := range group {
				inv.Containers[i].Rollback = target
			}
		}
	}
}

func (e *Engine) retainedImages() (retention, error) {
	data, err := os.ReadFile(filepath.Join(e.DataDir, retentionFile))
	if errors.Is(err, os.ErrNotExist) {
		return retention{}, nil
	}
	var records retention
	if err != nil || json.Unmarshal(data, &records) != nil || records == nil {
		return nil, errors.New("cannot read image retention state")
	}
	for key, pairs := range records {
		if !imageIDPattern.MatchString("sha256:"+key) || len(pairs) == 0 || len(pairs) > 2 {
			return nil, errors.New("invalid image retention record")
		}
		for current, previous := range pairs {
			if !imageIDPattern.MatchString(current) || !imageIDPattern.MatchString(previous) || current == previous {
				return nil, errors.New("invalid retained image ID")
			}
		}
	}
	return records, nil
}

func (e *Engine) retainBeforeDeploy(t composeTarget, selected []inspectContainer, images map[string]string) (retention, error) {
	records, err := e.retainedImages()
	if err != nil {
		return nil, err
	}
	current := map[string]map[string]bool{}
	unsafe := map[string]bool{}
	for _, c := range selected {
		service := c.Config.Labels[ServiceLabel]
		if c.oneOff() || images[service] == "" {
			continue
		}
		health := c.diagnostics().Health
		if health != "none" && health != "healthy" {
			unsafe[service] = true
		}
		if current[service] == nil {
			current[service] = map[string]bool{}
		}
		current[service][c.Image] = true
	}
	changed := false
	for service, next := range images {
		key := t.serviceKey(service)
		deployed := current[service]
		var old string
		for id := range deployed {
			// A partial rollout can leave both sides of a recorded transition.
			if len(deployed) == 1 || deployed[records[key][id]] {
				if old != "" {
					old = "" // Ambiguous transition; keep existing recovery records.
					break
				}
				old = id
			}
		}
		if old == "" || old == next {
			continue
		}
		previous := records[key][old]
		candidate := old
		if unsafe[service] || len(deployed) > 1 {
			candidate = previous
		}
		if candidate == "" || candidate == next {
			continue
		}
		if !imageIDPattern.MatchString(candidate) {
			return nil, errors.New("cannot retain invalid image ID")
		}
		records[key] = map[string]string{next: candidate}
		if previous != "" {
			records[key][old] = previous
		}
		changed = true
	}
	if changed {
		if err := e.saveState(retentionFile, records); err != nil {
			return nil, err
		}
	}
	return records, nil
}

func (e *Engine) finishRetention(t composeTarget, images map[string]string, records retention) error {
	changed := false
	for service, next := range images {
		key := t.serviceKey(service)
		if pairs := records[key]; len(pairs) > 1 {
			if previous := pairs[next]; previous != "" {
				records[key] = map[string]string{next: previous}
				changed = true
			}
		}
	}
	if changed {
		return e.saveState(retentionFile, records)
	}
	return nil
}

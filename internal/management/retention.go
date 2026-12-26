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
	"reflect"
	"slices"
	"sort"
	"strings"
)

const retentionFile = "retained-images.json"

func retentionTag(id string) string {
	return "docklight-retained:" + strings.TrimPrefix(id, "sha256:")
}

// Containerd can drop the old image as soon as BuildKit moves its only tag.
// One local reference per image keeps it addressable without copying layers.
func (e *Engine) pinImages(ctx context.Context, t composeTarget, selected []inspectContainer, images map[string]string, out io.Writer) (map[string]bool, error) {
	records, err := e.retainedImages()
	if err != nil {
		return nil, err
	}
	pinned := map[string]bool{}
	for _, c := range selected {
		if _, seen := pinned[c.Image]; seen || c.oneOff() || images[c.Config.Labels[ServiceLabel]] == "" {
			continue
		}
		if !imageIDPattern.MatchString(c.Image) {
			return nil, errors.New("invalid deployed image ID")
		}
		tag := retentionTag(c.Image)
		existing, err := e.capture(ctx, "image", "ls", "-q", "--no-trunc", tag)
		if err != nil {
			return nil, err
		}
		switch strings.TrimSpace(existing) {
		case c.Image:
		case "":
			if err := e.Run(ctx, "", io.Discard, "image", "tag", c.Image, tag); err != nil {
				// An external build can already have removed the running image.
				ids, listErr := e.capture(ctx, "image", "ls", "-aq", "--no-trunc")
				if listErr != nil || slices.Contains(strings.Fields(ids), c.Image) {
					return nil, fmt.Errorf("cannot retain local image %s: %w", c.Image, err)
				}
				fmt.Fprintf(out, "Cannot retain %s: deployed image is no longer in the local image store.\n", c.Image)
				pinned[c.Image] = false
				continue
			}
		default:
			return nil, fmt.Errorf("another image already uses %s", tag)
		}
		pinned[c.Image] = true
	}
	// Once the last replica moves on, recheck its image before dropping its own fallback.
	for service := range images {
		pairs := records[t.serviceKey(service)].Images
		for _, id := range pairs {
			if _, checked := pinned[id]; !checked && pairs[id] != "" {
				local, err := e.localImageID(ctx, id)
				pinned[id] = err == nil && local == id
			}
		}
	}
	return pinned, nil
}

type retention map[string]retainedService

type retainedService struct {
	Name   string            `json:",omitempty"` // Also guards release if the Compose paths change.
	Images map[string]string // Deployed image -> previous working image.
}

func (records retention) inactive(containers []inspectContainer, targets []composeTarget) []InactiveRetention {
	if len(records) == 0 {
		return nil
	}
	active := map[string]bool{}
	unresolved := map[string]bool{}
	for i, c := range containers {
		if c.oneOff() || c.Config.Labels[ProjectLabel] == "" {
			continue
		}
		if targets[i].Project == "" {
			// A missing mount is not evidence that the service was removed.
			unresolved[c.Config.Labels[ProjectLabel]] = true
			continue
		}
		service := c.Config.Labels[ServiceLabel]
		active[targets[i].serviceKey(service)] = true
		active[targets[i].Project+"/"+service] = true
	}
	var result []InactiveRetention
	for key, record := range records {
		project, _, _ := strings.Cut(record.Name, "/")
		if active[key] || active[record.Name] || unresolved[project] || project == "" && len(unresolved) != 0 {
			continue
		}
		// Bind confirmation to the entire transition, including any pending deployment.
		data, _ := json.Marshal(retention{key: record})
		r := InactiveRetention{ID: fmt.Sprintf("%x", sha256.Sum256(data)), Name: record.Name, key: key}
		if r.Name == "" {
			r.Name = key
		}
		for _, image := range record.Images {
			r.Images = append(r.Images, image)
		}
		slices.Sort(r.Images)
		r.Images = slices.Compact(r.Images)
		result = append(result, r)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

func (e *Engine) releaseRetention(ctx context.Context, id string, out io.Writer) error {
	records, err := e.retainedImages()
	if err != nil {
		return err
	}
	containers, err := e.containers(ctx)
	if err != nil {
		return err
	}
	for _, record := range records.inactive(containers, e.composeTargets(containers)) {
		if record.ID != id {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		delete(records, record.key)
		if err := e.saveState(retentionFile, records); err != nil {
			return err
		}
		fmt.Fprintln(out, "Released the inactive recovery record. No images were deleted.")
		return nil
	}
	return errors.New("recovery record changed or service absence cannot be verified; refresh and retry")
}

func (records retention) target(t composeTarget, service string, replicas map[string]string) *RollbackTarget {
	key := t.serviceKey(service)
	deployed := map[string]bool{}
	for _, image := range replicas {
		deployed[image] = true
	}
	previous := records[key].sharedFallback(deployed)
	if previous == "" {
		return nil
	}
	// JSON sorts the replica IDs and binds each one to its own deployed image.
	selection, _ := json.Marshal([]any{key, previous, replicas})
	return &RollbackTarget{ImageID: previous, Selection: fmt.Sprintf("%x", sha256.Sum256(selection))}
}

func (records retention) addRollbackTargets(targets []composeTarget, inv *Inventory) {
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
		t := targets[group[0]]
		replicas := make(map[string]string, len(group))
		for _, i := range group {
			c := inv.Containers[i]
			if c.Protected || !c.ComposeAvailable || c.BuildError != "" || !reflect.DeepEqual(t, targets[i]) {
				break
			}
			replicas[c.ID] = c.ImageID
		}
		if len(replicas) != len(group) {
			continue
		}
		if target := records.target(t, first.Service, replicas); target != nil && local[target.ImageID] {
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
	var saved map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &saved) != nil || saved == nil {
		return nil, errors.New("cannot read image retention state")
	}
	records := retention{}
	for key, raw := range saved {
		var record retainedService
		// Earlier records stored the image pairs directly, without a display name.
		if json.Unmarshal(raw, &record) != nil || record.Images == nil && json.Unmarshal(raw, &record.Images) != nil {
			return nil, errors.New("invalid image retention record")
		}
		project, service, _ := strings.Cut(record.Name, "/")
		if !imageIDPattern.MatchString("sha256:"+key) || len(record.Images) == 0 || record.Name != "" && (project == "" || service == "" || strings.Contains(service, "/")) {
			return nil, errors.New("invalid image retention record")
		}
		var fallback string
		for current, previous := range record.Images {
			if !imageIDPattern.MatchString(current) || !imageIDPattern.MatchString(previous) || current == previous {
				return nil, errors.New("invalid retained image ID")
			}
			if len(record.Images) > 2 && fallback != "" && fallback != previous {
				return nil, errors.New("inconsistent image retention record")
			}
			fallback = previous
		}
		records[key] = record
	}
	return records, nil
}

// A fallback must cover every deployed image, including a replica already on it.
func (r retainedService) sharedFallback(deployed map[string]bool) string {
	coverage := map[string]int{}
	for image := range deployed {
		if previous := r.Images[image]; previous != "" {
			coverage[previous]++
		}
	}
	var common string
	for image, count := range coverage {
		if deployed[image] {
			count++
		}
		if count == len(deployed) {
			if common != "" {
				return "" // Both directions of a transition are possible.
			}
			common = image
		}
	}
	return common
}

func (e *Engine) retainBeforeDeploy(t composeTarget, selected []inspectContainer, images map[string]string, pinned map[string]bool) (retention, error) {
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
		if !pinned[c.Image] || health != "none" && health != "healthy" {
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
		record := records[key]
		record.Name = t.Project + "/" + service
		if len(deployed) > 1 {
			common := record.sharedFallback(deployed)
			// A running replica can still reference an image Docker has discarded.
			if local, checked := pinned[common]; checked && !local {
				continue
			}
			if common != "" && common != next {
				record.Images = map[string]string{next: common}
				for id := range deployed {
					if id != common {
						record.Images[id] = common
					}
				}
				records[key] = record
				changed = true
			}
			continue
		}
		var old string
		for old = range deployed {
			break
		}
		if old == "" || old == next {
			continue
		}
		previous := record.Images[old]
		candidate := old
		if unsafe[service] {
			candidate = previous
			if local, checked := pinned[candidate]; checked && !local {
				continue
			}
		}
		if candidate == "" || candidate == next {
			continue
		}
		if !imageIDPattern.MatchString(candidate) {
			return nil, errors.New("cannot retain invalid image ID")
		}
		record.Images = map[string]string{next: candidate}
		if previous != "" {
			record.Images[old] = previous
		}
		records[key] = record
		changed = true
	}
	if changed {
		if err := e.saveState(retentionFile, records); err != nil {
			return nil, err
		}
	}
	return records, nil
}

func (e *Engine) finishRetention(t composeTarget, images map[string]string, records retention, pinned map[string]bool) error {
	changed := false
	for service, next := range images {
		key := t.serviceKey(service)
		record := records[key]
		previous := record.Images[next]
		if local, checked := pinned[previous]; checked && !local {
			continue // Retrying a partial deployment must preserve earlier usable mappings.
		}
		if previous != "" && len(record.Images) > 1 {
			record.Images = map[string]string{next: previous}
			records[key] = record
			changed = true
		}
	}
	if changed {
		return e.saveState(retentionFile, records)
	}
	return nil
}

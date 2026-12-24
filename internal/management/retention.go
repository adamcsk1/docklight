package management

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

const retentionFile = "retained-images.json"

// Service identity -> deployed image -> previous working image. Keep the old
// mapping too until verification, since Compose can fail before replacing it.
type retention map[string]map[string]string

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

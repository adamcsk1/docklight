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
	"regexp"
	"slices"
	"strings"
)

var pullDigest = regexp.MustCompile(`(?m)^Digest: (sha256:[0-9a-f]{64})\r?$`)

func (e *Engine) pullImages(ctx context.Context, services []string, config map[string]composeService, images map[string]string, out io.Writer) error {
	pulled := map[[2]string]string{}
	for _, service := range services {
		ref, platform := config[service].Image, config[service].Platform
		key := [2]string{ref, platform}
		if id := pulled[key]; id != "" {
			images[service] = id
			continue
		}
		args := []string{"image", "pull"}
		if platform != "" {
			args = append(args, "--platform="+platform)
		}
		// Compose progress omits the digest. Docker prints it at the end of each pull.
		var tail logTail
		if err := e.Run(ctx, "", io.MultiWriter(out, &tail), append(args, "--", ref)...); err != nil {
			return fmt.Errorf("%s: image pull failed: %w", service, err)
		}
		matches := pullDigest.FindAllSubmatch(tail.buf.Bytes(), 2)
		name, pin, pinned := strings.Cut(ref, "@")
		if len(matches) != 1 || pinned && pin != string(matches[0][1]) {
			return fmt.Errorf("%s: cannot verify pulled image digest", service)
		}
		// Classic Docker stores a config ID; containerd can store the whole index.
		id, err := e.localImageID(ctx, name+"@"+string(matches[0][1]))
		if err != nil {
			return fmt.Errorf("cannot identify pulled image for %s: %w", service, err)
		}
		pulled[key], images[service] = id, id
	}
	return nil
}

func (e *Engine) buildImages(ctx context.Context, t composeTarget, services []string, config map[string]composeService, images map[string]string, out io.Writer) error {
	// Compose's Bake plan can contain resolved secrets. Pipe only stdout to Buildx.
	plan := &limitedBuffer{limit: 16 << 20}
	args := append(t.args(), "build", "--print")
	if err := e.Run(context.WithValue(ctx, dockerIOKey{}, dockerIO{}), t.Dir, plan, append(args, services...)...); err != nil {
		return errors.New("cannot resolve Compose build plan")
	}
	var spec struct {
		Target map[string]struct {
			Labels map[string]string
			Tags   []string
		}
	}
	if json.Unmarshal(plan.data, &spec) != nil {
		return errors.New("invalid Compose build plan")
	}
	// Compose can rewrite service names (e.g. dots) in Buildx target keys.
	targets := map[string]string{}
	for target, definition := range spec.Target {
		service := definition.Labels[ServiceLabel]
		if targets[service] != "" {
			return errors.New("ambiguous Compose build target")
		}
		if slices.Contains(definition.Tags, config[service].Image) {
			targets[service] = target
		}
	}
	for _, service := range services {
		if targets[service] == "" {
			return fmt.Errorf("cannot identify Compose build target for %s", service)
		}
	}
	dir, err := os.MkdirTemp(e.DataDir, ".build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "metadata.json")
	streams := dockerIO{stdin: bytes.NewReader(plan.data), stderr: out}
	if err := e.Run(context.WithValue(ctx, dockerIOKey{}, streams), t.Dir, out, "buildx", "bake", "-f", "-", "--metadata-file", path); err != nil {
		return fmt.Errorf("Compose build failed: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New("missing Buildx result metadata")
	}
	defer f.Close()
	var results map[string]struct {
		Digest string `json:"containerimage.digest"`
		Config string `json:"containerimage.config.digest"`
	}
	if json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&results) != nil {
		return errors.New("invalid Buildx result metadata")
	}
	for _, service := range services {
		result := results[targets[service]]
		var id string
		for _, digest := range []string{result.Digest, result.Config} {
			if imageIDPattern.MatchString(digest) {
				if local, err := e.localImageID(ctx, digest); err == nil && local == digest {
					id = local
					break
				}
			}
		}
		if id == "" {
			return fmt.Errorf("cannot identify built image for %s", service)
		}
		images[service] = id
	}
	return nil
}

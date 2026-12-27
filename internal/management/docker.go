package management

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/docker/cli/cli/config"
)

const maxOutput = 256 << 10

type Runner func(context.Context, string, io.Writer, ...string) error

type Engine struct {
	Root         string
	DataDir      string
	Timeout      time.Duration
	BuildTimeout time.Duration
	Run          Runner
	recoveryTurn atomic.Uint64
}

type dockerAcceptKey struct{}

type dockerIOKey struct{}

type dockerIO struct {
	stdin  io.Reader
	stderr io.Writer
}

// Docker 29 reads custom headers from the environment instead of config.json
// when both are set. Keep the effective headers and override only the log format.
func dockerLogHeaders(accept string) (string, error) {
	var fields []string
	if raw := os.Getenv("DOCKER_CUSTOM_HEADERS"); raw != "" {
		var err error
		fields, err = csv.NewReader(strings.NewReader(raw)).Read()
		if err != nil {
			return "", err
		}
	} else {
		cfg, err := config.Load(os.Getenv("DOCKER_CONFIG"))
		if err != nil {
			return "", err
		}
		for key, value := range cfg.HTTPHeaders {
			fields = append(fields, key+"="+value)
		}
	}
	fields = slices.DeleteFunc(fields, func(field string) bool {
		key, _, ok := strings.Cut(field, "=")
		return ok && strings.EqualFold(strings.TrimSpace(key), "Accept")
	})
	var headers strings.Builder
	err := csv.NewWriter(&headers).WriteAll([][]string{append(fields, "Accept="+accept)})
	return strings.TrimSuffix(headers.String(), "\n"), err
}

func Command(ctx context.Context, dir string, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = dir
	if accept, ok := ctx.Value(dockerAcceptKey{}).(string); ok {
		headers, err := dockerLogHeaders(accept)
		if err != nil {
			return errors.New("cannot configure Docker log headers")
		}
		cmd.Env = append(cmd.Environ(), "DOCKER_CUSTOM_HEADERS="+headers)
	}
	cmd.Stdout, cmd.Stderr = out, out
	if streams, ok := ctx.Value(dockerIOKey{}).(dockerIO); ok {
		cmd.Stdin, cmd.Stderr = streams.stdin, streams.stderr
	}
	return cmd.Run()
}

type limitedBuffer struct {
	data  []byte
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(b.data)+n > b.limit {
		return 0, errors.New("Docker output exceeds limit")
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (e *Engine) capture(ctx context.Context, args ...string) (string, error) {
	b := &limitedBuffer{limit: 16 << 20}
	err := e.Run(ctx, "", b, args...)
	if err != nil {
		return "", fmt.Errorf("docker %s failed: %w", strings.Join(args[:min(2, len(args))], " "), err)
	}
	return string(b.data), nil
}

type inspectContainer struct {
	ID, Name, Image         string
	RestartCount            int
	ImageManifestDescriptor *imageDescriptor
	Config                  struct {
		Image        string
		Labels       map[string]string
		StopTimeout  int
		Healthcheck  *struct{ Test []string }
		ExposedPorts map[string]struct{}
	}
	HostConfig struct {
		NetworkMode string
		AutoRemove  bool
	}
	State struct {
		Status                string
		Health                *struct{ Status string }
		StartedAt, FinishedAt string
		ExitCode              *int
		OOMKilled             bool
	}
	Mounts          []struct{ Type, Name string }
	NetworkSettings struct {
		Networks map[string]struct{}
		Ports    map[string][]struct{ HostIP, HostPort string }
	}
}

func (c *inspectContainer) oneOff() bool {
	return strings.EqualFold(c.Config.Labels[OneOffLabel], "true")
}

const composeImageLabel = "io.docklight.compose.image"

func (c *inspectContainer) imageReference() string {
	if ref := c.Config.Labels[composeImageLabel]; ref != "" && c.Config.Image == c.Image && c.Config.Labels[ServiceLabel] != "" {
		return ref
	}
	return c.Config.Image
}

func (c *inspectContainer) ports() map[string][]string {
	if c.HostConfig.NetworkMode == "host" {
		return nil
	}
	ports := make(map[string][]string, len(c.Config.ExposedPorts))
	for port := range c.Config.ExposedPorts {
		ports[port] = nil
	}
	// HostConfig contains requested bindings, not the ports Docker actually allocated.
	for port, bindings := range c.NetworkSettings.Ports {
		var hosts []string
		for _, b := range bindings {
			// Docker uses a wildcard address without a host port for routed publications.
			if b.HostPort == "" {
				switch b.HostIP {
				case "0.0.0.0":
					hosts = append(hosts, "IPv4 routed (no host port)")
				case "::":
					hosts = append(hosts, "IPv6 routed (no host port)")
				}
				continue
			}
			if n, err := strconv.ParseUint(b.HostPort, 10, 16); err != nil || n == 0 {
				continue
			}
			if b.HostIP == "" {
				b.HostIP = "*"
			}
			hosts = append(hosts, net.JoinHostPort(b.HostIP, b.HostPort))
		}
		sort.Strings(hosts)
		ports[port] = hosts
	}
	return ports
}

func (c *inspectContainer) diagnostics() *ContainerDiagnostics {
	d := &ContainerDiagnostics{RestartCount: c.RestartCount}
	d.StartedAt, _ = time.Parse(time.RFC3339Nano, c.State.StartedAt)
	switch c.State.Status {
	case "running":
		if c.State.Health != nil {
			d.Health = c.State.Health.Status
		} else if check := c.Config.Healthcheck; check == nil || len(check.Test) == 0 || check.Test[0] == "NONE" {
			d.Health = "none"
		}
	case "exited", "dead", "restarting":
		d.FinishedAt, _ = time.Parse(time.RFC3339Nano, c.State.FinishedAt)
		d.ExitCode, d.OOMKilled = c.State.ExitCode, c.State.OOMKilled
	}
	return d
}

type imageDescriptor struct {
	Digest, MediaType string
	Platform          *struct{ OS, Architecture, Variant string }
}

func (e *Engine) containers(ctx context.Context, filters ...string) ([]inspectContainer, error) {
	text, err := e.capture(ctx, append([]string{"container", "ls", "-aq", "--no-trunc"}, filters...)...)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(text)
	if len(ids) == 0 {
		return nil, nil
	}
	text, err = e.capture(ctx, append([]string{"container", "inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var result []inspectContainer
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		return nil, err
	}
	// Inspect follows argument order but can resolve a removed ID as another container's name.
	if !slices.EqualFunc(ids, result, func(id string, c inspectContainer) bool { return id == c.ID }) {
		return nil, errors.New("container IDs changed during inspection; refresh and retry")
	}
	return result, nil
}

func protected(c inspectContainer) bool {
	l := c.Config.Labels
	role := l[RoleLabel]
	service := l[ServiceLabel]
	name := strings.TrimPrefix(c.Name, "/")
	hostname, _ := os.Hostname()
	return role == "ui" || role == "agent" || role == "updater" || name == "docklight" || name == "docklight-agent" || service == "docklight" || service == "docklight-agent" || (len(hostname) >= 12 && strings.HasPrefix(c.ID, hostname))
}

func (e *Engine) Inventory(ctx context.Context) (Inventory, error) {
	containers, err := e.containers(ctx)
	if err != nil {
		return Inventory{}, err
	}
	inv, retained, err := e.inventory(ctx, containers)
	if err != nil {
		return inv, err
	}
	inv.Capabilities = Capabilities{Restart: true, Logs: true}
	// Capability discovery must not consume the Docker snapshot's deadline.
	discoveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	targets := e.composeTargets(containers)
	e.enrichContainers(discoveryCtx, containers, targets, retained, &inv)
	if len(retained) != 0 {
		inv.InactiveRetention = retained.inactive(containers, targets)
		retained.addRollbackTargets(targets, &inv)
	}
	sort.Slice(inv.Containers, func(i, j int) bool {
		a, b := inv.Containers[i], inv.Containers[j]
		return a.Project+"/"+a.Name < b.Project+"/"+b.Name
	})
	return inv, nil
}

func (e *Engine) composeTargets(containers []inspectContainer) []composeTarget {
	targets := make([]composeTarget, len(containers))
	for i, c := range containers {
		if t, err := e.composeTarget(c); err == nil {
			targets[i] = t
		}
	}
	return targets
}

func (e *Engine) enrichContainers(ctx context.Context, containers []inspectContainer, targets []composeTarget, retained retention, inv *Inventory) {
	type discovery struct {
		target   composeTarget
		members  []int
		recovery bool
	}
	projects := map[string]*discovery{}
	var order []string
	for i, c := range containers {
		view := &inv.Containers[i]
		view.Diagnostics = c.diagnostics()
		view.HostNetwork = c.HostConfig.NetworkMode == "host"
		view.Ports = c.ports()
		view.OneOff = c.oneOff()
		view.AutoRemove = c.HostConfig.AutoRemove
		view.InfiniteStopTimeout = c.Config.StopTimeout < 0
		t := targets[i]
		view.ComposeAvailable = t.Project != ""
		if !view.ComposeAvailable {
			continue
		}
		data, _ := json.Marshal(t)
		key := string(data)
		d := projects[key]
		if d == nil {
			d = &discovery{target: t}
			projects[key] = d
			order = append(order, key)
		}
		d.members = append(d.members, i)
		if len(retained) != 0 && !d.recovery && !view.OneOff && !view.Protected {
			d.recovery = retained[t.serviceKey(view.Service)].Images[c.Image] != ""
		}
	}
	// Give each recovery project a turn at the full budget on reconnect.
	// Keep Compose sequential on small hosts and never reuse stale configuration.
	var recovery, other []string
	for _, key := range order {
		if projects[key].recovery {
			recovery = append(recovery, key)
		} else {
			other = append(other, key)
		}
	}
	if len(recovery) > 1 {
		// Docker lists recently recreated containers first.
		slices.Sort(recovery)
		start := (e.recoveryTurn.Add(1) - 1) % uint64(len(recovery))
		recovery = append(recovery[start:], recovery[:start]...)
	}
	for _, key := range append(recovery, other...) {
		d := projects[key]
		var services map[string]composeService
		var err error
		if ctx.Err() == nil {
			services, err = e.composeServices(ctx, d.target)
		}
		for _, i := range d.members {
			view := &inv.Containers[i]
			if services == nil && ctx.Err() != nil {
				view.BuildError = "Compose discovery timed out; reconnect to retry"
			} else if err != nil {
				view.BuildError = err.Error()
			} else if service, exists := services[view.Service]; !exists {
				view.BuildError = "Service missing from current Compose configuration"
			} else {
				view.Buildable = service.Build != nil
			}
		}
	}
}

func (e *Engine) inventory(ctx context.Context, containers []inspectContainer) (Inventory, retention, error) {
	var inv Inventory
	retained, err := e.retainedImages()
	if err != nil {
		inv.RetentionError = err.Error()
	}
	protectedImages := map[string]bool{}
	for _, record := range retained {
		for _, id := range record.protectedImages() {
			protectedImages[id] = true
		}
	}
	images, volumes, networks := map[string][]string{}, map[string][]string{}, map[string][]string{}
	for _, c := range containers {
		name := strings.TrimPrefix(c.Name, "/")
		inv.Containers = append(inv.Containers, Container{
			ID: c.ID, Name: name, Image: c.imageReference(), ImageID: c.Image, State: c.State.Status,
			Project: c.Config.Labels[ProjectLabel], Service: c.Config.Labels[ServiceLabel],
			Protected: protected(c),
		})
		images[c.Image] = append(images[c.Image], name)
		for _, m := range c.Mounts {
			if m.Type == "volume" {
				volumes[m.Name] = append(volumes[m.Name], name)
			}
		}
		for n := range c.NetworkSettings.Networks {
			networks[n] = append(networks[n], name)
		}
	}
	for _, kind := range []string{"image", "volume", "network"} {
		args := []string{kind, "ls", "-q"}
		if kind != "volume" {
			args = append(args, "--no-trunc")
		}
		text, err := e.capture(ctx, args...)
		if err != nil {
			return inv, nil, err
		}
		ids := strings.Fields(text)
		seen := map[string]bool{}
		var unique []string
		for _, id := range ids {
			if !seen[id] {
				unique = append(unique, id)
				seen[id] = true
			}
		}
		if len(unique) == 0 {
			continue
		}
		text, err = e.capture(ctx, append([]string{kind, "inspect"}, unique...)...)
		if err != nil {
			return inv, nil, err
		}
		var items []struct {
			ID, Name string
			RepoTags []string
		}
		if err = json.Unmarshal([]byte(text), &items); err != nil {
			return inv, nil, err
		}
		for _, item := range items {
			r := Resource{ID: item.ID, Name: item.Name, Kind: kind}
			switch kind {
			case "image":
				r.Name = strings.Join(item.RepoTags, ", ")
				if r.Name == "" {
					r.Name = item.ID
				}
				r.UsedBy = images[item.ID]
				r.Protected = inv.RetentionError != "" || protectedImages[item.ID]
			case "volume":
				r.ID = item.Name
				r.UsedBy = volumes[item.Name]
			case "network":
				r.UsedBy = networks[item.Name]
				r.Protected = item.Name == "bridge" || item.Name == "host" || item.Name == "none"
			}
			inv.Resources = append(inv.Resources, r)
		}
	}
	sort.Slice(inv.Resources, func(i, j int) bool {
		a, b := inv.Resources[i], inv.Resources[j]
		return a.Kind+"/"+a.Name < b.Kind+"/"+b.Name
	})
	return inv, retained, nil
}

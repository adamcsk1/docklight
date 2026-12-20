package management

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestInventoryContainerDiagnostics(t *testing.T) {
	f := newFixture(t)
	base := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "container" && args[1] == "ls" {
			_, err := io.WriteString(out, "app worker done disabled pending new")
			return err
		}
		if args[0] == "container" && args[1] == "inspect" {
			_, err := io.WriteString(out, `[
				{"Id":"app","Name":"/app","RestartCount":8,"Config":{"Healthcheck":{"Test":["CMD","private-command"]}},
				 "State":{"Status":"running","Health":{"Status":"unhealthy","Log":[{"Output":"private-result"}]},
				 "StartedAt":"2026-01-02T03:04:05.123Z","ExitCode":137,"OOMKilled":true,"FinishedAt":"2026-01-01T10:00:00Z"}},
				{"Id":"worker","Name":"/worker","State":{"Status":"exited","Health":{"Status":"unhealthy"},
				 "FinishedAt":"2026-01-02T05:30:00+02:00","ExitCode":137,"OOMKilled":true}},
				{"Id":"done","Name":"/done","State":{"Status":"exited","ExitCode":0}},
				{"Id":"disabled","Name":"/disabled","Config":{"Healthcheck":{"Test":["NONE"]}},"State":{"Status":"running"}},
				{"Id":"pending","Name":"/pending","Config":{"Healthcheck":{"Test":["CMD","private-command"]}},"State":{"Status":"running"}},
				{"Id":"new","Name":"/new","State":{"Status":"created","ExitCode":0,"StartedAt":"0001-01-01T00:00:00Z"}}
			]`)
			return err
		}
		return base(ctx, dir, out, args...)
	}
	inv, err := f.e.Inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*ContainerDiagnostics{}
	for _, c := range inv.Containers {
		byName[c.Name] = c.Diagnostics
	}
	app := byName["app"]
	if app == nil || app.Health != "unhealthy" || app.RestartCount != 8 || app.StartedAt.Format(time.RFC3339Nano) != "2026-01-02T03:04:05.123Z" ||
		app.ExitCode != nil || app.OOMKilled || !app.FinishedAt.IsZero() {
		t.Fatalf("running container retained stale exit data or lost health: %+v", app)
	}
	worker := byName["worker"]
	if worker == nil || worker.Health != "" || !worker.OOMKilled || worker.ExitCode == nil || *worker.ExitCode != 137 ||
		worker.FinishedAt.UTC().Format(time.RFC3339) != "2026-01-02T03:30:00Z" {
		t.Fatalf("invalid exit diagnostics: %+v", worker)
	}
	if byName["done"].ExitCode == nil || *byName["done"].ExitCode != 0 || byName["new"].ExitCode != nil || !byName["new"].StartedAt.IsZero() {
		t.Fatal("clean exit and never-started container must be distinguishable")
	}
	if byName["disabled"].Health != "none" || byName["pending"].Health != "" {
		t.Fatal("missing probe result is not a disabled health check")
	}
	b, err := json.Marshal(inv)
	if err != nil || strings.Contains(string(b), "private-") {
		t.Fatalf("inventory failed to encode or exposed probe details: %v", err)
	}
}

func TestInventorySurvivesComposeDiscoveryTimeout(t *testing.T) {
	f := newFixture(t)
	base := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if slices.Contains(args, "config") {
			<-ctx.Done()
			return ctx.Err()
		}
		return base(ctx, dir, out, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	inv, err := f.e.Inventory(ctx)
	if err != nil || len(inv.Containers) != 1 || len(inv.Resources) == 0 || inv.Containers[0].BuildError == "" {
		t.Fatalf("discovery timeout lost basic inventory: %+v %v", inv, err)
	}
}

func TestInventoryUsesAllocatedPorts(t *testing.T) {
	f := newFixture(t)
	f.containers = nil
	err := json.Unmarshal([]byte(`[
		{"Id":"app","Name":"/app","Config":{"ExposedPorts":{"80/tcp":{},"8080/tcp":{}}},
		 "HostConfig":{"PortBindings":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"0"}]}},
		 "NetworkSettings":{"Ports":{
		  "80/tcp":[{"HostIp":"::","HostPort":"49001"},{"HostIp":"0.0.0.0","HostPort":"49001"}],
		  "53/udp":[{"HostIp":"127.0.0.1","HostPort":"1053"}],
		  "9/tcp":null,"10/tcp":[{"HostIp":"::","HostPort":""},{"HostIp":"0.0.0.0","HostPort":"8010"}],
		  "11/tcp":[{"HostIp":"0.0.0.0","HostPort":""}],
		  "12/tcp":[{"HostIp":"","HostPort":""},{"HostIp":"::","HostPort":"0"},{"HostIp":"::","HostPort":"65536"}],
		  "5000/sctp":[{"HostIp":"2001:db8::1","HostPort":"5001"}]}}},
		{"Id":"host","Name":"/host","HostConfig":{"NetworkMode":"host"},"Config":{"ExposedPorts":{"80/tcp":{}}}}
	]`), &f.containers)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := f.e.Inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	app, host := inv.Containers[0], inv.Containers[1]
	if !slices.Equal(app.Ports["80/tcp"], []string{"0.0.0.0:49001", "[::]:49001"}) ||
		!slices.Equal(app.Ports["53/udp"], []string{"127.0.0.1:1053"}) ||
		!slices.Equal(app.Ports["5000/sctp"], []string{"[2001:db8::1]:5001"}) {
		t.Fatalf("unexpected allocated bindings: %v", app.Ports)
	}
	if !slices.Equal(app.Ports["10/tcp"], []string{"0.0.0.0:8010", "IPv6 routed (no host port)"}) ||
		!slices.Equal(app.Ports["11/tcp"], []string{"IPv4 routed (no host port)"}) {
		t.Fatalf("lost routed publication: %v", app.Ports)
	}
	for _, port := range []string{"8080/tcp", "9/tcp", "12/tcp"} {
		if hosts, ok := app.Ports[port]; !ok || len(hosts) > 0 {
			t.Fatalf("expected exposed port without host binding: %s in %v", port, app.Ports)
		}
	}
	if app.HostNetwork || !host.HostNetwork || len(host.Ports) > 0 {
		t.Fatal("host networking must not imply port mappings")
	}
}

func TestResourceDeletionNeverDiscoversCompose(t *testing.T) {
	f := newFixture(t)
	base := f.e.Run
	f.e.Run = func(ctx context.Context, dir string, out io.Writer, args ...string) error {
		if args[0] == "compose" {
			t.Fatal("resource deletion ran Compose")
		}
		return base(ctx, dir, out, args...)
	}
	if err := f.e.Execute(context.Background(), Action{Kind: "volume", ID: "unused-volume", Operation: "delete", Confirmed: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := f.e.Execute(context.Background(), Action{Kind: "volume", ID: "used-volume", Operation: "delete", Confirmed: true}, io.Discard); err == nil {
		t.Fatal("reference check bypassed")
	}
}

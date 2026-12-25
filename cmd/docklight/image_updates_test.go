package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"docklight/internal/imageupdates"
	"docklight/internal/management"
	"github.com/google/uuid"
)

func imageUpdateApp(t *testing.T, extra ...management.Container) (*App, *atomic.Int32) {
	t.Helper()
	a := newTestApp(t)
	calls := &atomic.Int32{}
	maintenance := &maintenanceAgent{info: management.MaintenanceInfo{Version: 1, HostID: "host-nas", State: management.MaintenanceState{NodeID: uuid.NewString()}}}
	old := "sha256:" + strings.Repeat("a", 64)
	containers := []management.Container{{ID: "one", Name: "web-1", Image: "registry.example/web:latest", ImageID: old, Project: "web", Service: "app", State: "running"}, {ID: "two", Name: "web-2", Image: "registry.example/web:latest", ImageID: old, Project: "web", Service: "app", State: "running"}}
	containers = append(containers, extra...)
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != "GET" && !(r.Method == "POST" && r.URL.Path == "/v1/maintenance")) || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("s", 32) {
			t.Error("unauthenticated/mutating background request")
		}
		switch r.URL.Path {
		case "/v1/image-updates":
			calls.Add(1)
			snapshot := management.ImageSnapshot{Version: management.ImageSnapshotVersion, NodeID: maintenance.info.State.NodeID, Hostname: "nas-main"}
			for _, c := range containers {
				snapshot.Containers = append(snapshot.Containers, management.ImageContainer{ID: c.ID, Name: c.Name, Image: c.Image, ImageID: c.ImageID, Project: c.Project, Service: c.Service, OS: "linux", Architecture: "amd64"})
			}
			_ = json.NewEncoder(w).Encode(snapshot)
		case "/v1/inventory":
			_ = json.NewEncoder(w).Encode(management.Inventory{Containers: containers, Resources: []management.Resource{{ID: old, Name: "registry.example/web:latest", Kind: "image", UsedBy: []string{"web-1", "web-2"}}}})
		case "/v1/jobs/update-view":
			_ = json.NewEncoder(w).Encode(management.Job{ID: "update-view", Status: "running", Action: management.Action{Kind: "container", Operation: "upgrade"}})
		default:
			maintenance.serve(w, r)
		}
	}))
	t.Cleanup(agent.Close)
	a.cfg.Hosts = []Host{{ID: "nas", Name: "Main NAS", URL: agent.URL, Token: strings.Repeat("s", 32), AllowHTTP: true, Master: true}}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	a.cfg.Updates = imageupdates.Config{Enabled: true, Interval: time.Hour}
	if v := a.checkMaster(context.Background(), false); v.Error != "" {
		t.Fatal(v.Error)
	}
	if err := a.initImageUpdates(); err != nil {
		t.Fatal(err)
	}
	a.imageMonitor.Resolve = func(context.Context, string, string, string, string) (string, error) {
		return "sha256:" + strings.Repeat("b", 64), nil
	}
	if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return a, calls
}

func TestVersionSuggestionRequiresFreshMatchingInventory(t *testing.T) {
	old := "sha256:" + strings.Repeat("a", 64)
	a, calls := imageUpdateApp(t, management.Container{ID: "versioned", Name: "worker", Image: "registry.example/worker:v1.2.3", ImageID: old})
	a.imageMonitor.Config.Versions = true
	h := &a.cfg.Hosts[0]
	host := a.imageMonitor.Host(h.ID, h.URL)
	host.Results[2].NewerTag = "v1.3.0"
	for _, stale := range []bool{false, true} {
		if stale {
			host.Checked = time.Now().Add(-2 * time.Hour)
		}
		if err := a.imageMonitor.Restore(imageupdates.State{Hosts: map[string]imageupdates.HostState{h.ID: host}}); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/docklight/", nil)
		d := PageData{HostID: h.ID}
		if err := a.loadInventory(r, h, &d); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		a.render(w, r, "inventory", d)
		if strings.Contains(w.Body.String(), "Newer tag: v1.3.0") == stale || calls.Load() != 1 {
			t.Fatalf("incorrect cached version visibility: stale=%v", stale)
		}
		d.Inventory.Containers[2].ImageID = "replaced"
		a.populateImageUpdates(h, &d)
		if d.ImageUpdates["versioned"].NewerTag != "" {
			t.Fatal("replaced image inherited a suggestion")
		}
	}
}

func TestCleanupKeepsPlatformSuggestionsSeparate(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	c := management.Container{Image: "registry.example/worker:1.0.0", ImageID: id}
	var replicas []management.Container
	for _, name := range []string{"arm-1", "arm-2", "amd"} {
		c.ID, c.Name = name, name
		replicas = append(replicas, c)
	}
	a, _ := imageUpdateApp(t, replicas...)
	a.imageMonitor.Config.Versions = true
	h := &a.cfg.Hosts[0]
	host := a.imageMonitor.Host(h.ID, h.URL)
	for i := range host.Results[2:] {
		result := &host.Results[i+2]
		result.Architecture, result.Variant, result.NewerTag = "arm", "v7", "1.1.0"
		if i == 2 {
			result.Architecture, result.Variant, result.NewerTag = "amd64", "", "2.0.0"
		}
	}
	if err := a.imageMonitor.Restore(imageupdates.State{Hosts: map[string]imageupdates.HostState{h.ID: host}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/docklight/", nil)
	d := PageData{HostID: h.ID, View: "cleanup"}
	if err := a.loadInventory(r, h, &d); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.render(w, r, "inventory", d)
	_, cleanup, _ := strings.Cut(w.Body.String(), `id="images"`)
	for _, text := range []string{"Newer tag: 1.1.0", "Newer tag: 2.0.0", "linux/arm/v7", "linux/amd64"} {
		if strings.Count(cleanup, text) != 1 {
			t.Errorf("expected one cleanup entry for %s", text)
		}
	}
}

func TestImageUpdateUIUsesCacheAndCountsServices(t *testing.T) {
	a, calls := imageUpdateApp(t)
	r := httptest.NewRequest("GET", "/docklight/", nil)
	d := PageData{HostID: "nas"}
	if err := a.loadInventory(r, &a.cfg.Hosts[0], &d); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("page requested registry/check endpoint")
	}
	if len(d.ContainerGroups) != 1 || d.ContainerGroups[0].Updates != 1 {
		t.Fatalf("replicas counted as services: %+v", d.ContainerGroups)
	}
	w := httptest.NewRecorder()
	a.render(w, r, "inventory", d)
	for _, part := range []string{`class="stack-status"`, `aria-label="1 service with updates"`, "↑ 1 update", "↑ Update available", "has-image-update", "Deployed: sha256:", "Registry: sha256:", "image-update-detail"} {
		if !strings.Contains(w.Body.String(), part) {
			t.Fatalf("missing UI %q: %s", part, w.Body.String())
		}
	}
	if strings.Count(w.Body.String(), "↑ Update available") != 3 {
		t.Fatal("container/image update indicators missing")
	}
	// Current inventory must match both container ID and deployed image before using cached status.
	d.Inventory.Containers[0].ImageID = "sha256:" + strings.Repeat("c", 64)
	a.populateImageUpdates(&a.cfg.Hosts[0], &d)
	if d.ImageUpdates["one"].Status != "unknown" || d.ImageUpdates["two"].Status != "available" {
		t.Fatal("stale deployed-image comparison reused")
	}
	// Restart preserves cached status and delivery state without another registry request.
	if err := a.initImageUpdates(); err != nil {
		t.Fatal(err)
	}
	if a.imageMonitor.Host("nas", a.cfg.Hosts[0].URL).Results[0].Status != "available" {
		t.Fatal("restart lost cache")
	}
}

func TestImageUpdateDiskRestartDeliveryAndBadges(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			a, _ := imageUpdateApp(t)
			var dbPath string
			if err := a.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&dbPath); err != nil {
				t.Fatal(err)
			}
			old, current, next := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64)
			emails, messages := 0, 0
			send := func(_ context.Context, events []imageupdates.Event) error {
				emails++
				if len(events) != 1 || len(events[0].Targets) != 2 {
					t.Fatal("replicas not grouped in one digest")
				}
				if pending && emails == 1 {
					return fmt.Errorf("SMTP unavailable")
				}
				return nil
			}
			wire := func() {
				a.imageMonitor.Resolve = func(context.Context, string, string, string, string) (string, error) { return current, nil }
				a.imageMonitor.Email = send
				a.imageMonitor.MQTT = func(context.Context, imageupdates.Event) error { messages++; return nil }
			}
			reopen := func() {
				t.Helper()
				cfg := a.cfg
				if err := a.db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				t.Cleanup(func() { _ = db.Close() })
				a = &App{db: db, cfg: cfg}
				if err := a.initDB(); err != nil {
					t.Fatal(err)
				}
				if err := a.loadTemplates(); err != nil {
					t.Fatal(err)
				}
				if v := a.checkMaster(context.Background(), false); v.Error != "" {
					t.Fatal(v.Error)
				}
				if err := a.initImageUpdates(); err != nil {
					t.Fatal(err)
				}
				wire()
			}
			scan := func() {
				t.Helper()
				if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			}
			deliver := func() error { return a.imageMonitor.Deliver(context.Background(), time.Now().UTC()) }
			wire()
			if err := deliver(); (err != nil) != pending {
				t.Fatalf("initial delivery: %v", err)
			}
			reopen()
			scan()
			if err := deliver(); err != nil {
				t.Fatal(err)
			}
			wantEmails := 1
			if pending {
				wantEmails++
			}
			if emails != wantEmails || messages != 1 {
				t.Fatalf("restart lost channel acknowledgements: emails=%d mqtt=%d", emails, messages)
			}
			// A successful empty startup snapshot must not erase the accepted digest.
			host := a.imageMonitor.Host("nas", a.cfg.Hosts[0].URL)
			a.imageMonitor.Sources[0].Fetch = func(context.Context) (management.ImageSnapshot, error) {
				return management.ImageSnapshot{Version: management.ImageSnapshotVersion, NodeID: host.NodeID, Hostname: host.Hostname}, nil
			}
			scan()
			reopen()
			scan()
			if err := deliver(); err != nil || emails != wantEmails || messages != 1 {
				t.Fatalf("returning inventory repeated accepted digest: emails=%d mqtt=%d err=%v", emails, messages, err)
			}
			d := PageData{HostID: "nas"}
			r := httptest.NewRequest("GET", "/docklight/", nil)
			if err := a.loadInventory(r, &a.cfg.Hosts[0], &d); err != nil {
				t.Fatal(err)
			}
			if d.ImageUpdates["one"].Status != "available" || d.ContainerGroups[0].Updates != 1 {
				t.Fatal("restart hid a genuine deployed-image difference")
			}
			deployed := management.ImageSnapshot{Version: management.ImageSnapshotVersion, NodeID: host.NodeID, Hostname: host.Hostname}
			for _, result := range host.Results {
				container := result.ImageContainer
				container.ImageID = current
				deployed.Containers = append(deployed.Containers, container)
			}
			useDeployment := func() {
				a.imageMonitor.Sources[0].Fetch = func(context.Context) (management.ImageSnapshot, error) { return deployed, nil }
			}
			useDeployment()
			scan()
			for i := range d.Inventory.Containers {
				if d.Inventory.Containers[i].ImageID != old {
					t.Fatal("fixture did not start with old deployed images")
				}
				d.Inventory.Containers[i].ImageID = current
			}
			// Also prove a completed deployment remains current after another disk reopen.
			reopen()
			useDeployment()
			scan()
			a.populateImageUpdates(&a.cfg.Hosts[0], &d)
			d.ContainerGroups = groupContainers(d.Inventory.Containers)
			a.groupImageUpdates(&d)
			w := httptest.NewRecorder()
			a.render(w, r, "inventory", d)
			if d.ImageUpdates["one"].Status != "current" || d.ContainerGroups[0].Updates != 0 || strings.Contains(w.Body.String(), "↑ Update available") || strings.Contains(w.Body.String(), "↑ 1 update") {
				t.Fatal("matching deployed SHA still shows update badges")
			}
			if err := deliver(); err != nil || emails != wantEmails || messages != 1 {
				t.Fatal("matching image triggered a notification", err)
			}
			a.imageMonitor.Resolve = func(context.Context, string, string, string, string) (string, error) { return next, nil }
			scan()
			if err := deliver(); err != nil || emails != wantEmails+1 || messages != 2 {
				t.Fatal("new registry content did not produce one new digest", err)
			}
		})
	}
}

func TestStandaloneUpdateCountDoesNotMergeServiceLabels(t *testing.T) {
	d := PageData{ContainerGroups: groupContainers([]management.Container{{ID: "one", Service: "shared"}, {ID: "two", Service: "shared"}}), ImageUpdates: map[string]imageupdates.Result{"one": {Status: "available"}, "two": {Status: "available"}}}
	(&App{}).groupImageUpdates(&d)
	if d.ContainerGroups[0].Updates != 2 {
		t.Fatal("standalone containers merged by stray Compose service labels")
	}
}

func TestImageUpdateLegacyCacheWaitsForStorageAwareSnapshot(t *testing.T) {
	a, _ := imageUpdateApp(t)
	var text string
	if err := a.db.QueryRow(`SELECT value FROM image_updates WHERE id=1`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	var state imageupdates.State
	if err := json.Unmarshal([]byte(text), &state); err != nil {
		t.Fatal(err)
	}
	host := state.Hosts["nas"]
	host.SnapshotVersion = 0
	state.Hosts["nas"] = host
	if err := a.imageMonitor.Restore(state); err != nil {
		t.Fatal(err)
	}
	d := PageData{}
	if err := a.loadInventory(httptest.NewRequest("GET", "/", nil), &a.cfg.Hosts[0], &d); err != nil {
		t.Fatal(err)
	}
	if d.ImageUpdates["one"].Status != "unknown" || d.ContainerGroups[0].Updates != 0 || !strings.Contains(d.UpdatesSummary, "metadata pending") {
		t.Fatal("legacy cache produced unverified update badges")
	}
	a.imageMonitor.Email = func(context.Context, []imageupdates.Event) error {
		t.Fatal("legacy cache triggered notification")
		return nil
	}
	if err := a.imageMonitor.Deliver(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

func TestImageUpdateUIStaleErrorAndEscaping(t *testing.T) {
	a, _ := imageUpdateApp(t)
	m := a.imageMonitor
	state := imageupdates.State{Version: 1, Sent: map[string]imageupdates.Delivery{}, Hosts: map[string]imageupdates.HostState{"nas": {SnapshotVersion: management.ImageSnapshotVersion, Address: a.cfg.Hosts[0].URL, Checked: time.Now().Add(-3 * time.Hour), Results: []imageupdates.Result{{ImageContainer: management.ImageContainer{ID: "one", Image: "<script>bad</script>", ImageID: "old"}, Status: "available", Available: "new"}}}}}
	if err := m.Restore(state); err != nil {
		t.Fatal(err)
	}
	d := PageData{Inventory: management.Inventory{Containers: []management.Container{{ID: "one", Image: "<script>bad</script>", ImageID: "old"}}}}
	a.populateImageUpdates(&a.cfg.Hosts[0], &d)
	if d.ImageUpdates["one"].Status != "stale" || !strings.Contains(d.UpdatesSummary, "stale") {
		t.Fatal("stale result shown current/available")
	}
	// Render through the inventory to check user-controlled image text is escaped.
	d.ContainerGroups = groupContainers(d.Inventory.Containers)
	w := httptest.NewRecorder()
	a.render(w, httptest.NewRequest("GET", "/", nil), "inventory", d)
	if strings.Contains(w.Body.String(), "<script>bad</script>") || !strings.Contains(w.Body.String(), "&lt;script&gt;") {
		t.Fatal("unescaped registry/container metadata")
	}
	state.Hosts["nas"] = imageupdates.HostState{Address: a.cfg.Hosts[0].URL, Error: "Agent unavailable"}
	_ = m.Restore(state)
	a.populateImageUpdates(&a.cfg.Hosts[0], &d)
	if d.ImageUpdates["one"].Status != "unknown" || d.UpdatesSummary != "Agent unavailable" {
		t.Fatal("offline agent reported current")
	}
}

func TestImageUpdateOwnershipAndStateValidation(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Updates = imageupdates.Config{Enabled: true, Interval: time.Hour}
	if a.initImageUpdates() == nil {
		t.Fatal("non-master started watcher")
	}
	if a.imageUpdatesAllowed() {
		t.Fatal("unverified master allowed notifications")
	}
	a.verifiedAt = time.Now()
	if a.imageUpdatesAllowed() {
		t.Fatal("timestamp without successful verification allowed work")
	}
	a, _, _ = maintenanceApp(t)
	a.cfg.Updates = imageupdates.Config{Enabled: true, Interval: time.Hour}
	if v := a.checkMaster(context.Background(), false); v.Error != "" {
		t.Fatal(v.Error)
	}
	if !a.imageUpdatesAllowed() {
		t.Fatal("verified master blocked")
	}
	a.verification.Conflict = true
	if a.imageUpdatesAllowed() {
		t.Fatal("conflicting master allowed notifications")
	}
	a.verification.Conflict = false
	if err := a.maintenanceValue("conflict", "another master"); err != nil {
		t.Fatal(err)
	}
	if a.imageUpdatesAllowed() {
		t.Fatal("durable master conflict ignored")
	}
	_, _ = a.db.Exec(`DELETE FROM maintenance WHERE key='conflict'`)
	a.cfg.Hosts = []Host{{ID: "nas", Name: "NAS", URL: "https://nas.example", Master: true}}
	_, _ = a.db.Exec(`INSERT INTO image_updates(id,value) VALUES(1,'bad json')`)
	if a.initImageUpdates() == nil {
		t.Fatal("corrupt notification state ignored")
	}
}

func TestBrowserImageUpdates(t *testing.T) {
	if os.Getenv("DOCKLIGHT_UI_BROWSER_TEST") != "1" {
		t.Skip("set DOCKLIGHT_UI_BROWSER_TEST=1 with Playwright installed")
	}
	for _, base := range []string{"/", "/docklight"} {
		t.Run(base, func(t *testing.T) {
			old, current := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
			a, _ := imageUpdateApp(t,
				management.Container{ID: "current", Name: "current-1", Image: "registry.example/web:latest", ImageID: current, Project: "a", Service: "app", State: "running"},
				management.Container{ID: "unknown", Name: "unknown-1", Image: "registry.example/web:latest", Project: "medium-stack-name", Service: "app", State: "running"},
				management.Container{ID: "mixed-update", Name: "mixed-1", Image: "registry.example/web:latest", ImageID: old, Project: "stack-with-mixed-update-states", Service: "app", State: "running", Diagnostics: &management.ContainerDiagnostics{Health: "unhealthy"}},
				management.Container{ID: "mixed-unknown", Name: "mixed-2", Image: "registry.example/web:latest", Project: "stack-with-mixed-update-states", Service: "worker", State: "exited"},
				management.Container{ID: "long-name", Name: "long-1", Image: "registry.example/web:latest", ImageID: current, Project: strings.Repeat("longstack", 20), Service: "app", State: "running"},
				management.Container{ID: "standalone", Name: "standalone-1", Image: "registry.example/web:latest", ImageID: current, State: "running"},
			)
			a.cfg.BaseURL = base
			server := httptest.NewServer(a.routes())
			defer server.Close()
			output, err := exec.Command("node", "../../scripts/image-updates-smoke.cjs", server.URL+a.withBase("")).CombinedOutput()
			t.Log(string(output))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestImageUpdateWorkerStartupAndCancellation(t *testing.T) {
	a, calls := imageUpdateApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	delivered := make(chan struct{}, 1)
	a.imageMonitor.Email = func(context.Context, []imageupdates.Event) error { delivered <- struct{}{}; cancel(); return nil }
	done := make(chan struct{})
	go func() { defer close(done); a.imageUpdateLoop(ctx) }()
	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("verified master did not run startup detection")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker ignored cancellation")
	}
	if calls.Load() != 2 {
		t.Fatal("unexpected number of scheduled agent snapshots")
	}
}

func TestImageUpdateOwnershipVerificationFailures(t *testing.T) {
	for _, failure := range []string{"offline", "invalid-identity", "registration"} {
		t.Run(failure, func(t *testing.T) {
			a, agents, _ := maintenanceApp(t)
			if v := a.checkMaster(context.Background(), false); v.Error != "" {
				t.Fatal(v.Error)
			}
			if !a.imageUpdatesAllowed() {
				t.Fatal("successful registration did not permit work")
			}
			master := agents[0]
			master.mu.Lock()
			if failure == "offline" {
				master.offline = true
			}
			if failure == "invalid-identity" {
				master.info.State.NodeID = "invalid"
			}
			master.mu.Unlock()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if failure == "registration" && r.Method == "POST" {
					http.Error(w, "registration failed", 503)
					return
				}
				master.serve(w, r)
			}))
			defer server.Close()
			a.cfg.Hosts[0].URL = server.URL
			if err := configureHosts(a.cfg.Hosts); err != nil {
				t.Fatal(err)
			}
			v := a.checkMaster(context.Background(), false)
			if v.Error == "" || v.Conflict {
				t.Fatalf("expected non-conflict verification failure: %+v", v)
			}
			if a.verifiedAt.IsZero() || a.imageUpdatesAllowed() {
				t.Fatal("failed verification refreshed permission to work")
			}
		})
	}
}

func TestImageUpdatesRequireFreshMasterAndPerHostOwnership(t *testing.T) {
	a, _, _ := maintenanceApp(t)
	if v := a.checkMasterSelected(context.Background(), false, nil, []string{"main"}); v.Error != "" {
		t.Fatal(v.Error)
	}
	if !a.imageUpdatesAllowed() || a.imageUpdateHostAllowed("remote", "") {
		t.Fatal("subset verification did not isolate unregistered host")
	}
	if v := a.checkMaster(context.Background(), false); v.Error != "" {
		t.Fatal(v.Error)
	}
	if !a.imageUpdatesAllowed() {
		t.Fatal("full ownership verification blocked")
	}
	// A subset check may retain permission only when every other host already belongs to this coordinator.
	if v := a.checkMasterSelected(context.Background(), false, nil, []string{"main"}); v.Error != "" {
		t.Fatal(v.Error)
	}
	if !a.imageUpdatesAllowed() {
		t.Fatal("existing fleet ownership lost during subset verification")
	}
	for _, checked := range []time.Time{time.Now().Add(-3 * time.Minute), time.Now().Add(time.Minute)} {
		a.verifiedAt = checked
		if a.imageUpdatesAllowed() {
			t.Fatal("invalid verification timestamp permitted checks")
		}
	}
}

func TestLoadConfigImageUpdateEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, enabled, interval, versions, scope, prereleases, errorText string
		master                                                           bool
		wantInterval                                                     time.Duration
	}{
		{name: "defaults", wantInterval: 6 * time.Hour},
		{name: "versions", enabled: "true", versions: "true", master: true, wantInterval: 6 * time.Hour},
		{name: "preferences", enabled: "true", versions: "true", scope: "minor", prereleases: "true", master: true, wantInterval: 6 * time.Hour},
		{name: "invalid-scope", scope: "latest", errorText: "IMAGE_VERSION_SCOPE"},
		{name: "invalid-prereleases", prereleases: "sometimes", errorText: "IMAGE_VERSION_PRERELEASES"},
		{name: "versions-without-updates", versions: "true", errorText: "IMAGE_VERSIONS_ENABLED"},
		{name: "invalid-versions", versions: "maybe", errorText: "IMAGE_VERSIONS_ENABLED"},
		{name: "enabled", enabled: "true", interval: "2h", master: true, wantInterval: 2 * time.Hour},
		{name: "trimmed", enabled: " true ", interval: " 3h ", master: true, wantInterval: 3 * time.Hour},
		{name: "enabled-default-interval", enabled: "true", master: true, wantInterval: 6 * time.Hour},
		{name: "no-master", enabled: "true", errorText: "require one master host"},
		{name: "bad-boolean", enabled: "invalid", errorText: "IMAGE_UPDATES_ENABLED"},
		{name: "bad-interval", enabled: "true", interval: "invalid", master: true, errorText: "IMAGE_UPDATES_INTERVAL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ADMIN_PASSWORD", "password")
			t.Setenv("HOSTS_FILE", filepath.Join(root, "hosts.yml"))
			t.Setenv("SMTP_FILE", filepath.Join(root, "smtp.yml"))
			t.Setenv("MQTT_FILE", filepath.Join(root, "mqtt.yml"))
			t.Setenv("IMAGE_UPDATES_ENABLED", tc.enabled)
			t.Setenv("IMAGE_UPDATES_INTERVAL", tc.interval)
			t.Setenv("IMAGE_VERSIONS_ENABLED", tc.versions)
			t.Setenv("IMAGE_VERSION_SCOPE", tc.scope)
			t.Setenv("IMAGE_VERSION_PRERELEASES", tc.prereleases)
			text := fmt.Sprintf("hosts:\n  - id: main\n    name: Main\n    url: https://agent.example\n    token: %s\n    master: %t\n", strings.Repeat("t", 32), tc.master)
			if err := os.WriteFile(os.Getenv("HOSTS_FILE"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := loadConfig()
			if tc.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorText) {
					t.Fatalf("invalid update environment accepted: %v", err)
				}
				return
			}
			if err != nil || c.Updates.Enabled != (strings.TrimSpace(tc.enabled) == "true") || c.Updates.Interval != tc.wantInterval || c.Updates.Versions != (tc.versions == "true") {
				t.Fatalf("wrong update environment: enabled=%v interval=%v error=%v", c.Updates.Enabled, c.Updates.Interval, err)
			}
			if tc.scope == "" {
				tc.scope = "major"
			}
			if c.Updates.VersionScope != tc.scope || c.Updates.VersionPrereleases != (tc.prereleases == "true") {
				t.Fatal("incorrect version preferences")
			}
		})
	}
}

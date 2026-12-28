package imageupdates

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"docklight/internal/management"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestNewerVersionTags(t *testing.T) {
	newerTags := Config{}.newerTags
	tags := []string{"1.2.3", "1.2.10", "1.2.9", "2.0.0-rc.1", "3.0.0-alpine", "1.2.10", "latest", "1.2", "v4.0.0", "01.3.0", "2.0.1"}
	if got := newerTags("1.2.3", tags); !slices.Equal(got, []string{"2.0.1", "1.2.10", "1.2.9"}) {
		t.Fatal(got)
	}
	if got := newerTags("v1.2.3", tags); !slices.Equal(got, []string{"v4.0.0"}) {
		t.Fatal(got)
	}
	for _, current := range []string{"latest", "1", "1.2", "1.2.0-alpine", "nightly"} {
		if got := newerTags(current, tags); len(got) != 0 {
			t.Fatalf("crossed tag family %q: %v", current, got)
		}
	}
}

func TestVersionPreferences(t *testing.T) {
	tags := []string{"1.2.4", "1.2.5-rc.2", "1.2.5-rc.10", "1.3.0", "1.4.0-beta.1", "2.0.0", "3.0.0-preview.1", "4.0.0-slim", "4.1.0-alpine", "4.2.0-rc.1-alpine", "4.3.0-bookworm"}
	for _, tc := range []struct {
		scope       string
		prereleases bool
		want        string
	}{
		{"patch", false, "1.2.4"}, {"minor", false, "1.3.0"}, {"major", false, "2.0.0"},
		{"patch", true, "1.2.5-rc.10"}, {"minor", true, "1.4.0-beta.1"}, {"major", true, "3.0.0-preview.1"},
	} {
		c := Config{VersionScope: tc.scope, VersionPrereleases: tc.prereleases}
		if got := c.newerTags("1.2.3", tags); len(got) == 0 || got[0] != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
		if !c.allowsTag("1.2.3-rc.2", "1.2.3") || c.allowsTag("1.2.3", "1.2.3-rc.3") {
			t.Fatal("incorrect stable release ordering")
		}
	}
}

func TestVersionPreferencesOnRestoredSuggestion(t *testing.T) {
	m, snapshot, _ := monitorFixture(t)
	c := snapshot.Containers[0]
	c.Image = "registry.example:5000/web:v1.2.3"
	m.Config.Versions = true
	m.Config.VersionScope = "patch"
	for _, tag := range []string{"v1.2.4", "v1.3.0", "v1.2.5-rc.1"} {
		host := HostState{Address: m.Sources[0].Address, Results: []Result{{ImageContainer: c, Status: "current", NewerTag: tag}}}
		if err := m.Restore(State{Hosts: map[string]HostState{"nas": host}}); err != nil {
			t.Fatal(err)
		}
		got := m.Host("nas", host.Address).Results[0]
		if got.Status != "current" || (got.NewerTag != "") != (tag == "v1.2.4") {
			t.Fatalf("cached result ignored preferences: %+v", got)
		}
	}
}

func TestVersionDiscoveryChecksPlatformAndSharesReplicaResults(t *testing.T) {
	var pages atomic.Int32
	backend := registry.New()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			pages.Add(1)
			if r.URL.Query().Get("last") == "" {
				w.Header().Set("Link", `</v2/web/tags/list?last=1.0.0>; rel="next"`)
				fmt.Fprint(w, `{"tags":["1.0.0"]}`)
			} else {
				fmt.Fprint(w, `{"tags":["1.1.0","1.2.0","1.3.0","1.4.0"]}`)
			}
			return
		}
		backend.ServeHTTP(w, r)
	})
	transport := registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler})
	for _, tc := range []struct{ tag, arch, variant string }{
		{"1.4.0", "amd64", ""}, {"1.3.0", "arm", "v6"}, {"1.2.0", "arm", ""}, {"1.1.0", "arm", "v7"},
	} {
		ref, _ := name.NewTag("registry.example/web:" + tc.tag)
		if err := remote.Write(ref, configImage(t, tc.arch, tc.variant, tc.tag), remote.WithTransport(transport)); err != nil {
			t.Fatal(err)
		}
	}
	m, snapshot, stored := monitorFixture(t)
	m.VersionRegistry = Registry{Transport: transport, Keychain: testKeychain{authn.Anonymous}}
	m.Resolve = func(context.Context, string, string, string, string) (string, error) { return oldSHA, nil }
	c := &snapshot.Containers[0]
	c.Image, c.Architecture, c.Variant = "registry.example/web:1.0.0", "arm", "v7"
	replica := *c
	replica.ID = "two"
	snapshot.Containers = append(snapshot.Containers, replica)
	now := time.Now().UTC()
	if err := m.Check(t.Context(), now); err != nil || pages.Load() != 0 {
		t.Fatalf("discovery ran by default: %v", err)
	}
	m.Config.Versions = true
	if err := m.Check(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if pages.Load() != 2 || len(m.events(*stored, now, false)) != 0 {
		t.Fatalf("unexpected page count or notification: %d", pages.Load())
	}
	for _, result := range stored.Hosts["nas"].Results {
		if result.Status != "current" || result.NewerTag != "1.1.0" {
			t.Fatalf("incorrect ARM suggestion: %+v", result)
		}
	}
	m.Config.Versions = false
	if m.Host("nas", m.Sources[0].Address).Results[0].NewerTag != "" {
		t.Fatal("disabled discovery exposed cached suggestion")
	}
}

func TestVersionDiscoveryBoundsAndOwnership(t *testing.T) {
	for _, scenario := range []string{"pagination", "ownership", "throttled", "unknown-arm"} {
		t.Run(scenario, func(t *testing.T) {
			m, snapshot, stored := monitorFixture(t)
			m.Config.Versions = true
			c := &snapshot.Containers[0]
			c.Image = "registry.example/web:1.0.0"
			if scenario == "unknown-arm" {
				c.Architecture, c.Variant = "arm", ""
			}
			if scenario == "throttled" {
				other := *c
				other.ID, other.Image = "two", "registry.example/db:1.0.0"
				snapshot.Containers = append(snapshot.Containers, other)
			}
			var pages atomic.Int32
			var lost atomic.Bool
			m.HostAllowed = func(string, string) bool { return !lost.Load() }
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/tags/list") {
					fmt.Fprint(w, `{}`)
					return
				}
				pages.Add(1)
				if scenario == "throttled" {
					http.Error(w, "private diagnostics", 429)
					return
				}
				if scenario == "ownership" {
					lost.Store(true)
				}
				w.Header().Set("Link", `</v2/web/tags/list?last=repeat>; rel="next"`)
				fmt.Fprint(w, `{"tags":["2.0.0"]}`)
			})
			m.VersionRegistry = Registry{Transport: registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler}), Keychain: testKeychain{authn.Anonymous}}
			if err := m.Check(t.Context(), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			want := int32(1)
			if scenario == "pagination" {
				want = 4
			} else if scenario == "unknown-arm" {
				want = 0
			}
			if pages.Load() != want {
				t.Fatalf("unexpected requests: %d", pages.Load())
			}
			for _, r := range stored.Hosts["nas"].Results {
				if r.Status != "available" || r.NewerTag != "" || strings.Contains(r.VersionNote, "private") {
					t.Fatalf("version lookup corrupted digest results: %+v", r)
				}
			}
		})
	}
}

func TestVersionListingStaysInRequestedRepository(t *testing.T) {
	var pages atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			pages.Add(1)
			if r.URL.Path == "/v2/web/tags/list" {
				w.Header().Set("Link", `</v2/other/tags/list?last=1.0.0>; rel="next"`)
			}
		}
		fmt.Fprint(w, `{"tags":["1.0.0"]}`)
	})
	r := Registry{Transport: registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler}), Keychain: testKeychain{authn.Anonymous}}
	ref, _ := name.NewTag("registry.example/web:1.0.0")
	if _, err := r.tags(t.Context(), ref.Context(), func() bool { return true }); err == nil || pages.Load() != 1 {
		t.Fatalf("followed unrelated repository: requests=%d error=%v", pages.Load(), err)
	}
}

func TestVersionListingRedirects(t *testing.T) {
	for _, path := range []string{"/v2/other/tags/list", "/v2/web/tags/list"} {
		t.Run(path, func(t *testing.T) {
			var pages atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/tags/list") {
					pages.Add(1)
					if r.URL.Query().Get("last") == "" {
						http.Redirect(w, r, path+"?last=one", http.StatusFound)
						return
					}
				}
				fmt.Fprint(w, `{"tags":["1.1.0"]}`)
			})
			r := Registry{Transport: registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler}), Keychain: testKeychain{authn.Anonymous}}
			ref, _ := name.NewTag("registry.example/web:1.0.0")
			tags, err := r.tags(t.Context(), ref.Context(), func() bool { return true })
			if path == "/v2/web/tags/list" {
				if err != nil || pages.Load() != 2 || !slices.Equal(tags, []string{"1.1.0"}) {
					t.Fatalf("same repository redirect: %v %v", tags, err)
				}
			} else if err == nil || pages.Load() != 1 {
				t.Fatalf("redirect followed outside repository: %d %v", pages.Load(), err)
			}
		})
	}
}

func TestVersionDiscoveryRotatesThrottledRegistry(t *testing.T) {
	m, snapshot, _ := monitorFixture(t)
	m.Config.Versions = true
	c := snapshot.Containers[0]
	snapshot.Containers = nil
	for _, repo := range []string{"a.example/one", "a.example/two", "b.example/three"} {
		c.ID, c.Image = repo, repo+":1.0.0"
		snapshot.Containers = append(snapshot.Containers, c)
	}
	var limited, second, other atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/one/tags/list":
			limited.Add(1)
			http.Error(w, "try later", http.StatusTooManyRequests)
			return
		case "/v2/two/tags/list":
			second.Add(1)
		case "/v2/three/tags/list":
			other.Add(1)
		}
		fmt.Fprint(w, `{"tags":[]}`)
	})
	m.VersionRegistry = Registry{Transport: registryFixtureTransport(t, map[string]http.Handler{"a.example": handler, "b.example": handler}), Keychain: testKeychain{authn.Anonymous}}
	for i := range 2 {
		if err := m.Check(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if limited.Load() != int32(i+1) || second.Load() != int32(i) || other.Load() != int32(i+1) {
			t.Fatalf("scan %d: limited=%d second=%d other=%d", i, limited.Load(), second.Load(), other.Load())
		}
	}
	// A scan with no successful configured-tag checks must not restart at "one".
	resolve := m.Resolve
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		m.Resolve = func(ctx context.Context, image, os, arch, variant string) (string, error) {
			if registryDomain(image) == "a.example" {
				return "", RegistryHTTPError{Status: status}
			}
			return resolve(ctx, image, os, arch, variant)
		}
		before, first := second.Load(), limited.Load()
		if err := m.Check(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if second.Load() != before || limited.Load() != first {
			t.Fatal("attempted discovery after a failed configured-tag check")
		}
		m.Resolve = resolve
		if err := m.Check(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if second.Load() != before+1 {
			t.Fatalf("HTTP %d reset the registry cursor; second image was skipped", status)
		}
	}
	before := second.Load()
	version := snapshot.Version
	snapshot.Version = 0
	for range 2 {
		if err := m.Check(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	snapshot.Version = version
	if err := m.Check(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if second.Load() != before+1 {
		t.Fatal("unavailable agent snapshot reset the registry cursor")
	}
	snapshot.Containers = snapshot.Containers[2:]
	if err := m.Check(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.versionAfter["a.example"]; ok {
		t.Fatal("kept a cursor for a removed registry")
	}
}

func TestScheduledVersionDiscoveryRotatesBudget(t *testing.T) {
	m, snapshot, _ := monitorFixture(t)
	m.Config.Versions = true
	c := snapshot.Containers[0]
	snapshot.Containers = nil
	for i := range 33 {
		c.ID = fmt.Sprintf("worker-%02d", i)
		c.Image = "registry.example/" + c.ID + ":1.0.0"
		snapshot.Containers = append(snapshot.Containers, c)
	}
	var pages, last atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			pages.Add(1)
			if r.URL.Path == "/v2/worker-32/tags/list" {
				last.Add(1)
			}
		}
		fmt.Fprint(w, `{"tags":[]}`)
	})
	m.VersionRegistry = Registry{Transport: registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler}), Keychain: testKeychain{authn.Anonymous}}
	for i := range 2 {
		if err := m.Check(t.Context(), time.Now().UTC()); err != nil || pages.Load() != int32(32*(i+1)) {
			t.Fatalf("scan %d: pages=%d err=%v", i, pages.Load(), err)
		}
	}
	if last.Load() != 1 {
		t.Fatalf("last eligible image checked %d times", last.Load())
	}
}

func TestScheduledVersionDiscoveryResumesAfterInterruption(t *testing.T) {
	m, snapshot, _ := monitorFixture(t)
	m.Config.Versions = true
	first := snapshot.Containers[0]
	first.Image = "registry.example/first:1.0.0"
	second := first
	second.ID, second.Image = "second", "registry.example/second:1.0.0"
	snapshot.Containers = []management.ImageContainer{first, second}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	requests := make(chan string, 5)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			requests <- r.URL.Path
			cancel()
		}
		fmt.Fprint(w, `{"tags":[]}`)
	})
	m.VersionRegistry = Registry{Transport: registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler}), Keychain: testKeychain{authn.Anonymous}}
	if err := m.Check(ctx, time.Now()); err == nil {
		t.Fatal("expected interrupted scheduled check")
	}
	if err := m.CheckSelected(t.Context(), time.Now(), []string{"nas"}); err != nil {
		t.Fatal(err)
	}
	// A recreated replica can put the unchecked image first in the next snapshot.
	slices.Reverse(snapshot.Containers)
	if err := m.Check(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "first", "second", "second", "first"} {
		select {
		case path := <-requests:
			if path != "/v2/"+name+"/tags/list" {
				t.Fatalf("wanted %s, got %s", name, path)
			}
		default:
			t.Fatalf("missing request for %s", name)
		}
	}
}

func TestVersionDiscoveryARMVariants(t *testing.T) {
	transport := registryFixtureTransport(t, map[string]http.Handler{"registry.example": registry.New()})
	r := Registry{Transport: transport, Keychain: testKeychain{authn.Anonymous}}
	for _, tc := range []struct {
		arch, deployed, candidate string
		match                     bool
	}{
		{"arm", "", "", false},
		{"arm", "v7", "", false},
		{"arm64", "v8", "", true},
		{"arm64", "", "v8", true},
		{"arm64", "", "v9", false},
	} {
		ref, _ := name.NewTag("registry.example/web:1.1.0")
		if err := remote.Write(ref, configImage(t, tc.arch, tc.candidate, "candidate"), remote.WithTransport(transport)); err != nil {
			t.Fatal(err)
		}
		_, err := r.resolve(t.Context(), ref.Name(), "linux", tc.arch, tc.deployed, false, true)
		if (err == nil) != tc.match {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestVersionDiscoveryIsolatesLostHostOwnership(t *testing.T) {
	m, snapshot, stored := monitorFixture(t)
	m.Config.Versions = true
	snapshot.Containers[0].Image = "registry.example/web:1.0.0"
	other := *snapshot
	other.NodeID = "other-node"
	// The interrupted lookup and the retry both count toward the scan budget.
	for i := range 31 {
		c := snapshot.Containers[0]
		c.ID = fmt.Sprintf("worker-%02d", i)
		c.Image = "registry.example/" + c.ID + ":1.1.0"
		other.Containers = append(other.Containers, c)
	}
	m.Sources = append(m.Sources, Source{ID: "other", Fetch: func(context.Context) (management.ImageSnapshot, error) { return other, nil }})
	var pages atomic.Int32
	m.HostAllowed = func(id, node string) bool { return id != "nas" || pages.Load() == 0 }
	backend := registry.New()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tags/list") {
			pages.Add(1)
			fmt.Fprint(w, `{"tags":["1.1.0"]}`)
			return
		}
		backend.ServeHTTP(w, r)
	})
	transport := registryFixtureTransport(t, map[string]http.Handler{"registry.example": handler})
	ref, _ := name.NewTag("registry.example/web:1.1.0")
	if err := remote.Write(ref, configImage(t, "amd64", "", "candidate"), remote.WithTransport(transport)); err != nil {
		t.Fatal(err)
	}
	m.VersionRegistry = Registry{Transport: transport, Keychain: testKeychain{authn.Anonymous}}
	if err := m.Check(t.Context(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if got := stored.Hosts["other"].Results[0]; got.NewerTag != "1.1.0" || stored.Hosts["nas"].Results[0].NewerTag != "" {
		t.Fatalf("healthy host inherited interrupted discovery: tag=%q note=%q", got.NewerTag, got.VersionNote)
	}
	if pages.Load() != 32 || stored.Hosts["other"].Results[31].VersionNote == "" {
		t.Fatalf("incorrect discovery budget after an interruption: %d listings", pages.Load())
	}
}

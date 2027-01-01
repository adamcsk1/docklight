package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"docklight/internal/imageupdates"
	"docklight/internal/management"
	"github.com/google/uuid"
)

func imageIsolationApp(t *testing.T) (*App, []*maintenanceAgent, []*atomic.Int32) {
	t.Helper()
	a := newTestApp(t)
	var agents []*maintenanceAgent
	var fetches []*atomic.Int32
	for _, id := range []string{"main", "remote", "other"} {
		f := &maintenanceAgent{info: management.MaintenanceInfo{Version: 1, HostID: "host-" + id, State: management.MaintenanceState{NodeID: uuid.NewString()}}}
		count := &atomic.Int32{}
		agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/image-updates" {
				f.serve(w, r)
				return
			}
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat(id, 32) {
				t.Error("unauthenticated or mutating image check")
			}
			count.Add(1)
			f.mu.Lock()
			docker, node := f.info.HostID, f.info.State.NodeID
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(management.ImageSnapshot{Version: management.ImageSnapshotVersion, HostID: docker, NodeID: node, Containers: []management.ImageContainer{{ID: id, Name: id, Image: "registry.example/" + id + ":latest", ImageID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}}})
		}))
		t.Cleanup(agent.Close)
		a.cfg.Hosts = append(a.cfg.Hosts, Host{ID: id, Name: id, URL: agent.URL, Token: strings.Repeat(id, 32), AllowHTTP: true, Master: id == "main"})
		agents, fetches = append(agents, f), append(fetches, count)
	}
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	a.cfg.Updates = imageupdates.Config{Enabled: true, Interval: time.Hour}
	if err := a.initImageUpdates(); err != nil {
		t.Fatal(err)
	}
	a.imageMonitor.Resolve = func(context.Context, string, string, string, string) (string, error) {
		return "sha256:" + strings.Repeat("b", 64), nil
	}
	return a, agents, fetches
}

func failImageHost(a *App, host int, failure string) {
	transport := a.cfg.Hosts[host].client.Transport
	a.cfg.Hosts[host].client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch failure {
		case "offline":
			return nil, errors.New("device offline")
		case "tls":
			return nil, &tls.CertificateVerificationError{Err: errors.New("untrusted certificate")}
		case "authentication":
			return (&httptest.ResponseRecorder{Code: 401}).Result(), nil
		case "unavailable":
			return (&httptest.ResponseRecorder{Code: 502}).Result(), nil
		case "unsupported":
			return (&httptest.ResponseRecorder{Code: 404}).Result(), nil
		case "registration", "registration-conflict":
			if r.Method == "POST" && r.URL.Path == "/v1/maintenance" {
				code := 503
				if failure == "registration-conflict" {
					code = 409
				}
				return (&httptest.ResponseRecorder{Code: code}).Result(), nil
			}
		}
		return transport.RoundTrip(r)
	})
}

func TestImageUpdatesIsolateFailedHostVerification(t *testing.T) {
	for _, failure := range []string{"offline", "tls", "authentication", "invalid-identity", "registration"} {
		t.Run(failure, func(t *testing.T) {
			a, agents, fetches := imageIsolationApp(t)
			if failure == "invalid-identity" {
				agents[1].info.State.NodeID = "invalid"
			}
			// Master registration must not depend on the failed host's sort order.
			agents[0].info.HostID = "z-master"
			failImageHost(a, 1, failure)
			v := a.checkMaster(context.Background(), false)
			if v.Error == "" || v.Conflict || !a.imageUpdatesAllowed() || a.imageUpdateHostAllowed("remote", "") || !a.imageUpdateHostAllowed("other", "") {
				t.Fatalf("one failed host blocked healthy hosts or was trusted: %+v", v)
			}
			if agents[0].info.State.Owner.Coordinator != a.coordinator || agents[2].info.State.Owner.Coordinator != a.coordinator {
				t.Fatal("healthy hosts were not registered during partial startup")
			}
			emails, messages := 0, 0
			a.imageMonitor.Email = func(_ context.Context, events []imageupdates.Event) error {
				emails++
				if len(events) != 2 {
					t.Fatal("digest did not include both healthy hosts")
				}
				for _, event := range events {
					if event.Host.ID == "remote" {
						t.Fatal("unverified host included in digest")
					}
				}
				return nil
			}
			a.imageMonitor.MQTT = func(_ context.Context, event imageupdates.Event) error {
				messages++
				if event.Host.ID == "remote" {
					t.Fatal("unverified host published")
				}
				return nil
			}
			if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if err := a.imageMonitor.Deliver(context.Background(), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if emails != 1 || messages != 2 || fetches[0].Load() != 1 || fetches[1].Load() != 0 || fetches[2].Load() != 1 {
				t.Fatal("healthy checks/delivery did not progress independently")
			}
			if a.imageMonitor.Host("remote", a.cfg.Hosts[1].URL).Error == "" {
				t.Fatal("failed host not marked unavailable")
			}
		})
	}
}

func TestImageUpdateOfflineHistoryAndReconnect(t *testing.T) {
	a, _, _ := imageIsolationApp(t)
	a.checkMaster(context.Background(), false)
	emails, remoteMessages := 0, 0
	a.imageMonitor.Email = func(context.Context, []imageupdates.Event) error { emails++; return nil }
	a.imageMonitor.MQTT = func(_ context.Context, event imageupdates.Event) error {
		if event.Host.ID == "remote" {
			remoteMessages++
			if remoteMessages == 1 {
				return errors.New("broker unavailable")
			}
		}
		return nil
	}
	a.imageMonitor.Check(context.Background(), time.Now().UTC())
	if err := a.imageMonitor.Deliver(context.Background(), time.Now().UTC()); err == nil {
		t.Fatal("initial MQTT failure hidden")
	}
	transport := a.cfg.Hosts[1].client.Transport
	failImageHost(a, 1, "offline")
	a.checkMaster(context.Background(), false)
	// Delivery must filter cached events as soon as verification fails, before another scan.
	d := PageData{Inventory: management.Inventory{Containers: []management.Container{{ID: "remote", Image: "registry.example/remote:latest", ImageID: "sha256:" + strings.Repeat("a", 64)}}}}
	a.populateImageUpdates(&a.cfg.Hosts[1], &d)
	if d.ImageUpdates["remote"].Status != "unknown" || !strings.Contains(d.UpdatesSummary, "ownership unavailable") {
		t.Fatal("failed verification reused a cached update badge")
	}
	if err := a.imageMonitor.Deliver(context.Background(), time.Now().UTC()); err != nil || remoteMessages != 1 {
		t.Fatal("cached event delivered for an unverified host", err)
	}
	if w := submitImageCheck(t, a, url.Values{"host": {"main"}, "selected": {"main", "remote", "other"}}); w.Code != 303 {
		t.Fatal("manual scan blocked by failed sibling", w.Code, w.Body.String())
	}
	a.runRequestedImageCheck(context.Background())
	if a.imageCheck.Status != "complete" || a.imageCheck.Hosts[1].Detail == "" || a.imageCheck.Hosts[2].Available != 1 {
		t.Fatal("manual mixed-host results incorrect", a.imageCheck)
	}
	// Reconstruct the monitor from SQLite while one host is unavailable.
	email, mqtt, resolve := a.imageMonitor.Email, a.imageMonitor.MQTT, a.imageMonitor.Resolve
	if err := a.initImageUpdates(); err != nil {
		t.Fatal(err)
	}
	a.imageMonitor.Email, a.imageMonitor.MQTT, a.imageMonitor.Resolve = email, mqtt, resolve
	a.cfg.Hosts[1].client.Transport = transport
	a.checkMaster(context.Background(), false)
	if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := a.imageMonitor.Deliver(context.Background(), time.Now().UTC()); err != nil || emails != 1 || remoteMessages != 2 {
		t.Fatalf("reconnect lost acknowledgements/retry: email=%d mqtt=%d err=%v", emails, remoteMessages, err)
	}
}

func TestImageUpdateMasterAndConflictsStillBlockFleet(t *testing.T) {
	for _, failure := range []string{"offline", "registration", "invalid-identity", "remote-conflict", "registration-conflict", "remembered-conflict"} {
		t.Run(failure, func(t *testing.T) {
			a, agents, fetches := imageIsolationApp(t)
			a.checkMaster(context.Background(), false)
			a.imageMonitor.Check(context.Background(), time.Now().UTC())
			switch failure {
			case "remote-conflict":
				agents[1].info.State.Owner.Coordinator = uuid.NewString()
			case "remembered-conflict":
				a.maintenanceValue("conflict", "remembered ownership conflict")
				failImageHost(a, 1, "offline")
			case "invalid-identity":
				agents[0].info.State.NodeID = "invalid"
			case "registration-conflict":
				failImageHost(a, 1, failure)
			default:
				failImageHost(a, 0, failure)
			}
			a.checkMaster(context.Background(), false)
			if a.imageUpdatesAllowed() {
				t.Fatal("unsafe fleet work permitted")
			}
			a.imageMonitor.Email = func(context.Context, []imageupdates.Event) error { t.Fatal("unsafe email"); return nil }
			a.imageMonitor.MQTT = func(context.Context, imageupdates.Event) error { t.Fatal("unsafe MQTT"); return nil }
			a.imageMonitor.Deliver(context.Background(), time.Now().UTC())
			if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err == nil {
				t.Fatal("global ownership failure hidden")
			}
			for _, count := range fetches {
				if count.Load() != 1 {
					t.Fatal("snapshot fetched after global ownership failure")
				}
			}
		})
	}
}

func TestImageUpdateRejectsReplacementSnapshotUntilVerification(t *testing.T) {
	for _, replacement := range []string{"agent", "daemon"} {
		t.Run(replacement, func(t *testing.T) {
			a, agents, _ := imageIsolationApp(t)
			a.checkMaster(t.Context(), false)
			agents[1].mu.Lock()
			if replacement == "agent" {
				agents[1].info.State.NodeID = uuid.NewString()
			} else {
				agents[1].info.HostID = "different-daemon"
			}
			agents[1].mu.Unlock()
			if err := a.imageMonitor.Check(t.Context(), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if a.imageMonitor.Host("remote", a.cfg.Hosts[1].URL).Error == "" || a.imageMonitor.Host("other", a.cfg.Hosts[2].URL).Results[0].Status != "available" {
				t.Fatal("replacement snapshot trusted or blocked healthy host")
			}
			a.checkMaster(t.Context(), false)
			if err := a.imageMonitor.Check(t.Context(), time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			if host := a.imageMonitor.Host("remote", a.cfg.Hosts[1].URL); len(host.Results) != 1 || host.Results[0].Status != "available" {
				t.Fatal("verified replacement remained blocked")
			}
		})
	}
}

func TestImageUpdateHangingRegistrationKeepsHealthyHostsVerified(t *testing.T) {
	a, _, _ := imageIsolationApp(t)
	transport := a.cfg.Hosts[1].client.Transport
	a.cfg.Hosts[1].client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return transport.RoundTrip(r)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	v := a.checkMaster(ctx, false)
	if ctx.Err() != nil || v.Error == "" || !a.imageUpdatesAllowed() || !a.imageUpdateHostAllowed("other", "") || a.imageUpdateHostAllowed("remote", "") {
		t.Fatalf("hanging registration invalidated healthy permissions: %+v", v)
	}
}

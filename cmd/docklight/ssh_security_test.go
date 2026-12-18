package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/knownhosts"
)

func TestSSHHTTPRequiresLoopbackOrExplicitOptIn(t *testing.T) {
	f := newSSHFixture(t, "127.0.0.1:8081", "")
	for _, target := range []struct {
		url                 string
		allowHTTP, accepted bool
	}{
		{"http://127.0.0.1:8081", false, true},
		{"http://[::1]:8081", false, true},
		{"http://[::ffff:127.0.0.1]:8081", false, true},
		{"http://localhost:8081", false, false},
		{"http://agent.example:8081", false, false},
		{"http://192.0.2.10:8081", false, false},
		{"http://172.18.0.2:8081", false, false},
		{"http://[2001:db8::1]:8081", false, false},
		{"http://172.18.0.2:8081", true, true},
		{"https://agent.example:8081", false, true},
	} {
		t.Run(target.url, func(t *testing.T) {
			hosts := []Host{{ID: "vps", Name: "VPS", URL: target.url, Token: strings.Repeat("t", 32), SSH: f.config, AllowHTTP: target.allowHTTP}}
			err := configureHosts(hosts)
			if (err == nil) != target.accepted {
				t.Fatalf("accepted=%t: %v", target.accepted, err)
			}
			if err == nil {
				hosts[0].client.CloseIdleConnections()
			}
		})
	}
}

func setSSHTestPassword(t *testing.T, config *SSHConfig, password string) {
	t.Helper()
	config.KeyFile = ""
	config.PasswordFile = filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(config.PasswordFile, []byte(password), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSSHPasswordAuthentication(t *testing.T) {
	for _, scenario := range []string{"success", "wrong-password", "unknown-host", "changed-host", "key-only-server"} {
		t.Run(scenario, func(t *testing.T) {
			var reached atomic.Bool
			token := strings.Repeat("t", 32)
			agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Store(true)
				if r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.WriteString(w, "{}")
			}))
			defer agent.Close()
			mode := "password"
			if scenario == "key-only-server" {
				mode = ""
			}
			f := newSSHFixture(t, strings.TrimPrefix(agent.URL, "http://"), mode)
			password := sshTestPassword
			if scenario == "wrong-password" {
				password = "wrong-test-password"
			}
			setSSHTestPassword(t, f.config, password)
			if scenario == "unknown-host" {
				if err := os.WriteFile(f.config.KnownHostsFile, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "changed-host" {
				other, _ := sshTestKey(t)
				if err := os.WriteFile(f.config.KnownHostsFile, []byte(knownhosts.Line([]string{f.listener.Addr().String()}, other.PublicKey())+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			hosts := []Host{{ID: "vps", Name: "VPS", URL: agent.URL, Token: token, SSH: f.config}}
			if err := configureHosts(hosts); err != nil {
				t.Fatal(err)
			}
			h := &hosts[0]
			t.Cleanup(h.client.CloseIdleConnections)
			var result any
			err := h.maintenanceCall(context.Background(), "GET", "/v1/maintenance", nil, &result, nil)
			if scenario == "success" {
				if err != nil || !reached.Load() || f.passwordAttempts.Load() != 1 {
					t.Fatal("password authentication failed", err)
				}
			} else {
				if !errors.Is(err, errMaintenanceSSH) || reached.Load() {
					t.Fatal("password/host-key failure was not closed", err)
				}
				if scenario == "unknown-host" || scenario == "changed-host" {
					if f.passwordAttempts.Load() != 0 {
						t.Fatal("password sent before verifying host key")
					}
				}
			}
			if f.keyAttempts.Load() != 0 {
				t.Fatal("password authentication fell back to a key")
			}
		})
	}
}

func TestSSHBackoffLimitsConcurrentLogins(t *testing.T) {
	f := newSSHFixture(t, "127.0.0.1:8081", "password")
	setSSHTestPassword(t, f.config, "wrong-test-password")
	hosts := []Host{{ID: "vps", Name: "VPS", URL: "http://127.0.0.1:8081", Token: strings.Repeat("t", 32), SSH: f.config}}
	if err := configureHosts(hosts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosts[0].client.CloseIdleConnections)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			err := hosts[0].maintenanceCall(context.Background(), "GET", "/v1/maintenance", nil, nil, nil)
			if !errors.Is(err, errMaintenanceSSH) {
				t.Errorf("authentication cooldown treated as offline: %v", err)
			}
		})
	}
	wg.Wait()
	if n := f.passwordAttempts.Load(); n != 1 {
		t.Fatalf("got %d password attempts during cooldown", n)
	}
}

func TestSSHBackoffCapsDelay(t *testing.T) {
	var b sshBackoff
	now := time.Now()
	for _, minutes := range []time.Duration{1, 2, 4, 8, 15, 15} {
		b.failed(now)
		if got := b.until.Sub(now); got != minutes*time.Minute {
			t.Fatalf("retry delay = %v, want %v", got, minutes*time.Minute)
		}
		now = b.until
	}
}

func TestSSHPasswordConfigurationFailsClosed(t *testing.T) {
	f := newSSHFixture(t, "127.0.0.1:8081", "password")
	u, _ := url.Parse("http://127.0.0.1:8081")
	for _, scenario := range []string{"both", "neither", "unreadable", "empty", "newline", "crlf", "nul", "no-known-hosts"} {
		t.Run(scenario, func(t *testing.T) {
			config := *f.config
			key := config.KeyFile
			setSSHTestPassword(t, &config, sshTestPassword)
			switch scenario {
			case "both":
				config.KeyFile = key
			case "neither":
				config.PasswordFile = ""
			case "unreadable":
				config.PasswordFile = filepath.Join(t.TempDir(), "missing")
			case "no-known-hosts":
				config.KnownHostsFile = ""
			default:
				password := map[string]string{"empty": "", "newline": "secret\n", "crlf": "secret\r\n", "nul": "secret\x00"}[scenario]
				if err := os.WriteFile(config.PasswordFile, []byte(password), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := config.dialer(u); err == nil {
				t.Fatal("invalid password configuration accepted")
			}
		})
	}
}

func TestSSHVerificationCannotBeSkippedAsOffline(t *testing.T) {
	for _, scenario := range []string{"unknown-host", "changed-host", "wrong-key", "wrong-password", "denied-target", "tcp-offline"} {
		t.Run(scenario, func(t *testing.T) {
			a, _, _ := imageIsolationApp(t)
			mode := ""
			if scenario == "wrong-password" {
				mode = "password"
			}
			target := strings.TrimPrefix(a.cfg.Hosts[1].URL, "http://")
			if scenario == "denied-target" {
				target = "127.0.0.1:1"
			}
			f := newSSHFixture(t, target, mode)
			switch scenario {
			case "unknown-host":
				if err := os.WriteFile(f.config.KnownHostsFile, nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "changed-host":
				other, _ := sshTestKey(t)
				if err := os.WriteFile(f.config.KnownHostsFile, []byte(knownhosts.Line([]string{f.listener.Addr().String()}, other.PublicKey())+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "wrong-key":
				_, f.config.KeyFile = sshTestKey(t)
			case "wrong-password":
				setSSHTestPassword(t, f.config, "wrong-test-password")
			case "tcp-offline":
				f.close()
			}
			a.cfg.Hosts[1].SSH = f.config
			if err := configureHosts(a.cfg.Hosts); err != nil {
				t.Fatal(err)
			}
			for _, h := range a.cfg.Hosts {
				t.Cleanup(h.client.CloseIdleConnections)
			}
			v := a.checkMasterSkipping(context.Background(), true, map[string]bool{"remote": true})
			if scenario == "tcp-offline" {
				if v.Error != "" || !slices.Contains(v.Skipped, "remote") {
					t.Fatal("TCP-offline host could not be skipped", v.Error)
				}
			} else if v.Error == "" || v.OfflineOnly || slices.Contains(v.Skipped, "remote") || !strings.Contains(v.Errors["remote"], "SSH") {
				t.Fatalf("SSH verification treated as skippable offline host: %+v", v)
			}
		})
	}
}

func TestSSHTrustRotationStopsMaintenanceBeforeReconnect(t *testing.T) {
	a, _, _ := maintenanceApp(t)
	h := &a.cfg.Hosts[1]
	f := newSSHFixture(t, strings.TrimPrefix(h.URL, "http://"), "")
	h.SSH = f.config
	configure := func() {
		t.Helper()
		if err := configureHosts(a.cfg.Hosts); err != nil {
			t.Fatal(err)
		}
		for _, host := range a.cfg.Hosts {
			t.Cleanup(host.client.CloseIdleConnections)
		}
	}
	configure()
	run := &maintenanceRun{Status: "running", Config: a.configurationDigest(), Hosts: []maintenanceHost{{ID: h.ID, Locked: true}}}
	if !a.saveRun(run) {
		t.Fatal("cannot persist run")
	}
	// Allow a second key at the same path. The current server remains trusted.
	other, _ := sshTestKey(t)
	path := f.config.KnownHostsFile
	keys, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	keys = append(keys, knownhosts.Line([]string{f.listener.Addr().String()}, other.PublicKey())+"\n"...)
	if err := os.WriteFile(path, keys, 0600); err != nil {
		t.Fatal(err)
	}
	if a.configurationDigest() != run.Config {
		t.Fatal("running transport did not retain its startup trust snapshot")
	}
	configure()
	a.maintenanceTick(context.Background())
	saved, err := a.loadMaintenance()
	if err != nil || saved.Status != "attention" || saved.Message != maintenanceConfigChanged {
		t.Fatal("trust change did not stop maintenance", err)
	}
	w := submitMaintenance(t, a, session(t, a), false)
	requireDocklightError(t, w, http.StatusConflict, "Configuration changed")
	if f.keyAttempts.Load() != 0 {
		t.Fatal("contacted changed SSH host during renewal or recovery")
	}
}

func TestSSHConfigurationDigestIncludesTransport(t *testing.T) {
	a, agents, _ := maintenanceApp(t)
	// Preserve the exact legacy representation for hosts without SSH.
	type legacyHost struct {
		ID, URL, Token, CA string
		Master             bool
	}
	var legacy []legacyHost
	for _, h := range a.cfg.Hosts {
		legacy = append(legacy, legacyHost{h.ID, h.URL, h.Token, h.CAFile, h.Master})
	}
	sort.Slice(legacy, func(i, j int) bool { return legacy[i].ID < legacy[j].ID })
	b, _ := json.Marshal(legacy)
	if a.configurationDigest() != fmt.Sprintf("%x", sha256.Sum256(b)) {
		t.Fatal("direct-host fingerprint changed")
	}
	direct := a.configurationDigest()
	a.cfg.Hosts[1].SSH = &SSHConfig{URL: "ssh://tunnel@vps.example:4444", KeyFile: "/ssh/key", KnownHostsFile: "/ssh/known_hosts"}
	baseline := a.configurationDigest()
	if baseline == direct {
		t.Fatal("SSH transport not included in fingerprint")
	}
	for _, field := range []string{"endpoint", "username", "key", "trust", "password"} {
		t.Run(field, func(t *testing.T) {
			config := *a.cfg.Hosts[1].SSH
			switch field {
			case "endpoint":
				config.URL = "ssh://tunnel@other.example:4444"
			case "username":
				config.URL = "ssh://other@vps.example:4444"
			case "key":
				config.KeyFile = "/ssh/other-key"
			case "trust":
				config.KnownHostsFile = "/ssh/other-known_hosts"
			case "password":
				config.KeyFile = ""
				config.PasswordFile = "/ssh/password"
			}
			original := a.cfg.Hosts[1].SSH
			a.cfg.Hosts[1].SSH = &config
			defer func() { a.cfg.Hosts[1].SSH = original }()
			if a.configurationDigest() == baseline {
				t.Fatal("SSH configuration change not detected")
			}
			run := &maintenanceRun{Status: "running", Config: baseline, Hosts: []maintenanceHost{{ID: "remote", Locked: true}}}
			if !a.saveRun(run) {
				t.Fatal("could not save maintenance fixture")
			}
			a.maintenanceTick(context.Background())
			saved, err := a.loadMaintenance()
			if err != nil || saved.Status != "attention" || !strings.Contains(saved.Message, "Configuration changed") {
				t.Fatal("maintenance continued after SSH transport change", err)
			}
			if agents[1].posts != 0 {
				t.Fatal("job submitted through changed SSH transport")
			}
		})
	}
}

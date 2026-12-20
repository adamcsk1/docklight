package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"gopkg.in/yaml.v3"
)

func sshTestKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "test")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	return signer, path
}

type sshFixture struct {
	config           *SSHConfig
	handshakes       atomic.Int32
	mu               sync.Mutex
	connections      []net.Conn
	wg               sync.WaitGroup
	listener         net.Listener
	closed           bool
	keyAttempts      atomic.Int32
	passwordAttempts atomic.Int32
}

const sshTestPassword = " test-only-ssh-password "

func (f *sshFixture) close() {
	f.listener.Close()
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.drop()
}

func (f *sshFixture) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, conn := range f.connections {
		conn.Close()
	}
}

func newSSHFixture(t *testing.T, target, mode string) *sshFixture {
	t.Helper()
	user, key := sshTestKey(t)
	host, _ := sshTestKey(t)
	f := &sshFixture{}
	serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(metadata ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		f.keyAttempts.Add(1)
		if mode == "password" || metadata.User() != "tunnel" || string(key.Marshal()) != string(user.PublicKey().Marshal()) {
			return nil, io.EOF
		}
		return nil, nil
	}}
	if mode == "password" {
		serverConfig.PasswordCallback = func(metadata ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			f.passwordAttempts.Add(1)
			if metadata.User() != "tunnel" || string(password) != sshTestPassword {
				return nil, io.EOF
			}
			return nil, nil
		}
	}
	if mode == "multi-key" {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		other, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		serverConfig.AddHostKey(other)
	}
	if mode == "legacy-kex" {
		serverConfig.KeyExchanges = []string{ssh.InsecureKeyExchangeDH14SHA1}
	}
	serverConfig.AddHostKey(host)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, []byte(knownhosts.Line([]string{listener.Addr().String()}, host.PublicKey())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.config = &SSHConfig{URL: "ssh://tunnel@" + listener.Addr().String(), KeyFile: key, KnownHostsFile: known}
	f.listener = listener
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			if f.closed {
				f.mu.Unlock()
				raw.Close()
				return
			}
			f.connections = append(f.connections, raw)
			f.mu.Unlock()
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer raw.Close()
				if mode == "handshake-hang" {
					_, _ = io.Copy(io.Discard, raw)
					return
				}
				conn, channels, requests, err := ssh.NewServerConn(raw, serverConfig)
				if err != nil {
					return
				}
				defer conn.Close()
				f.handshakes.Add(1)
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					var forward struct {
						Host       string
						Port       uint32
						OriginHost string
						OriginPort uint32
					}
					if mode == "channel-hang" {
						continue
					}
					if incoming.ChannelType() != "direct-tcpip" || ssh.Unmarshal(incoming.ExtraData(), &forward) != nil || net.JoinHostPort(forward.Host, strconv.FormatUint(uint64(forward.Port), 10)) != target {
						_ = incoming.Reject(ssh.Prohibited, "target not permitted")
						continue
					}
					backend, err := net.Dial("tcp", target)
					if err != nil {
						_ = incoming.Reject(ssh.ConnectionFailed, "unavailable")
						continue
					}
					channel, requests, err := incoming.Accept()
					if err != nil {
						backend.Close()
						continue
					}
					go ssh.DiscardRequests(requests)
					f.wg.Add(2)
					go func() {
						defer f.wg.Done()
						defer backend.Close()
						defer channel.Close()
						_, _ = io.Copy(channel, backend)
					}()
					go func() {
						defer f.wg.Done()
						defer backend.Close()
						defer channel.Close()
						_, _ = io.Copy(backend, channel)
					}()
				}
			}()
		}
	}()
	t.Cleanup(func() { f.close(); f.wg.Wait() })
	return f
}

func TestSSHAgentRequestsReuseAndReconnect(t *testing.T) {
	token := strings.Repeat("t", 32)
	var posts atomic.Int32
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == "POST" {
			posts.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}))
	defer agent.Close()
	f := newSSHFixture(t, strings.TrimPrefix(agent.URL, "http://"), "multi-key")
	hosts := []Host{{ID: "vps", Name: "VPS", URL: agent.URL, Token: token, SSH: f.config}}
	if err := configureHosts(hosts); err != nil {
		t.Fatal(err)
	}
	h := &hosts[0]
	t.Cleanup(h.client.CloseIdleConnections)
	r := httptest.NewRequest("GET", "http://ui.local", nil)
	for range 3 {
		var result map[string]bool
		if err := h.request(r, "GET", "/v1/inventory", nil, &result); err != nil || !result["ok"] {
			t.Fatal("SSH inventory failed", err)
		}
	}
	var fleet map[string]bool
	if err := h.maintenanceCall(t.Context(), "GET", "/v1/fleet", nil, &fleet, nil); err != nil || !fleet["ok"] {
		t.Fatal("SSH fleet read failed", err)
	}
	if f.handshakes.Load() != 1 {
		t.Fatal("HTTP keep-alive did not reuse SSH connection")
	}
	h.Token = strings.Repeat("x", 32)
	var rejected any
	if err := h.request(r, "GET", "/v1/inventory", nil, &rejected); err == nil {
		t.Fatal("SSH bypassed agent token authentication")
	}
	h.Token = token
	var result map[string]bool
	if err := h.maintenanceCall(context.Background(), "POST", "/v1/maintenance", map[string]string{"operation": "register"}, &result, nil); err != nil || !result["ok"] || posts.Load() != 1 {
		t.Fatal("SSH maintenance failed", err)
	}
	f.drop()
	if err := h.request(r, "GET", "/v1/inventory", nil, &result); err != nil || f.handshakes.Load() != 2 {
		t.Fatal("SSH did not reconnect", err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var result any
			if err := h.request(r, "GET", "/v1/image-updates", nil, &result); err != nil {
				t.Error("concurrent SSH request failed", err)
			}
		})
	}
	wg.Wait()
}

func TestSSHRejectsUntrustedServerAndWrongKey(t *testing.T) {
	for _, failure := range []string{"unknown-host", "changed-host", "wrong-key", "denied-target", "legacy-kex"} {
		t.Run(failure, func(t *testing.T) {
			var reached atomic.Bool
			agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
			defer agent.Close()
			target := strings.TrimPrefix(agent.URL, "http://")
			if failure == "denied-target" {
				target = "127.0.0.1:1"
			}
			f := newSSHFixture(t, target, failure)
			switch failure {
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
			}
			hosts := []Host{{ID: "vps", Name: "VPS", URL: agent.URL, Token: strings.Repeat("t", 32), SSH: f.config}}
			if err := configureHosts(hosts); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(hosts[0].client.CloseIdleConnections)
			var result any
			if err := hosts[0].request(httptest.NewRequest("GET", "/", nil), "GET", "/v1/inventory", nil, &result); err == nil || reached.Load() {
				t.Fatal("SSH failure fell back to direct HTTP")
			}
			if failure != "denied-target" && f.handshakes.Load() != 0 {
				t.Fatal("untrusted server or client key completed SSH handshake")
			}
		})
	}
}

func TestSSHDialCancellationAndDestination(t *testing.T) {
	for _, mode := range []string{"handshake-hang", "channel-hang"} {
		t.Run(mode, func(t *testing.T) {
			f := newSSHFixture(t, "127.0.0.1:8081", mode)
			u, _ := url.Parse("http://127.0.0.1:8081")
			dial, err := f.config.dialer(u)
			if err != nil {
				t.Fatal(err)
			}
			if conn, err := dial(context.Background(), "tcp", "other:8081"); err == nil {
				conn.Close()
				t.Fatal("unexpected destination accepted")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			start := time.Now()
			if conn, err := dial(ctx, "tcp", "127.0.0.1:8081"); err == nil {
				conn.Close()
				t.Fatal("hung dial succeeded")
			}
			if time.Since(start) > 2*time.Second {
				t.Fatal("SSH dial ignored context")
			}
		})
	}
}

func TestSSHConfigurationFailsClosed(t *testing.T) {
	f := newSSHFixture(t, "127.0.0.1:8081", "")
	for _, badURL := range []string{"", "http://user@vps", "ssh://vps", "ssh://user:password@vps", "ssh://user@vps/path", "ssh://user@vps?x=y", "ssh://user@vps?", "ssh://user@vps#fragment", "ssh://user@vps:0", "ssh://user@vps:65536"} {
		t.Run(badURL, func(t *testing.T) {
			config := *f.config
			config.URL = badURL
			hosts := []Host{{ID: "vps", Name: "VPS", URL: "http://127.0.0.1:8081", Token: strings.Repeat("t", 32), AllowHTTP: true, SSH: &config}}
			if err := configureHosts(hosts); err == nil {
				t.Fatal("invalid SSH URL accepted")
			}
		})
	}
	for _, field := range []string{"key-missing", "key-invalid", "known-missing", "known-invalid"} {
		t.Run(field, func(t *testing.T) {
			config := *f.config
			switch field {
			case "key-missing":
				config.KeyFile = ""
			case "known-missing":
				config.KnownHostsFile = ""
			default:
				path := filepath.Join(t.TempDir(), "invalid")
				if err := os.WriteFile(path, []byte("not a key"), 0600); err != nil {
					t.Fatal(err)
				}
				if field == "key-invalid" {
					config.KeyFile = path
				} else {
					config.KnownHostsFile = path
				}
			}
			u, _ := url.Parse("http://127.0.0.1:8081")
			if _, err := config.dialer(u); err == nil {
				t.Fatal("invalid SSH files accepted")
			}
		})
	}
}

func TestSSHDoesNotReplayAcceptedPost(t *testing.T) {
	var posts atomic.Int32
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = io.WriteString(w, "{}")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		posts.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer agent.Close()
	f := newSSHFixture(t, strings.TrimPrefix(agent.URL, "http://"), "")
	hosts := []Host{{ID: "vps", Name: "VPS", URL: agent.URL, Token: strings.Repeat("t", 32), SSH: f.config}}
	if err := configureHosts(hosts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosts[0].client.CloseIdleConnections)
	r := httptest.NewRequest("GET", "/", nil)
	var result any
	if err := hosts[0].request(r, "GET", "/v1/inventory", nil, &result); err != nil {
		t.Fatal(err)
	}
	if err := hosts[0].request(r, "POST", "/v1/operations", map[string]string{"action": "upgrade"}, &result); err == nil || posts.Load() != 1 {
		t.Fatal("accepted POST replayed or ambiguous failure hidden", err, posts.Load())
	}
}

func TestSSHImageChecksIsolateOfflineHost(t *testing.T) {
	a, _, fetches := imageIsolationApp(t)
	f := newSSHFixture(t, strings.TrimPrefix(a.cfg.Hosts[1].URL, "http://"), "")
	a.cfg.Hosts[1].SSH = f.config
	if err := configureHosts(a.cfg.Hosts); err != nil {
		t.Fatal(err)
	}
	for _, h := range a.cfg.Hosts {
		t.Cleanup(h.client.CloseIdleConnections)
	}
	resolve := a.imageMonitor.Resolve
	if err := a.initImageUpdates(); err != nil {
		t.Fatal(err)
	}
	a.imageMonitor.Resolve = resolve
	a.checkMaster(context.Background(), false)
	if !a.imageUpdateHostAllowed("remote", "") {
		t.Fatal("SSH host ownership not verified")
	}
	if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err != nil || fetches[1].Load() != 1 {
		t.Fatal("SSH image snapshot failed", err)
	}
	f.close()
	a.cfg.Hosts[1].client.CloseIdleConnections()
	a.checkMaster(context.Background(), false)
	if !a.imageUpdatesAllowed() || a.imageUpdateHostAllowed("remote", "") {
		t.Fatal("offline SSH host blocked fleet or remained eligible")
	}
	if err := a.imageMonitor.Check(context.Background(), time.Now().UTC()); err != nil || fetches[0].Load() != 2 || fetches[1].Load() != 1 || fetches[2].Load() != 2 {
		t.Fatal("healthy image checks blocked by SSH failure", err)
	}
}

func TestSSHTLSAndRedirectsRemainVerified(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer target.Close()
	agent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer agent.Close()
	f := newSSHFixture(t, strings.TrimPrefix(agent.URL, "https://"), "")
	hosts := []Host{{ID: "vps", Name: "VPS", URL: agent.URL, Token: strings.Repeat("t", 32), SSH: f.config}}
	if err := configureHosts(hosts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosts[0].client.CloseIdleConnections)
	r := httptest.NewRequest("GET", "/", nil)
	var result any
	if err := hosts[0].request(r, "GET", "/v1/inventory", nil, &result); err == nil {
		t.Fatal("SSH bypassed agent TLS verification")
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: agent.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	hosts[0].CAFile = ca
	if err := configureHosts(hosts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosts[0].client.CloseIdleConnections)
	if err := hosts[0].request(r, "GET", "/v1/inventory", nil, &result); err == nil || reached.Load() {
		t.Fatal("SSH followed agent redirect")
	}
}

func TestSSHConfigurationYAML(t *testing.T) {
	f := newSSHFixture(t, "127.0.0.1:8081", "")
	t.Setenv("ADMIN_PASSWORD", "test-password")
	t.Setenv("BASE_URL", "/")
	t.Setenv("IMAGE_UPDATES_ENABLED", "false")
	t.Setenv("IMAGE_UPDATES_INTERVAL", "6h")
	path := filepath.Join(t.TempDir(), "hosts.yml")
	t.Setenv("HOSTS_FILE", path)
	data, err := yaml.Marshal(struct {
		Hosts []Host `yaml:"hosts"`
	}{Hosts: []Host{{ID: "vps", Name: "VPS", URL: "http://127.0.0.1:8081", Token: strings.Repeat("t", 32), SSH: f.config}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	config, err := loadConfig()
	if err != nil || config.Hosts[0].SSH == nil || config.Hosts[0].AllowHTTP {
		t.Fatal("SSH YAML not loaded without allow_http", err)
	}
	config.Hosts[0].client.CloseIdleConnections()
	data = []byte(strings.Replace(string(data), "key_file:", "unknown_field:", 1))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(); err == nil {
		t.Fatal("unknown SSH configuration field accepted")
	}
	setSSHTestPassword(t, config.Hosts[0].SSH, sshTestPassword)
	data, err = yaml.Marshal(struct {
		Hosts []Host `yaml:"hosts"`
	}{Hosts: config.Hosts})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	passwordConfig, err := loadConfig()
	if err != nil || passwordConfig.Hosts[0].SSH.PasswordFile == "" || passwordConfig.Hosts[0].SSH.KeyFile != "" {
		t.Fatal("password_file YAML not loaded", err)
	}
	passwordConfig.Hosts[0].client.CloseIdleConnections()
}

func TestSSHInFlightRequestCancellation(t *testing.T) {
	started, finished := make(chan struct{}), make(chan struct{})
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(finished)
	}))
	defer agent.Close()
	f := newSSHFixture(t, strings.TrimPrefix(agent.URL, "http://"), "")
	hosts := []Host{{ID: "vps", Name: "VPS", URL: agent.URL, Token: strings.Repeat("t", 32), SSH: f.config}}
	if err := configureHosts(hosts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosts[0].client.CloseIdleConnections)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var result any
		done <- hosts[0].request(httptest.NewRequest("GET", "/", nil).WithContext(ctx), "GET", "/v1/inventory", nil, &result)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("SSH request never reached agent")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled request succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request cancellation stalled")
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("request cancellation leaked SSH agent connection")
	}
}

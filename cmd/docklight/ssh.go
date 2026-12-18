package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHConfig routes agent requests through a host-verified SSH connection.
type SSHConfig struct {
	URL            string `yaml:"url"`
	KeyFile        string `yaml:"key_file,omitempty"`
	PasswordFile   string `yaml:"password_file,omitempty"`
	KnownHostsFile string `yaml:"known_hosts_file"`
	TrustDigest    string `yaml:"-"`
}

var errSSHVerification = errors.New("SSH handshake, authentication or host-key verification failed")

type sshBackoff struct {
	delay time.Duration
	until time.Time
}

func (b *sshBackoff) failed(now time.Time) {
	b.delay = min(15*time.Minute, max(time.Minute, 2*b.delay))
	b.until = now.Add(b.delay)
}

// A nonmatching key lets knownhosts resolve hashed names, wildcards and ports
// before negotiation. The real server key still has to pass the same callback.
type hostKeyProbe struct{ ssh.PublicKey }

func (hostKeyProbe) Marshal() []byte { return nil }

func preferredHostKeys(verify ssh.HostKeyCallback, address string, supported []string) []string {
	var mismatch *knownhosts.KeyError
	if !errors.As(verify(address, &net.TCPAddr{}, hostKeyProbe{}), &mismatch) {
		return supported
	}
	pinned := make(map[string]bool)
	for _, entry := range mismatch.Want {
		if entry.Key.Type() == ssh.KeyAlgoRSA {
			pinned[ssh.KeyAlgoRSASHA256], pinned[ssh.KeyAlgoRSASHA512] = true, true
		} else {
			pinned[entry.Key.Type()] = true
		}
	}
	var preferred, other []string
	for _, algo := range supported {
		if pinned[algo] {
			preferred = append(preferred, algo)
		} else {
			other = append(other, algo)
		}
	}
	return append(preferred, other...)
}

func (s *SSHConfig) dialer(agent *url.URL) (func(context.Context, string, string) (net.Conn, error), error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "ssh" || u.Hostname() == "" || u.User == nil || u.User.Username() == "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(u.User.Username(), "\x00\r\n\t ") {
		return nil, errors.New("ssh.url requires ssh://user@host[:port], without password/path/query/fragment")
	}
	if _, password := u.User.Password(); password {
		return nil, errors.New("SSH URL passwords are forbidden; use key_file or password_file")
	}
	port := u.Port()
	if port == "" {
		port = "22"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, errors.New("SSH port must be between 1 and 65535")
	}
	if (s.KeyFile == "") == (s.PasswordFile == "") || s.KnownHostsFile == "" {
		return nil, errors.New("SSH requires exactly one of key_file or password_file, and known_hosts_file")
	}
	var auth ssh.AuthMethod
	if s.KeyFile != "" {
		key, err := os.ReadFile(s.KeyFile)
		if err != nil {
			return nil, errors.New("cannot read SSH key_file")
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, errors.New("SSH key_file must contain a valid, unencrypted private key")
		}
		if signer.PublicKey().Type() == ssh.KeyAlgoRSA {
			rsa, ok := signer.(ssh.AlgorithmSigner)
			if !ok {
				return nil, errors.New("SSH RSA key requires SHA-2 support")
			}
			signer, err = ssh.NewSignerWithAlgorithms(rsa, []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512})
			if err != nil {
				return nil, err
			}
		}
		auth = ssh.PublicKeys(signer)
	} else {
		password, err := os.ReadFile(s.PasswordFile)
		if err != nil {
			return nil, errors.New("cannot read SSH password_file")
		}
		if len(password) == 0 || strings.ContainsAny(string(password), "\x00\r\n") {
			return nil, errors.New("SSH password_file must be nonempty, without NUL or newline characters")
		}
		auth = ssh.Password(string(password))
	}
	trust, err := os.ReadFile(s.KnownHostsFile)
	if err != nil {
		return nil, errors.New("cannot read SSH known_hosts_file")
	}
	verify, err := knownhosts.New(s.KnownHostsFile)
	if err != nil {
		return nil, errors.New("cannot load SSH known_hosts_file")
	}
	// knownhosts.New opens the path itself. Reject rotation during startup.
	digest := sha256.Sum256(trust)
	if current, err := os.ReadFile(s.KnownHostsFile); err != nil || sha256.Sum256(current) != digest {
		return nil, errors.New("SSH known_hosts_file changed while loading")
	}
	s.TrustDigest = fmt.Sprintf("%x", digest)
	address := net.JoinHostPort(u.Hostname(), port)
	algos := ssh.SupportedAlgorithms()
	config := &ssh.ClientConfig{
		Config:            ssh.Config{KeyExchanges: algos.KeyExchanges, Ciphers: algos.Ciphers, MACs: algos.MACs},
		User:              u.User.Username(),
		Auth:              []ssh.AuthMethod{auth},
		HostKeyCallback:   verify,
		HostKeyAlgorithms: preferredHostKeys(verify, address, algos.HostKeys),
	}
	agentPort := agent.Port()
	if agentPort == "" {
		agentPort = "80"
		if agent.Scheme == "https" {
			agentPort = "443"
		}
	}
	target := net.JoinHostPort(agent.Hostname(), agentPort)
	// Serialize setup per host so simultaneous polls cannot exhaust login attempts.
	setup := make(chan struct{}, 1)
	var backoff sshBackoff
	return func(ctx context.Context, network, destination string) (net.Conn, error) {
		if network != "tcp" || destination != target {
			return nil, errors.New("SSH transport refused unexpected agent destination")
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		select {
		case setup <- struct{}{}:
			defer func() { <-setup }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if time.Now().Before(backoff.until) {
			return nil, fmt.Errorf("%w: retry delayed", errSSHVerification)
		}
		raw, err := (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, fmt.Errorf("SSH connection failed: %w", err)
		}
		// Cancellation must interrupt both the handshake and a stalled channel-open request.
		stop := context.AfterFunc(ctx, func() { raw.Close() })
		defer stop()
		deadline, _ := ctx.Deadline()
		if err := raw.SetDeadline(deadline); err != nil {
			raw.Close()
			return nil, err
		}
		conn, channels, requests, err := ssh.NewClientConn(raw, address, config)
		if err != nil {
			raw.Close()
			if ctx.Err() == nil {
				backoff.failed(time.Now())
			}
			// Fail closed for all handshake errors; none qualify for offline-skipping.
			return nil, fmt.Errorf("%w: %w", errSSHVerification, err)
		}
		backoff = sshBackoff{}
		client := ssh.NewClient(conn, channels, requests)
		channel, err := client.DialContext(ctx, "tcp", target)
		if err != nil {
			client.Close()
			var rejection *ssh.OpenChannelError
			if errors.As(err, &rejection) && rejection.Reason == ssh.Prohibited {
				return nil, fmt.Errorf("%w: forwarding prohibited", errSSHVerification)
			}
			return nil, fmt.Errorf("SSH agent forwarding failed: %w", err)
		}
		if !stop() || ctx.Err() != nil {
			client.Close()
			return nil, ctx.Err()
		}
		if err := raw.SetDeadline(time.Time{}); err != nil {
			client.Close()
			return nil, err
		}
		// One SSH session per HTTP connection lets HTTP pooling own reuse and reconnection.
		return &sshAgentConn{Conn: channel, client: client, raw: raw}, nil
	}, nil
}

type sshAgentConn struct {
	net.Conn
	client *ssh.Client
	raw    net.Conn
}

func (c *sshAgentConn) Close() error {
	return c.client.Close()
}

// SSH channels lack deadlines; this connection owns its underlying SSH socket.
func (c *sshAgentConn) SetDeadline(t time.Time) error      { return c.raw.SetDeadline(t) }
func (c *sshAgentConn) SetReadDeadline(t time.Time) error  { return c.raw.SetReadDeadline(t) }
func (c *sshAgentConn) SetWriteDeadline(t time.Time) error { return c.raw.SetWriteDeadline(t) }

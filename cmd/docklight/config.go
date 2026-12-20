package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"docklight/internal/imageupdates"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Addr, BaseURL, AdminPassword, DBPath string
	CookieSecure                         bool
	Hosts                                []Host
	Updates                              imageupdates.Config
	FleetInterval                        time.Duration
	HealthNotifications                  bool
	DiscoveryPrefix                      string
}
type Host struct {
	ID        string     `yaml:"id"`
	Name      string     `yaml:"name"`
	URL       string     `yaml:"url"`
	Token     string     `yaml:"token"`
	CAFile    string     `yaml:"ca_file"`
	AllowHTTP bool       `yaml:"allow_http"`
	Master    bool       `yaml:"master"`
	SSH       *SSHConfig `yaml:"ssh,omitempty"`
	client    *http.Client
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
func loadConfig() (Config, error) {
	c := Config{Addr: env("ADDR", ":8080"), BaseURL: "/" + strings.Trim(env("BASE_URL", "/"), "/"), AdminPassword: os.Getenv("ADMIN_PASSWORD"), DBPath: env("DB_PATH", "/data/sessions.db"), CookieSecure: env("COOKIE_SECURE", "false") == "true"}
	if c.AdminPassword == "" {
		return c, errors.New("ADMIN_PASSWORD is required")
	}
	if c.BaseURL != "/" {
		for _, segment := range strings.Split(strings.TrimPrefix(c.BaseURL, "/"), "/") {
			if !validID(segment) {
				return c, errors.New("BASE_URL must contain only letters, digits, hyphens and underscores")
			}
		}
	}
	f, err := os.Open(env("HOSTS_FILE", "/data/hosts.yml"))
	if err != nil {
		return c, err
	}
	defer f.Close()
	var hosts struct {
		Hosts []Host `yaml:"hosts"`
	}
	d := yaml.NewDecoder(io.LimitReader(f, 1<<20))
	d.KnownFields(true)
	if err = d.Decode(&hosts); err != nil {
		return c, err
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return c, errors.New("unexpected hosts configuration data")
	}
	c.Hosts = hosts.Hosts
	if err = configureHosts(c.Hosts); err != nil {
		return c, err
	}
	smtpFile, mqttFile := env("SMTP_FILE", "/data/smtp.yml"), env("MQTT_FILE", "/data/mqtt.yml")
	c.Updates, err = imageupdates.Load(env("IMAGE_UPDATES_ENABLED", "false"), env("IMAGE_UPDATES_INTERVAL", "6h"), smtpFile, mqttFile)
	if err != nil {
		return c, err
	}
	fleet, err := strconv.ParseBool(env("FLEET_ENABLED", "false"))
	if err != nil {
		return c, errors.New("invalid FLEET_ENABLED")
	}
	if fleet {
		c.FleetInterval, err = time.ParseDuration(env("FLEET_INTERVAL", "60s"))
		if err != nil || c.FleetInterval < 15*time.Second || c.FleetInterval > time.Hour {
			return c, errors.New("FLEET_INTERVAL must be between 15s and 1h")
		}
	}
	c.HealthNotifications, err = strconv.ParseBool(env("HEALTH_NOTIFICATIONS_ENABLED", "false"))
	if err != nil || c.HealthNotifications && !fleet {
		return c, errors.New("HEALTH_NOTIFICATIONS_ENABLED must be a boolean and requires FLEET_ENABLED when enabled")
	}
	discovery, err := strconv.ParseBool(env("HOME_ASSISTANT_DISCOVERY_ENABLED", "false"))
	if err != nil || discovery && !fleet {
		return c, errors.New("HOME_ASSISTANT_DISCOVERY_ENABLED must be a boolean and requires FLEET_ENABLED when enabled")
	}
	if !c.Updates.Enabled && (c.HealthNotifications || discovery) {
		if !c.HealthNotifications {
			smtpFile = ""
		}
		if err := c.Updates.LoadNotifications(smtpFile, mqttFile); err != nil {
			return c, err
		}
	}
	if discovery {
		c.DiscoveryPrefix = env("HOME_ASSISTANT_DISCOVERY_PREFIX", "homeassistant")
		if !validDiscoveryPrefix(c.DiscoveryPrefix) || c.Updates.MQTT.Broker == "" {
			return c, errors.New("Home Assistant discovery requires MQTT and a valid HOME_ASSISTANT_DISCOVERY_PREFIX")
		}
	}
	if c.HealthNotifications {
		if c.Updates.SMTP.Host == "" && c.Updates.MQTT.Broker == "" {
			return c, errors.New("health notifications require SMTP or MQTT")
		}
		if c.Updates.Enabled && c.Updates.MQTT.Topic == healthTopic {
			return c, errors.New("image updates and health notifications require different MQTT topics")
		}
	}
	if c.Updates.Enabled || fleet {
		master := false
		for _, host := range c.Hosts {
			master = master || host.Master
		}
		if !master {
			if fleet {
				return c, errors.New("fleet monitoring requires one master host")
			}
			return c, errors.New("image update checks require one master host")
		}
	}
	return c, nil
}
func validID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
func configureHosts(hosts []Host) error {
	if len(hosts) == 0 {
		return errors.New("at least one agent host is required")
	}
	seen := map[string]bool{}
	var masters []string
	for _, h := range hosts {
		if h.Master {
			masters = append(masters, h.ID)
		}
	}
	if len(masters) > 1 {
		return fmt.Errorf("invalid hosts.yml: only one host may have master: true; conflicting hosts: %s", strings.Join(masters, ", "))
	}
	for i := range hosts {
		h := &hosts[i]
		if !validID(h.ID) || seen[h.ID] || h.Name == "" || len(h.Token) < 32 || strings.ContainsAny(h.Token, "\r\n") {
			return errors.New("hosts require unique IDs, names and tokens of at least 32 characters")
		}
		seen[h.ID] = true
		u, err := url.Parse(h.URL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Path != "" && u.Path != "/" || u.Scheme != "https" && !(u.Scheme == "http" && (h.AllowHTTP || h.SSH != nil && net.ParseIP(u.Hostname()).IsLoopback())) {
			return fmt.Errorf("host %s requires HTTPS (or SSH to a loopback IP/explicit allow_http on isolated network), with no URL credentials/path/query", h.ID)
		}
		h.URL = strings.TrimRight(h.URL, "/")
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if h.CAFile != "" {
			pem, err := os.ReadFile(h.CAFile)
			if err != nil {
				return err
			}
			pool, err := x509.SystemCertPool()
			if err != nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return errors.New("invalid agent CA certificate")
			}
			tlsConfig.RootCAs = pool
		}
		transport := &http.Transport{TLSClientConfig: tlsConfig, ResponseHeaderTimeout: 35 * time.Second, IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 2}
		if h.SSH != nil {
			transport.TLSHandshakeTimeout = 10 * time.Second
			transport.DialContext, err = h.SSH.dialer(u)
			if err != nil {
				return fmt.Errorf("host %s: %w", h.ID, err)
			}
		}
		h.client = &http.Client{Timeout: 45 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return nil
}

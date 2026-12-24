package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"docklight/internal/imageupdates"
)

func TestHealthNotificationConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ADMIN_PASSWORD", "test")
	t.Setenv("HOSTS_FILE", filepath.Join(dir, "hosts.yml"))
	t.Setenv("MQTT_FILE", filepath.Join(dir, "mqtt.yml"))
	t.Setenv("SMTP_FILE", filepath.Join(dir, "smtp.yml"))
	t.Setenv("IMAGE_UPDATES_ENABLED", "false")
	t.Setenv("FLEET_ENABLED", "true")
	t.Setenv("HEALTH_NOTIFICATIONS_ENABLED", "true")
	if err := os.WriteFile(os.Getenv("HOSTS_FILE"), []byte("hosts:\n  - id: pi\n    name: Pi\n    master: true\n    url: https://pi\n    token: "+strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted notifications without a destination")
	}
	if err := os.WriteFile(os.Getenv("MQTT_FILE"), []byte("broker: ssl://mqtt.example:8883\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := loadConfig(); err != nil || c.Updates.Enabled || !c.HealthNotifications || c.Updates.MQTT.Broker == "" {
		t.Fatal("health-only MQTT configuration failed", err)
	}
	t.Setenv("FLEET_ENABLED", "false")
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted alerts without monitoring")
	}
}

func TestHealthDeliveryPersistsIndependentAcknowledgements(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	f.tick(t, "")
	f.host.Status = fleetOffline
	delete(f.verification.VerifiedHosts, "remote")
	delete(f.verification.Infos, "remote")
	f.verification.Errors["remote"] = errMaintenanceUnavailable.Error()
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	var subjects []string
	var messages []healthEvent
	failMQTT, failSMTP := true, false
	email := func(_ context.Context, subject, body string) error {
		if !strings.Contains(body, "remote") {
			t.Fatal("missing host in digest")
		}
		subjects = append(subjects, subject)
		if failSMTP {
			return errors.New("SMTP unavailable")
		}
		return nil
	}
	publish := func(_ context.Context, batch ...imageupdates.Publication) error {
		var e healthEvent
		if len(batch) != 1 || batch[0].Retain || batch[0].Topic != healthTopic || json.Unmarshal(batch[0].Payload, &e) != nil {
			t.Fatal("wrong publication")
		}
		messages = append(messages, e)
		if failMQTT {
			return errors.New("no PUBACK")
		}
		return nil
	}
	deliver := func() error { return f.deliverHealth(t.Context(), f.now, email, publish) }
	f.verification.Conflict = true
	if deliver() != nil || len(subjects)+len(messages) != 0 {
		t.Fatal("conflict did not pause delivery")
	}
	f.verification.Conflict = false
	f.verification.Errors["remote"] = errMaintenanceTLS.Error()
	if deliver() != nil || len(subjects)+len(messages) != 0 {
		t.Fatal("TLS error treated as offline")
	}
	f.verification.Errors["remote"] = errMaintenanceUnavailable.Error()
	if deliver() == nil || len(subjects) != 1 || len(messages) != 1 {
		t.Fatal("missing offline attempt")
	}
	failMQTT = false
	// Restart with the same database and newly verified master.
	f.App = &App{db: f.db, cfg: f.cfg, fleet: f.fleet, verification: f.verification, verifiedAt: f.verifiedAt}
	if deliver() != nil || deliver() != nil || len(subjects) != 1 || len(messages) != 2 || messages[0] != messages[1] || messages[0].Type != hostOffline {
		t.Fatal("attempt identity or channel acknowledgement lost")
	}
	f.host.Status = fleetOnline
	f.verification.VerifiedHosts["remote"] = true
	info := f.verification.Infos["remote"]
	info.HostID, info.State.NodeID = f.host.HostID, f.host.NodeID
	f.verification.Infos["remote"] = info
	delete(f.verification.Errors, "remote")
	f.tick(t, hostOffline)
	f.tick(t, "")
	failSMTP = true
	if deliver() == nil || len(messages) != 3 || messages[2].Type != "incident_resolved" || messages[2].Incident != messages[0].Incident {
		t.Fatal("missing MQTT recovery despite SMTP failure")
	}
	failSMTP = false
	if deliver() != nil || deliver() != nil || len(subjects) != 3 || len(messages) != 3 || subjects[2] != "Recovered: Agent offline" {
		t.Fatal("retried the wrong channel")
	}
}

func TestHealthDeliveryRechecksFleetAfterEachSend(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, unhealthy)
	f.c.Diagnostics.Health = "healthy"
	f.tick(t, unhealthy)
	recovered := f.tick(t, "").History[0]
	normal := f.cfg.Hosts[1].client.Transport
	mails := 0
	var messages []string
	email := func(context.Context, string, string) error {
		mails++
		// A new fleet poll sees an authentication failure before maintenance catches up.
		failImageHost(f.App, 1, "authentication")
		f.collectFleet(t.Context())
		return nil
	}
	publish := func(_ context.Context, batch ...imageupdates.Publication) error {
		var event healthEvent
		if err := json.Unmarshal(batch[0].Payload, &event); err != nil {
			return err
		}
		messages = append(messages, event.ID)
		if len(messages) == 1 {
			failImageHost(f.App, 1, "tls")
			f.collectFleet(t.Context())
		}
		return nil
	}
	for _, want := range []int{0, 1, 2} {
		f.cfg.Hosts[1].client.Transport = normal
		f.collectFleet(t.Context())
		if err := f.deliverHealth(t.Context(), time.Now(), email, publish); err != nil || mails != 1 || len(messages) != want {
			t.Fatalf("want one digest and %d events, got %d and %v: %v", want, mails, messages, err)
		}
	}
	if messages[0] != recovered.ID+":open" || messages[1] != recovered.ID+":resolved" {
		t.Fatal("retry changed event identity or order", messages)
	}
}

func TestHealthRetirementDuringDelivery(t *testing.T) {
	for _, channel := range []string{"SMTP", "MQTT", "before commit", "failed commit"} {
		t.Run(channel, func(t *testing.T) {
			f := incidentApp(t)
			f.cfg.HealthNotifications = true
			f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
			f.c.Diagnostics.Health = "unhealthy"
			f.tick(t, "")
			f.tick(t, unhealthy)
			f.c.Diagnostics.Health = "healthy"
			f.tick(t, unhealthy)
			recovered := f.tick(t, "").History[0]
			f.c.Diagnostics.Health = "unhealthy"
			f.tick(t, "")
			f.tick(t, unhealthy)
			retire := func() {
				f.c.ID = "replacement"
				if channel == "before commit" {
					return
				}
				if channel == "failed commit" {
					if _, err := f.db.Exec(`CREATE TRIGGER block_health BEFORE INSERT ON maintenance
						WHEN NEW.key = 'health' BEGIN SELECT RAISE(FAIL, 'disk unavailable'); END`); err != nil {
						t.Fatal(err)
					}
					if f.sample() == nil {
						t.Fatal("expected retirement write to fail")
					}
					return
				}
				f.tick(t, "")
			}
			mails := 0
			var sent []string
			err := f.deliverHealth(t.Context(), f.now.Add(time.Minute), func(context.Context, string, string) error {
				mails++
				if channel != "MQTT" {
					retire()
				}
				return nil
			}, func(_ context.Context, batch ...imageupdates.Publication) error {
				var e healthEvent
				if err := json.Unmarshal(batch[0].Payload, &e); err != nil {
					return err
				}
				sent = append(sent, e.ID)
				if channel == "MQTT" && len(sent) == 1 {
					retire()
				}
				return nil
			})
			if err != nil || mails != 1 || len(sent) != 2 || sent[0] != recovered.ID+":open" || sent[1] != recovered.ID+":resolved" {
				t.Fatal("expected only the retained incident after retirement", mails, sent, err)
			}
		})
	}
}

func TestHealthOfflineAfterDelayedStartup(t *testing.T) {
	for _, mode := range []string{"missing checkpoint", "fresh snapshot during retry", "snapshot before retry", "offline during retry"} {
		t.Run(mode, func(t *testing.T) {
			f := delayedStartup(t, mode)
			f.cfg.HealthNotifications = true
			f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
			f.tick(t, "")
			for range 2 {
				f.collectFleet(t.Context())
				if err := f.sample(); err != nil {
					t.Fatal(err)
				}
			}
			checkOfflineDelivery(t, f, "remote")
		})
	}
}

func TestHealthOfflineRetryAfterDelayedBindingRestore(t *testing.T) {
	t.Run("unchanged", func(t *testing.T) { checkDelayedOfflineRetry(t, false) })
	t.Run("reused generation", func(t *testing.T) { checkDelayedOfflineRetry(t, true) })
}

func checkDelayedOfflineRetry(t *testing.T, collision bool) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval, a.cfg.HealthNotifications = time.Minute, true
	a.cfg.Updates.SMTP.Host, a.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	a.checkMaster(t.Context(), false)
	old := maps.Clone(a.lastAgents)
	agents[1].mu.Lock()
	agents[1].info.HostID = "replacement"
	agents[1].mu.Unlock()
	a.checkMaster(t.Context(), false)
	a.collectFleet(t.Context())
	f := &incidentFixture{App: a, now: time.Now().UTC()}
	f.tick(t, "")
	normal := a.cfg.Hosts[1].client.Transport
	failImageHost(a, 1, "offline")
	f.checkMaster(t.Context(), false)
	f.collectFleet(t.Context())
	f.tick(t, "")
	f.tick(t, "")
	pending := f.tick(t, hostOffline)
	// Only the older maintenance checkpoint is readable at startup.
	if err := f.maintenanceValue("health_agents", old); err != nil {
		t.Fatal(err)
	}
	if err := f.maintenanceValue("health", "unreadable"); err != nil {
		t.Fatal(err)
	}
	f.restartUI(t)
	if collision {
		f.cfg.Hosts[1].client.Transport = normal
		for _, docker := range []string{old["remote"].Docker, "replacement"} {
			agents[1].mu.Lock()
			agents[1].info.HostID = docker
			agents[1].mu.Unlock()
			f.checkMaster(t.Context(), false)
		}
		failImageHost(f.App, 1, "offline")
	}
	f.checkMaster(t.Context(), false)
	f.collectFleet(t.Context())
	if err := f.maintenanceValue("health", pending); err != nil {
		t.Fatal(err)
	}
	f.collectFleet(t.Context())
	if collision {
		// Delivery can run before the incident writer has retired the old binding.
		var emails, publications int
		err := f.deliverHealth(t.Context(), time.Now(), func(context.Context, string, string) error {
			emails++
			return nil
		}, func(context.Context, ...imageupdates.Publication) error {
			publications++
			return nil
		})
		if err != nil || emails != 0 || publications != 0 {
			t.Fatal("old outage authorized by a reused generation", emails, publications, err)
		}
		f.tick(t, hostOffline)
		f.cfg.Hosts[1].client.Transport = normal
		f.checkMaster(t.Context(), false)
		f.collectFleet(t.Context())
	}
	f.tick(t, hostOffline)
	checkOfflineDelivery(t, f, "remote")
}

func TestHealthOfflineUsesCurrentAgentAlias(t *testing.T) {
	for _, status := range []string{fleetOffline, fleetUnavailable} {
		t.Run(status, func(t *testing.T) {
			f := incidentApp(t)
			f.cfg.HealthNotifications = true
			f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
			f.fleet[0].FleetSnapshot = f.host.FleetSnapshot
			f.verification.Infos["main"] = f.verification.Infos["remote"]
			f.tick(t, "")
			f.fleet[0].Status = fleetOffline
			info := f.verification.Infos["remote"]
			info.State.NodeID, f.host.NodeID = "new-agent", "new-agent"
			f.verification.Infos["remote"] = info
			f.tick(t, "")
			f.fleet[0].Status, f.host.Status = status, fleetOffline
			f.tick(t, "")
			f.tick(t, "")
			f.tick(t, hostOffline)
			checkOfflineDelivery(t, f, "remote")
		})
	}
}

func TestHealthOfflineRetryAfterAliasMovesBetweenPolls(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.MQTT.Broker = "ssl://mqtt.example:8883"
	f.addAlias()
	f.tick(t, "")
	f.fleet[1].Status, f.fleet[2].Status = fleetOffline, fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	// Maintenance saw the first route move, then both routes lost connectivity.
	f.lastAgents["remote"] = fleetAgent{Docker: "new-daemon", Node: "new-agent"}
	for _, id := range []string{"remote", "alias"} {
		delete(f.verification.Infos, id)
		delete(f.verification.VerifiedHosts, id)
		f.verification.Errors[id] = errMaintenanceUnavailable.Error()
	}
	var sent []string
	publish := func(_ context.Context, batch ...imageupdates.Publication) error {
		var event healthEvent
		if err := json.Unmarshal(batch[0].Payload, &event); err != nil {
			return err
		}
		sent = append(sent, event.Host)
		return nil
	}
	if err := f.deliverHealth(t.Context(), f.now, nil, publish); err != nil || strings.Join(sent, ",") != "alias" {
		t.Fatal("moved alias prevented delivery through the surviving route", sent, err)
	}
}

func TestHealthOfflineAfterAliasRegistrationFails(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	f.addAlias()
	f.tick(t, "")
	// Maintenance sees a different agent on remote, but its registration fails.
	f.verification.Infos["remote"] = f.verification.Infos["main"]
	delete(f.verification.VerifiedHosts, "remote")
	delete(f.verification.Infos, "alias")
	delete(f.verification.VerifiedHosts, "alias")
	f.verification.Errors["alias"] = errMaintenanceUnavailable.Error()
	f.fleet[1].Status, f.fleet[2].Status = fleetUnverified, fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	checkOfflineDelivery(t, f, "alias")
}

func TestHealthOfflineAfterAliasAddressChange(t *testing.T) {
	for failure, err := range map[string]error{
		"tls":         errMaintenanceTLS,
		"unavailable": maintenanceHTTPError{502},
		"unsupported": maintenanceHTTPError{404},
	} {
		t.Run(failure, func(t *testing.T) { checkOfflineAfterAddressChange(t, failure, err) })
	}
}

func checkOfflineAfterAddressChange(t *testing.T, failure string, verificationErr error) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	f.addAlias()
	f.tick(t, "")
	// Maintenance reached the new address once, but it never supplied a snapshot.
	f.cfg.Hosts[2].URL, f.cfg.Hosts[2].client = "https://new.example", &http.Client{}
	failImageHost(f.App, 2, "unavailable")
	f.fleet, f.tracker = nil, incidentTracker{}
	failImageHost(f.App, 1, "offline")
	f.collectFleet(t.Context())
	f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
	f.tick(t, "")
	for _, id := range []string{"remote", "alias"} {
		delete(f.verification.Infos, id)
		delete(f.verification.VerifiedHosts, id)
	}
	f.verification.Errors["remote"] = errMaintenanceUnavailable.Error()
	f.verification.Errors["alias"] = maintenanceVerificationError(verificationErr)
	failImageHost(f.App, 2, failure)
	for _, want := range []string{"", "", hostOffline} {
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		f.tick(t, want)
	}
	checkOfflineDelivery(t, f, "remote")
}

func TestHealthOfflineChoosesEligibleAlias(t *testing.T) {
	for _, id := range []string{"remote", "alias"} {
		t.Run(id, func(t *testing.T) {
			f := incidentApp(t)
			f.cfg.HealthNotifications = true
			f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
			f.addAlias()
			f.tick(t, "")
			for _, route := range []string{"remote", "alias"} {
				delete(f.verification.Infos, route)
				delete(f.verification.VerifiedHosts, route)
				f.verification.Errors[route] = errMaintenanceTLS.Error()
			}
			f.fleet[1].Status, f.fleet[2].Status = fleetOffline, fleetOffline
			f.tick(t, "")
			f.tick(t, "")
			f.tick(t, hostOffline)
			// A maintenance TLS failure disqualifies only that route.
			f.verification.Errors[id] = errMaintenanceUnavailable.Error()
			checkOfflineDelivery(t, f, id)
		})
	}
}

func checkOfflineDelivery(t *testing.T, f *incidentFixture, id string) {
	t.Helper()
	host, err := f.App.host(id)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	var events []healthEvent
	for range 2 {
		err := f.deliverHealth(t.Context(), f.now, func(_ context.Context, _, body string) error {
			bodies = append(bodies, body)
			return nil
		}, func(_ context.Context, batch ...imageupdates.Publication) error {
			var e healthEvent
			if err := json.Unmarshal(batch[0].Payload, &e); err != nil {
				return err
			}
			events = append(events, e)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], host.Name+": Agent offline") ||
		len(events) != 1 || events[0].Host != id || events[0].Type != hostOffline || events[0].Kind != hostOffline {
		t.Fatal("expected one outage per channel on the surviving alias", bodies, events)
	}
}

func TestHealthOfflineRetryAfterIdentityReverts(t *testing.T) {
	for _, mode := range []string{"same process", "restart before poll", "Fleet only"} {
		t.Run(mode, func(t *testing.T) { checkOfflineRetryAfterRevert(t, mode) })
	}
}

func checkOfflineRetryAfterRevert(t *testing.T, mode string) {
	a, agents, _ := maintenanceApp(t)
	a.cfg.FleetInterval, a.cfg.HealthNotifications = time.Minute, true
	a.cfg.Updates.SMTP.Host, a.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	info := a.checkMaster(t.Context(), false).Infos["remote"]
	a.collectFleet(t.Context())
	f := &incidentFixture{App: a, now: time.Now().UTC()}
	f.tick(t, "")
	a.fleet[1].Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	// Either Fleet or maintenance sees the move and return before delivery retries.
	for _, id := range []string{"different-daemon", info.HostID} {
		agents[1].mu.Lock()
		agents[1].info.HostID = id
		agents[1].mu.Unlock()
		if mode == "Fleet only" {
			a.collectFleet(t.Context())
			f.tick(t, hostOffline)
		} else {
			a.checkMaster(t.Context(), false)
		}
	}
	if mode == "restart before poll" {
		normal := a.cfg.Hosts[1].client.Transport
		failImageHost(a, 1, "offline")
		f.restartUI(t)
		a = f.App
		a.checkMaster(t.Context(), false)
		a.collectFleet(t.Context())
		f.tick(t, hostOffline)
		a.cfg.Hosts[1].client.Transport = normal
	}
	var sent int
	if err := a.deliverHealth(t.Context(), f.now, func(context.Context, string, string) error {
		sent++
		return nil
	}, func(context.Context, ...imageupdates.Publication) error {
		sent++
		return nil
	}); err != nil || sent != 0 {
		t.Fatal("sent a pending outage without a fresh snapshot", sent, err)
	}
	a.checkMaster(t.Context(), false)
	a.collectFleet(t.Context())
	f.tick(t, hostOffline)
	checkOfflineDelivery(t, f, "remote")
}

func TestHealthOfflineRetryAfterFailedReplacementSnapshot(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.MQTT.Broker = "ssl://mqtt.example:8883"
	f.tick(t, "")
	f.host.Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	f.tick(t, hostOffline)
	original := f.verification.Infos["remote"]
	replacement := original
	replacement.State.NodeID = "replacement"
	f.verification.Infos["remote"] = replacement
	normal := f.cfg.Hosts[1].client.Transport
	failImageHost(f.App, 1, "offline")
	poll := func() {
		t.Helper()
		f.collectFleet(t.Context())
		f.fleet[0].Containers[0].Diagnostics.Health = "healthy"
		f.tick(t, hostOffline)
	}
	poll()
	delete(f.verification.Infos, "remote")
	delete(f.verification.VerifiedHosts, "remote")
	f.verification.Errors["remote"] = errMaintenanceUnavailable.Error()
	sent := 0
	deliver := func() {
		t.Helper()
		if err := f.deliverHealth(t.Context(), f.now, nil, func(context.Context, ...imageupdates.Publication) error {
			sent++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		poll()
		deliver()
		if sent != 0 {
			t.Fatal("old outage sent after a different agent was verified")
		}
		f.fleet, f.tracker = nil, incidentTracker{}
	}
	f.verification.Infos["remote"], f.verification.VerifiedHosts["remote"] = original, true
	delete(f.verification.Errors, "remote")
	f.cfg.Hosts[1].client.Transport = normal
	poll()
	deliver()
	if sent != 1 {
		t.Fatal("original agent did not resume pending delivery")
	}
}

func TestHealthMQTTFailureDoesNotBlockOtherIncidents(t *testing.T) {
	for _, failure := range []string{"rejected", "budget exhausted"} {
		t.Run(failure, func(t *testing.T) {
			f := incidentApp(t)
			f.cfg.HealthNotifications = true
			f.cfg.Updates.MQTT.Broker = "ssl://mqtt.example:8883"
			f.c.Diagnostics.Health = "unhealthy"
			f.tick(t, "")
			f.tick(t, unhealthy)
			f.c.Diagnostics.Health = "healthy"
			f.tick(t, unhealthy)
			first := f.tick(t, "").History[0]
			f.c.Diagnostics.Health = "unhealthy"
			f.tick(t, "")
			f.tick(t, unhealthy)

			reject := true
			var delivered []healthEvent
			deliver := func() error {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				return f.deliverHealth(ctx, f.now, nil, func(_ context.Context, batch ...imageupdates.Publication) error {
					var e healthEvent
					if err := json.Unmarshal(batch[0].Payload, &e); err != nil {
						t.Fatal(err)
					}
					if reject && e.ID == first.ID+":open" {
						if failure == "budget exhausted" {
							cancel()
						}
						return errors.New("no PUBACK")
					}
					delivered = append(delivered, e)
					return nil
				})
			}
			if deliver() == nil || deliver() == nil {
				t.Fatal("publish failure hidden")
			}
			if len(delivered) != 1 || delivered[0].Incident == first.ID {
				t.Fatal("unrelated alert starved or recovery overtook its opening", delivered)
			}
			reject = false
			if err := deliver(); err != nil || len(delivered) != 3 || delivered[1].ID != first.ID+":open" || delivered[2].ID != first.ID+":resolved" {
				t.Fatal("missing or out-of-order retry", delivered, err)
			}
		})
	}
}

func TestHealthDeliverySurvivesAcknowledgementWriteFailure(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.SMTP.Host, f.cfg.Updates.MQTT.Broker = "smtp.example", "ssl://mqtt.example:8883"
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, unhealthy)
	block := func() {
		t.Helper()
		if _, err := f.db.Exec(`CREATE TRIGGER IF NOT EXISTS block_ack BEFORE INSERT ON maintenance
			WHEN NEW.key = 'health_ack' BEGIN SELECT RAISE(FAIL, 'disk unavailable'); END`); err != nil {
			t.Fatal(err)
		}
	}
	mails, messages := 0, 0
	deliver := func() error {
		return f.deliverHealth(t.Context(), f.now, func(context.Context, string, string) error {
			mails++
			block()
			return nil
		}, func(context.Context, ...imageupdates.Publication) error {
			messages++
			block()
			return nil
		})
	}
	for _, wantMessages := range []int{0, 1} {
		if deliver() == nil || deliver() == nil || mails != 1 || messages != wantMessages {
			t.Fatalf("delivery continued before saving acknowledgement: %d emails, %d messages", mails, messages)
		}
		if _, err := f.db.Exec(`DROP TRIGGER block_ack`); err != nil {
			t.Fatal(err)
		}
	}
	if err := deliver(); err != nil {
		t.Fatal(err)
	}
	f.App = &App{db: f.db, cfg: f.cfg, fleet: f.fleet, verification: f.verification, verifiedAt: f.verifiedAt}
	if err := deliver(); err != nil || mails != 1 || messages != 1 {
		t.Fatal("acknowledgements did not survive restart", mails, messages, err)
	}
}

func TestHealthRetryAfterAliasFailover(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.MQTT.Broker = "ssl://mqtt.example:8883"
	f.fleet[1].FleetSnapshot = f.fleet[0].FleetSnapshot
	f.verification.Infos["remote"] = f.verification.Infos["main"]
	check := f.fleet[0].Containers[0].Diagnostics
	check.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, unhealthy)
	check.Health = "healthy"
	f.tick(t, unhealthy)
	f.tick(t, "")
	// Both events are still pending when the original route stops responding.
	f.fleet[0].Status = fleetOffline
	f.tick(t, "")
	var events []string
	publish := func(_ context.Context, batch ...imageupdates.Publication) error {
		var event healthEvent
		if err := json.Unmarshal(batch[0].Payload, &event); err != nil {
			return err
		}
		events = append(events, event.Type)
		return nil
	}
	if err := f.deliverHealth(t.Context(), f.now, nil, publish); err != nil || strings.Join(events, ",") != "container_unhealthy,incident_resolved" {
		t.Fatal("alias failover stranded pending events", events, err)
	}
}

func TestHealthPendingOfflineWaitsForVerification(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.MQTT.Broker = "ssl://mqtt.example:8883"
	f.tick(t, "")
	original := f.verification.Infos["remote"]
	delete(f.verification.VerifiedHosts, "remote")
	delete(f.verification.Infos, "remote")
	f.verification.Errors["remote"] = errMaintenanceUnavailable.Error()
	f.host.Status = fleetOffline
	f.tick(t, "")
	f.tick(t, "")
	pending := f.tick(t, hostOffline)
	var sent []string
	deliver := func() {
		t.Helper()
		err := f.deliverHealth(t.Context(), f.now, nil, func(_ context.Context, batch ...imageupdates.Publication) error {
			var event healthEvent
			if err := json.Unmarshal(batch[0].Payload, &event); err != nil {
				return err
			}
			sent = append(sent, event.ID)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// A maintenance-only identity can belong to a replacement on the same daemon.
	f.host.NodeID = "replacement"
	f.tick(t, hostOffline)
	deliver()
	if len(sent) != 0 {
		t.Fatal("sent the offline event for a different agent")
	}
	f.host.NodeID = original.State.NodeID
	f.cfg.Hosts[1].URL = "https://new.example"
	f.tracker = incidentTracker{}
	f.tick(t, hostOffline)
	deliver()
	if len(sent) != 0 {
		t.Fatal("sent before verifying the new endpoint")
	}
	f.host.Status = fleetOnline
	f.verification.Infos["remote"], f.verification.VerifiedHosts["remote"] = original, true
	delete(f.verification.Errors, "remote")
	f.tick(t, hostOffline)
	deliver()
	deliver()
	for _, i := range pending.Active {
		if len(sent) != 1 || sent[0] != i.ID+":open" {
			t.Fatal("expected the original pending event exactly once", sent)
		}
	}
}

func TestHealthRetryAfterRouteReuse(t *testing.T) {
	f := incidentApp(t)
	f.cfg.HealthNotifications = true
	f.cfg.Updates.MQTT.Broker = "ssl://mqtt.example:8883"
	f.c.Diagnostics.Health = "unhealthy"
	f.tick(t, "")
	f.tick(t, unhealthy)
	f.c.Diagnostics.Health = "healthy"
	f.tick(t, unhealthy)
	recovered := f.tick(t, "").History[0]
	var events []healthEvent
	publish := func(_ context.Context, batch ...imageupdates.Publication) error {
		var event healthEvent
		if err := json.Unmarshal(batch[0].Payload, &event); err != nil {
			return err
		}
		events = append(events, event)
		return nil
	}
	deliver := func() error { return f.deliverHealth(t.Context(), f.now, nil, publish) }

	// Same Docker daemon, different agent. Do not send the old recovery.
	original := f.verification.Infos["remote"]
	replacement := original
	replacement.State.NodeID = "replacement"
	f.verification.Infos["remote"], f.host.NodeID = replacement, replacement.State.NodeID
	f.tick(t, "")
	if err := deliver(); err != nil || len(events) != 0 {
		t.Fatal("delivered a previous agent's events for its replacement", err)
	}
	// The original agent is verified again under a new configured ID.
	f.cfg.Hosts[1].ID, f.host.ID, f.host.NodeID = "backup", "backup", original.State.NodeID
	delete(f.verification.Infos, "remote")
	delete(f.verification.VerifiedHosts, "remote")
	f.verification.Infos["backup"], f.verification.VerifiedHosts["backup"] = original, true
	f.tick(t, "")
	if err := deliver(); err != nil || len(events) != 2 || events[0].ID != recovered.ID+":open" ||
		events[1].ID != recovered.ID+":resolved" || events[1].Host != "backup" {
		t.Fatal("verified alias did not resume pending delivery", events, err)
	}
}

package management

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"docklight/internal/buildinfo"
)

const FleetSnapshotVersion = 1

// FleetSnapshot deliberately excludes job output, Docker labels and probe output.
type FleetSnapshot struct {
	Version                          int
	HostID, Hostname, NodeID, Commit string
	Busy                             bool
	LastOperation                    string
	Containers                       []FleetContainer
}

type FleetContainer struct {
	ID, Name, Image, ImageID, Project, Service, State string
	OneOff, Excluded                                  bool
	Diagnostics                                       *ContainerDiagnostics
}

func (e *Engine) fleetSnapshot(ctx context.Context) (FleetSnapshot, error) {
	info, err := e.capture(ctx, "info", "--format", "{{.ID}} {{.Name}}")
	if err != nil {
		return FleetSnapshot{}, err
	}
	id, name, _ := strings.Cut(strings.TrimSpace(info), " ")
	if id == "" || name == "" || strings.ContainsAny(name, "\r\n") {
		return FleetSnapshot{}, errors.New("invalid Docker host identity")
	}
	containers, err := e.containers(ctx)
	if err != nil {
		return FleetSnapshot{}, err
	}
	snapshot := FleetSnapshot{Version: FleetSnapshotVersion, HostID: id, Hostname: name, Commit: buildinfo.Commit,
		Containers: make([]FleetContainer, 0, len(containers))}
	for _, c := range containers {
		labels := c.Config.Labels
		snapshot.Containers = append(snapshot.Containers, FleetContainer{
			ID: c.ID, Name: strings.TrimPrefix(c.Name, "/"), Image: c.imageReference(), ImageID: c.Image,
			Project: labels[ProjectLabel], Service: labels[ServiceLabel], State: c.State.Status,
			OneOff: c.oneOff(), Diagnostics: c.diagnostics(),
			Excluded: labels[RoleLabel] == "updater" || strings.EqualFold(labels["io.docklight.monitor"], "false"),
		})
	}
	return snapshot, nil
}

func (s *Server) fleet(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	_, before, busy := s.fleetActivity()
	snapshot, err := s.Engine.fleetSnapshot(ctx)
	if err != nil {
		http.Error(w, "Fleet snapshot unavailable", http.StatusBadGateway)
		return
	}
	snapshot.NodeID, snapshot.LastOperation, snapshot.Busy = s.fleetActivity()
	// A stop can finish after Docker sampled the container but before inspect returns.
	snapshot.Busy = busy || snapshot.Busy || before != snapshot.LastOperation
	writeJSON(w, snapshot)
}

func (s *Server) fleetActivity() (node, operation string, busy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last *storedJob
	for _, j := range s.jobs {
		if j.Action.Kind == "container" && (last == nil || newerJob(j.Job, last.Job)) {
			last = j
		}
	}
	if last != nil {
		operation = last.ID
	}
	busy = s.activeJobs() || s.maintenance.Run != "" && s.maintenance.Lease > time.Now().Unix()
	return s.maintenance.NodeID, operation, busy
}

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
			ID: c.ID, Name: strings.TrimPrefix(c.Name, "/"), Image: c.Config.Image, ImageID: c.Image,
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
	snapshot, err := s.Engine.fleetSnapshot(ctx)
	if err != nil {
		http.Error(w, "Fleet snapshot unavailable", http.StatusBadGateway)
		return
	}
	s.mu.Lock()
	snapshot.NodeID = s.maintenance.NodeID
	snapshot.Busy = s.activeJobs() || s.maintenance.Run != "" && s.maintenance.Lease > time.Now().Unix()
	// A short operation may have started and finished between two polls.
	var last *storedJob
	for _, j := range s.jobs {
		if j.Action.Kind == "container" && (last == nil || newerJob(j.Job, last.Job)) {
			last = j
		}
	}
	if last != nil {
		snapshot.LastOperation = last.ID
	}
	s.mu.Unlock()
	writeJSON(w, snapshot)
}

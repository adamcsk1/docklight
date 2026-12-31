// Package management implements Docklight's fixed, authenticated host API.
package management

import "time"

type Container struct {
	ID                  string
	Name                string
	Image               string
	ImageID             string
	State               string
	Project             string
	Service             string
	OneOff              bool `json:",omitempty"`
	AutoRemove          bool `json:",omitempty"`
	InfiniteStopTimeout bool `json:",omitempty"`
	Protected           bool
	ComposeAvailable    bool
	Buildable           bool
	BuildError          string
	Rollback            *RollbackTarget       `json:",omitempty"`
	Diagnostics         *ContainerDiagnostics `json:",omitempty"`
	HostNetwork         bool                  `json:",omitempty"`
	Ports               map[string][]string   `json:",omitempty"` // Container port/protocol to host bindings and routed publications.
}

// RollbackTarget identifies the retained image and the exact replica set shown for confirmation.
type RollbackTarget struct {
	ImageID, Selection string
}

// ContainerDiagnostics is absent on older agents. Docker probe output stays on the host.
type ContainerDiagnostics struct {
	Health                string
	RestartCount          int
	StartedAt, FinishedAt time.Time `json:",omitzero"`
	ExitCode              *int      `json:",omitempty"`
	OOMKilled             bool
}

type Resource struct {
	ID        string
	Name      string
	Kind      string
	UsedBy    []string
	Protected bool
}

// InactiveRetention identifies one unchanged recovery record without a service replica.
type InactiveRetention struct {
	ID     string
	Name   string
	Images []string
	key    string
}

type Inventory struct {
	Commit            string
	RetentionError    string              `json:",omitempty"`
	InactiveRetention []InactiveRetention `json:",omitempty"`
	Capabilities      Capabilities        `json:",omitzero"`
	Containers        []Container
	Resources         []Resource
}

// Capabilities advertises optional agent operations. Older agents omit it.
type Capabilities struct {
	Restart bool
	Logs    bool
}

type Action struct {
	Kind              string `json:"kind"`
	ID                string `json:"id"`
	Operation         string `json:"operation"`
	Scope             string `json:"scope"`
	Confirmed         bool   `json:"confirmed"`
	RollbackSelection string `json:"rollback_selection,omitempty"`
}

type Job struct {
	ID      string
	Action  Action
	Status  string
	Output  string
	Started string
}

// MasterClaim identifies an installation, not an authentication credential.
type MasterClaim struct {
	Coordinator string
	Master      string
	Name        string
}

type MaintenanceRequest struct {
	Operation string
	Claim     MasterClaim
	Run       string
	Confirmed bool
}

type MaintenanceState struct {
	NodeID string
	Owner  MasterClaim
	Run    string
	Lease  int64
}

type UpdateTarget struct {
	ID, Service, Role, Name, Image, Commit, State, Health, Error string
	ServiceName                                                  string // Display only; Service identifies the Compose configuration and service.
	Self                                                         bool
}

type MaintenanceInfo struct {
	Version        int
	HostID, Commit string
	State          MaintenanceState
	Busy           bool
	Targets        []UpdateTarget
}

const (
	ProjectLabel         = "com.docker.compose.project"
	ServiceLabel         = "com.docker.compose.service"
	OneOffLabel          = "com.docker.compose.oneoff"
	WorkingDirLabel      = "com.docker.compose.project.working_dir"
	FilesLabel           = "com.docker.compose.project.config_files"
	EnvironmentFileLabel = "com.docker.compose.project.environment_file"
	RoleLabel            = "io.docklight.role"
)

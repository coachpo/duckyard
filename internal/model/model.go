package model

import (
	"time"

	"duckyard/internal/apppackage"
)

const (
	MaxTaskBodyBytes      = 8 << 20
	MaxHeartbeatBodyBytes = 8 << 20
)

type Resources struct {
	CPUCores      int      `json:"cpuCores,omitempty"`
	CPUPercent    *float64 `json:"cpuPercent,omitempty"`
	MemoryTotal   uint64   `json:"memoryTotal,omitempty"`
	MemoryUsed    *uint64  `json:"memoryUsed,omitempty"`
	DiskTotal     uint64   `json:"diskTotal,omitempty"`
	DiskAvailable uint64   `json:"diskAvailable,omitempty"`
}

type Host struct {
	ID                       string            `json:"id"`
	Name                     string            `json:"name"`
	ConnectionStatus         string            `json:"connectionStatus"`
	RuntimeStatus            string            `json:"runtimeStatus"`
	ManagementStatus         string            `json:"managementStatus"`
	RuntimeDetail            string            `json:"runtimeDetail,omitempty"`
	LastSeen                 *time.Time        `json:"lastSeen,omitempty"`
	AgentVersion             string            `json:"agentVersion,omitempty"`
	Architecture             string            `json:"architecture,omitempty"`
	OS                       string            `json:"os,omitempty"`
	TerminalSupported        bool              `json:"terminalSupported,omitempty"`
	ManagedStartupSupported  bool              `json:"managedStartupSupported,omitempty"`
	DataInheritanceSupported bool              `json:"dataInheritanceSupported,omitempty"`
	Resources                Resources         `json:"resources"`
	Labels                   map[string]string `json:"labels"`
}

type Instance struct {
	ID               string                   `json:"id"`
	PackageID        string                   `json:"packageId"`
	PackageVersion   string                   `json:"packageVersion"`
	HostID           string                   `json:"hostId"`
	DeploymentID     string                   `json:"deploymentId"`
	ComposeProject   string                   `json:"composeProject"`
	Generation       int64                    `json:"deploymentGeneration"`
	DesiredState     string                   `json:"desiredState"`
	ObservedState    string                   `json:"observedState"`
	Health           string                   `json:"health"`
	Services         []ServiceReport          `json:"services,omitempty"`
	CurrentReleaseID string                   `json:"currentReleaseId"`
	Revision         int64                    `json:"revision"`
	Config           map[string]any           `json:"config"`
	ConfigFields     []apppackage.ConfigField `json:"configFields"`
	SecretKeys       []string                 `json:"configuredSecrets"`
	OperationStatus  string                   `json:"operationStatus,omitempty"`
	OperationID      string                   `json:"operationId,omitempty"`
	Ports            []PublishedPort          `json:"ports,omitzero"`
	PendingPorts     []PublishedPort          `json:"pendingPorts,omitempty"`
	UpdatedAt        time.Time                `json:"updatedAt"`
}

// PublishedPort is a host binding in an instance release.
type PublishedPort struct {
	Service string `json:"service"`
	apppackage.Port
}

type Deployment struct {
	ID             string `json:"id"`
	InstanceID     string `json:"instanceId"`
	HostID         string `json:"hostId"`
	ComposeProject string `json:"composeProject"`
	Generation     int64  `json:"deploymentGeneration"`
}

type Operation struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	InstanceID string            `json:"instanceId"`
	HostID     string            `json:"hostId"`
	Generation int64             `json:"deploymentGeneration"`
	Status     string            `json:"status"`
	Phase      string            `json:"phase"`
	ErrorCode  string            `json:"errorCode,omitempty"`
	Error      string            `json:"error,omitempty"`
	Failure    *OperationFailure `json:"failure,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	StartedAt  *time.Time        `json:"startedAt,omitempty"`
	FinishedAt *time.Time        `json:"finishedAt,omitempty"`
}

type OperationEvent struct {
	Generation int64             `json:"deploymentGeneration"`
	Phase      string            `json:"phase"`
	Message    string            `json:"message,omitempty"`
	Failure    *OperationFailure `json:"failure,omitempty"`
	At         time.Time         `json:"at"`
}

type Task struct {
	OperationID          string            `json:"operationId"`
	Type                 string            `json:"type"`
	Deployment           Deployment        `json:"deployment"`
	ReleaseID            string            `json:"releaseId"`
	DesiredState         string            `json:"desiredState"`
	Plan                 apppackage.Plan   `json:"plan"`
	Secrets              map[string]string `json:"secrets,omitempty"`
	InheritDeploymentIDs []string          `json:"inheritDeploymentIds,omitempty"`
}

type LogLine struct {
	Service string `json:"service"`
	Line    string `json:"line"`
}

type ServiceReport struct {
	Service  string `json:"service"`
	Init     bool   `json:"init,omitempty"`
	State    string `json:"state"`
	Health   string `json:"health,omitempty"`
	ExitCode *int   `json:"exitCode,omitempty"`
}

type OperationFailure struct {
	Service    string `json:"service"`
	Phase      string `json:"phase"`
	Reason     string `json:"reason"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	Diagnostic string `json:"diagnostic,omitempty"`
}

type InstanceReport struct {
	DeploymentID    string           `json:"deploymentId"`
	Generation      int64            `json:"deploymentGeneration"`
	State           string           `json:"observedState"`
	Health          string           `json:"health"`
	Services        []ServiceReport  `json:"services,omitempty"`
	Resources       Resources        `json:"resources"`
	Logs            []LogLine        `json:"logs"`
	TerminalTargets []TerminalTarget `json:"terminalTargets,omitempty"`
}

type Heartbeat struct {
	RuntimeStatus            string           `json:"runtimeStatus"`
	RuntimeDetail            string           `json:"runtimeDetail,omitempty"`
	AgentVersion             string           `json:"agentVersion"`
	Architecture             string           `json:"architecture"`
	OS                       string           `json:"os"`
	TerminalSupported        bool             `json:"terminalSupported,omitempty"`
	ManagedStartupSupported  bool             `json:"managedStartupSupported,omitempty"`
	DataInheritanceSupported bool             `json:"dataInheritanceSupported,omitempty"`
	Resources                Resources        `json:"resources"`
	Instances                []InstanceReport `json:"instances"`
}

type TaskResult struct {
	Generation int64             `json:"deploymentGeneration"`
	Success    bool              `json:"success"`
	ErrorCode  string            `json:"errorCode,omitempty"`
	Error      string            `json:"error,omitempty"`
	Failure    *OperationFailure `json:"failure,omitempty"`
	Report     *InstanceReport   `json:"report,omitempty"`
}

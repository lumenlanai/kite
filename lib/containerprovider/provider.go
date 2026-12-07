// Package containerprovider isolates cloud resource ownership from the lifecycle.
package containerprovider

import (
	"context"
	"database/sql"
	"errors"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/teambackup"
)

// Configuration is the relay's normalized container provider configuration.
type Configuration struct {
	ECIRAMRole, ECIACRInstanceID, ECIRegion, ECISecurityGroupID, ECIEgress string
	ContainerRegistry                                                      string
	ECIAPIEndpoints, ContainerImages                                       map[string]string
	ECIVSwitchIDs                                                          []string
}

type ProviderSource interface {
	ContainerProvider(Configuration, *zap.Logger) Provider
}

var ErrOutOfStock = errors.New("container out of stock")

// Readiness is implemented by providers that can be installed before they are ready.
type Readiness interface {
	Ready() bool
}

// WorkspaceHost assembles a workspace runtime with the installed provider.
type WorkspaceHost interface {
	ConfiguredContainerProvider() Provider
	InstallWorkspaceRuntime(*sql.DB, Provider, ext.TeamWorkspaceRuntime)
}

// StartupHost assembles the relay runtime with the configured container provider.
type StartupHost interface {
	ConfiguredContainerProvider() Provider
	InstallContainerStartup(Provider, ext.ContainerStartup)
}

// Reference survives process restarts, including a partially completed deletion.
// EIPID must remain recorded until explicit verification of its disappearance.
type Reference struct {
	GroupID     string `json:"groupId,omitempty"`
	GroupName   string `json:"groupName,omitempty"`
	ClientToken string `json:"clientToken,omitempty"`
	ENIID       string `json:"eniId,omitempty"`
	EIPID       string `json:"eipId,omitempty"`
	// Egress is "nat" for groups without a public IP, or empty for legacy ECI groups that may have an automatically allocated EIP.
	Egress string `json:"egress,omitempty"`
}

type Request struct {
	// Checkpoint durably records the stable cloud identity before an ambiguous call.
	Checkpoint        func(context.Context, Reference) error
	ID                string
	Image             string
	Spec              string
	ComputeCategories []string
	Workdir           string
	Env               map[string]string
	IdempotencyKey    string
}

type Status struct {
	State     string
	Reference Reference
	// Detail is diagnostic only: it is logged, never persisted or sent on the wire.
	Detail *Detail
}

// Detail is the cloud's own account of a group that has not become ready.
type Detail struct {
	Events     []Event
	Containers []ContainerState
}

type Event struct {
	Type, Reason, Message, Time string
	Count                       int
}

type ContainerState struct {
	Name, State, Reason, Message, DetailStatus string
	ExitCode                                   int
}

type Provider interface {
	Create(context.Context, Request) (Reference, error)
	Delete(context.Context, Reference) error
	Status(context.Context, Reference) (Status, error)
}

// VolumeRemover releases the workspace's persistent volumes on explicit removal.
type VolumeRemover interface {
	RemoveVolumes(context.Context, string) error
}

type VolumeResizer interface {
	ResizeVolumes(context.Context, Reference, int, int) error
}

type WorkspacePacker interface {
	PackWorkspace(context.Context, string, string, string) error
}

// WorkspaceRestorer restores a backup into the workspace volumes before the workspace container exists.
type WorkspaceRestorer interface {
	RestoreWorkspace(ctx context.Context, id, endpoint, token string, integrity teambackup.Integrity) error
}

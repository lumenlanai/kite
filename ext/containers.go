package ext

import (
	"context"
	"database/sql"
	"io"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

type InvalidInstallReason int

const (
	InvalidInstallExpired InvalidInstallReason = iota
	InvalidInstallRateLimited
	InvalidInstallClosed
)

// Containers exposes relay containers operations to plugins.
type Containers interface {
	MountInstallCodeRoutes(r Router, web *gin.RouterGroup)
	SpecFor(agent string) (AgentContainerSpec, bool)
	ChannelAllowed(spec AgentContainerSpec, channel string) bool
	ContainerNext(record ContainerRecord, event string, now int64, policy ContainerPolicy, refusalCode string) (ContainerRecord, error)
	SelfCheck(ctx context.Context) error
	InstallScriptParams(c *gin.Context) InstallParams
	ContainerAgentName(vendor string) string
	ContainerInactive(v ContainerRecord) bool
	ContainerSessionHTTPError(c *gin.Context, err error)
	ContainerSnapshotKey(v ContainerRecord, seq int64) string
	SnapshotReady() bool
	RemoveSnapshot(ctx context.Context, record ContainerRecord) error
	BroadcastContainerState(record ContainerRecord)
	ContainerWireState(v ContainerRecord, blocks int) wire.ContainerState
	DaemonWSFromBase(base string) string
	ValidSessionFileScope(s string) bool
	WorkspaceBaseName(ws string) string
	WriteContainerHTTPError(c *gin.Context, status int, code string, err error)
	ServerInventory() ServerInventory
	InstallServerInventory(ServerInventory)
	Records() ContainerRecords
	Operations() ContainerOperations
	Timers() ContainerTimers
	Tickets() ContainerTickets
	OutputStorage() ContainerOutputStorage
	InstallOutputRepo(ContainerOutputRepo)
	ContainerRuns() ContainerRunMonitor
	RegisterRunServices(ContainerRunMonitor, string, func(context.Context, ContainerTicketRequest) (ContainerModelTicket, error))
	ContainerPeer(machine, owner string) (WebConn, bool)
	ExchangeContainerFrame(ctx context.Context, record ContainerRecord, id string, expect ContainerFrameExpectation, frame wire.Frame) (wire.Frame, error)
	FailContainerStartup(ctx context.Context, record ContainerRecord)
	FinishHostedContainerEvent(ctx context.Context, record ContainerRecord, event string)
	SendRunIO(ctx context.Context, record ContainerRecord, request wire.ContainerRunIORequest) (wire.ContainerRunIOResult, error)
	ContainerPlatformRejected() bool
	SetContainerPlatformRejected(bool)
	InstallContainerProduct(ContainerProduct)
	InstallHostedLifecycle(HostedContainerLifecycle)
	ContainerPlatformEnabled() func(context.Context) (bool, error)
	ContainerPlatformAvailable(ctx context.Context) (bool, error)
	WithPlacementTx(ctx context.Context, fn func(ContainerPlacementTx) error) error
	WriteInstallScript(w io.Writer, params InstallParams, windows bool) error
	WriteInvalidInstallScript(w io.Writer, windows bool, reason InvalidInstallReason) error
	ContainerReady() bool
	TeamWorkspaceReady() bool
	WorkspacesEnabled() bool
	ParkContainerMachine(context.Context, ContainerRecord, string) error
	RetireContainerMachine(context.Context, ContainerRecord) error
	ContainerSessions() ContainerSessions
	InstallCodeEnabled() func() bool
	InstallEnvironment() map[string]string
	ManagedKeys() ContainerManagedKeys
	ProviderReady() bool
	ByokReady(ctx context.Context, owner, keyAgent string) bool
	CloseMachineDebugTunnels(machineID, reason string)
	ContainerPowerAvailable() bool
	ContainersAvailable() bool
	InstallBaseURL(c *gin.Context) string
	NoteContainerDaemonOnline(parent context.Context, owner, machine string)
	SaveContainerBackground(owner, id, event string)
	WriteSharesSB(ctx context.Context, fn func(context.Context) error) error
}

// TeamWorkspaceRuntime supplies the policies used when a team workspace starts or stops.
type TeamWorkspaceRuntime struct {
	GatewayReady    bool
	Admission       func(context.Context, ContainerRecord) error
	Place           func(context.Context, ContainerRecord) error
	Image           func(string) string
	Charge          func(context.Context, ContainerRecord) error
	BeforeStop      func(context.Context, ContainerRecord)
	HoldLost        func(context.Context, ContainerRecord) bool
	Locale          func(string) string
	Restore         func(context.Context, ContainerRecord) error
	ModelIssuer     ContainerModelIssuer
	WorkspaceDevice func(string) bool
}

type ContainerManagedKeys interface {
	Recheck(context.Context, string, bool) error
	Handle(context.Context, *AgentKeyPeer, wire.Frame)
	Answer(string) AgentKeyAnswer
}

// ContainerPlacementTx holds the writes that create a container and its placement together.
type ContainerPlacementTx interface {
	InsertContainer(ctx context.Context, record ContainerRecord) error
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type ContainerTicketFailure string

func (ContainerTicketFailure) Error() string { return ContainerChannelUnavailable }

type ContainerAdmissionError struct {
	Code      string
	Scope     string
	Container string
}

func (e *ContainerAdmissionError) Error() string { return e.Code }

// AgentContainerSpec carries the managed agent facts referenced by edition services.
type AgentContainerSpec struct {
	Agent        string
	Spec         string
	ByokKeyAgent string
}

// ContainerRecord is the persisted container state used by host operations.
type ContainerRecord struct {
	NameCustom, Restarting                                                                       bool
	ID, Owner, Name, Agent, Channel, Purpose, Spec, State, LastCode, Provider                    string
	MachineID                                                                                    sql.NullString
	CreateIdemKey                                                                                sql.NullString
	SavedSHA256                                                                                  string
	ProviderRef                                                                                  string
	IdleDeadlineMS, ArchiveDeadlineMS, SavedSeq, SavedBytes, SavedAtMS, CreatedAtMS, UpdatedAtMS int64
}

func (record ContainerRecord) PowerState() string {
	switch record.State {
	case "starting", "saving":
		return record.State
	case "running", "idle":
		return "on"
	default:
		return "off"
	}
}

// ContainerFrameExpectation contains the fields checked on the matching reply.
type ContainerFrameExpectation struct {
	Kind wire.Type
	Op   string
	Run  string
	Seq  int64
}

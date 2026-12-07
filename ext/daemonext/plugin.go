package daemonext

import (
	"context"
	"io"
	"net/http"
	"os/exec"
	"sync"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	mcptools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// FrameHandler handles one relay frame type that a plugin registered through Frames.
// The core calls it on the link's read loop; long work belongs in the plugin's own goroutine.
type FrameHandler func(ctx context.Context, f wire.Frame)

// DaemonHost is what the core hands a plugin: the link's configuration facts, its send paths and
// the core state a plugin works next to. The core builds the plugin with it and passes the same
// host to Start. Each method lists the plugin code that reads it.
type DaemonHost interface {
	DefaultEdition() string
	Env(key, fallback string) string
	SplitCSV(value string) []string
	NewSysCmd(ctx context.Context, name string, args ...string) *exec.Cmd
	// BridgeCommand runs the assembly's stdio MCP bridge and returns its exit code.
	BridgeCommand(args []string, stdout, stderr io.Writer) int
	// Logger is the daemon log. Readers: team_handover.go, team_gateway.go (ticketApplied),
	// app_run_image.go, secret_setup.go.
	Logger() *zap.Logger
	// Context ends when the link shuts down; nil in harnesses without a link context.
	// Readers: journey.go, team_backup.go, team_handover.go, team_usage_report.go, app_run.go.
	Context() context.Context
	// Facts is read from the link configuration at each call. Readers: journey.go (Version),
	// team_backup.go, team_handover.go, app_run.go, app_run_image.go (Version).
	Facts() DaemonFacts
	// MachineID is the enrolled machine identity, "" before enrollment; it can change while the
	// daemon runs. Readers: journey.go.
	MachineID() string
	// StateDir is the directory of the daemon's local state files (next to its event outbox).
	// Readers: journey.go.
	StateDir() string
	// LogOutboxError logs a failure of a local delivery queue, rate limited together with the
	// core's own event outbox errors. Readers: journey.go.
	LogOutboxError(message string, err error, typ wire.Type)
	// Emit sends a frame to the relay on the ordered path. Readers: journey.go, team_backup.go,
	// team_handover.go, app_run_phase.go.
	Emit(f wire.Frame)
	// EnqueueOrdinary queues a frame on the ordinary path without waiting and reports whether it
	// was accepted (false when the link is down or the queue is full). Readers: team_usage_report.go,
	// secret_setup.go.
	EnqueueOrdinary(f wire.Frame) bool
	// ContainerFiles is the lock the core holds while it reads or writes the container's files
	// (snapshots, run inputs); nil when the link has none. Readers: team_backup.go.
	ContainerFiles() sync.Locker
	// WithContainerFilesLock reports whether it held the lock and ran fn.
	WithContainerFilesLock(fn func()) bool
	// RelayHTTPBase is the relay's HTTP origin derived from its link URL. Readers: team_backup.go,
	// app_run.go.
	RelayHTTPBase() string
	// TransferClient is the HTTP client for file transfers with the relay. Readers: team_backup.go.
	TransferClient() *http.Client
	// ModelGateway is the container model gateway, nil before the first ticket; ready is false
	// when this daemon has no runtime keys at all. Readers: team_plugin.go, team_handover.go.
	ModelGateway() (gateway ModelGateway, ready bool)

	// AgentAllowedLocally reports whether this machine's configuration lets the agent run here;
	// false without a configuration. Readers: app_run.go.
	AgentAllowedLocally(vendor string) bool
	// WithAgents runs fn with the agent facts lock held; fn may read the probed agents and change
	// entries in place, and must not keep the slice. Readers: app_run.go.
	WithAgents(fn func(agents []wire.AgentInfo))
	// BeginRemoteWork reserves one unit of one-shot work against daemon restarts; id is "" when a
	// restart is under way. The context ends when the work is cancelled. EndRemoteWork releases it.
	// Readers: app_run.go.
	BeginRemoteWork(summary string) (id string, ctx context.Context)
	EndRemoteWork(id string)
	// CancelRemoteAgent cancels the one-shot agent call registered under id, if any.
	// Readers: app_run_phase.go.
	CancelRemoteAgent(id string)
	// RunHeadless runs one non-interactive agent call and reports whether it started and exited 0.
	// Readers: app_run.go.
	RunHeadless(ctx context.Context, call HeadlessCall) bool
	// Transfer sends one file-transfer request with the daemon's transfer client and lifetime;
	// redirects are not followed. Readers: app_run.go, app_run_image.go.
	Transfer(req *http.Request) (*http.Response, error)
	// AuthorizeRelay sets this machine's credentials on a request to the relay. Readers: app_run.go.
	AuthorizeRelay(req *http.Request)
	// SaveJSON atomically replaces path with v's JSON encoding. Readers: app_run.go,
	// app_run_phase.go.
	SaveJSON(path string, v any) error
	// CodexAccount and CodexQuota ask the local Codex CLI for its signed-in account and usage.
	// CodexAccount uses the discovered binary when supplied, or the configured one when empty.
	CodexAccount(ctx context.Context, bin string) AgentAccount
	CodexQuota(ctx context.Context) AgentQuota
	// OpenCodexImageRPC starts the local Codex app server in dir for image generation, on the
	// user's subscription (API keys are not passed on). Readers: app_run_image.go.
	OpenCodexImageRPC(ctx context.Context, dir string) (AgentRPC, error)
	// CodexHome is the local Codex home directory. Readers: app_run_image.go.
	CodexHome() string

	// SecretGuard is the egress guard and its pool, built by the core at link start; unavailable is
	// the reason secret delivery is closed on this machine ("" when open). guard is nil when it could
	// not be built. Readers: secret_setup.go.
	SecretGuard() (pool *secretmem.Pool, guard *secretguard.Guard, unavailable wire.SecretErrorCode)
	// AttachGuardSink connects the guard's callbacks; a second attach panics. Readers: secret_setup.go.
	AttachGuardSink(sink GuardSink)
	// BootID identifies this daemon process, shared with the core's runtime keys. Readers: secret_setup.go.
	BootID() string
	// LiveSessions lists the sessions running on this machine now, nil without a supervisor.
	// Readers: secret_setup.go.
	LiveSessions() []string
	// SecretClock is the production lease clocks. Readers: secret_setup.go.
	SecretClock() SecretClock
	// NewSecretKeys draws a one-time key pair and pickup code from pool. Readers: secret_manager.go.
	NewSecretKeys(pool *secretmem.Pool) (SecretKeys, error)
	// PickUp fetches one sealed delivery; ErrPickupGone when the request is gone. Readers: secret_setup.go.
	PickUp(ctx context.Context, locator, pickupHeader string) (SealedDelivery, error)
	// OwnerSub is the account id of the machine's signed-in owner, read only from this machine's own
	// credentials. Readers: secret_setup.go.
	OwnerSub(ctx context.Context) (string, error)
	// OwnerNeedsLogin reports whether an OwnerSub error means the user has to sign in again.
	// Readers: secret_setup.go.
	OwnerNeedsLogin(err error) bool
	// EnsureOwnerLogin starts, or reuses an unexpired, identity-only sign-in and returns what the user
	// has to open; completing it records the owner. Readers: secret_setup.go.
	EnsureOwnerLogin(ctx context.Context) (*OwnerLoginPrompt, error)
	// HealOwner quietly records the owner when the stored credentials still allow it; it never asks
	// the user. Readers: secret_setup.go.
	HealOwner(ctx context.Context)
	// PeerCredSupported reports whether this platform can identify the process on the other end of a
	// local socket. Readers: secret_setup.go.
	PeerCredSupported() bool
	// CredentialDir is the directory of the daemon's credential file, "" when there is none.
	// Readers: secret_guards_store.go.
	CredentialDir() string
	// ExcludeFromBackup keeps a file out of system backups where the platform has them (macOS Time
	// Machine), best effort. Readers: secret_setup.go.
	ExcludeFromBackup(path string)
}

// daemon 插件（从密钥保管应用取件、MCP 中枢、模型网关、团队网关、备份与交接）
type DaemonPlugin interface {
	Name() string
	Frames() map[wire.Type]FrameHandler
	LocalTools() []mcptools.Tool // 挂进 daemon 本地 MCP 服务
	Start(ctx context.Context, h DaemonHost) error
}

// The interfaces below are optional: the core looks for them with a type assertion
// when it assembles the plugins and skips the plugins that do not implement them.

// DaemonFacts is a copy of the core configuration a plugin may decide on.
type DaemonFacts struct {
	ContainerMode    bool
	ContainerChannel string
	ContainerID      string
	Workspace        string
	Version          string // the daemon build version
}

// HelloStage names the place in the hello capability list a contribution goes to.
type HelloStage uint8

const (
	// HelloCapsContainer follows the container-mode capability; the core asks only in container mode.
	HelloCapsContainer HelloStage = iota
	// HelloCapsTail goes at the end of the list.
	HelloCapsTail
)

// AgentProbeContributor adds plugin-specific facts to an installed agent before it is reported.
type AgentProbeContributor interface {
	ProbeAgent(context.Context, *wire.AgentInfo)
}

// HelloContributor adds capabilities to the hello frame, in plugin order.
type HelloContributor interface {
	HelloCaps(stage HelloStage, facts DaemonFacts) []string
	// HelloSecretUnavailable is the hello reason why secret delivery is off on this machine;
	// plugins that do not deliver secrets return "".
	HelloSecretUnavailable() string
}

// HelloAckObserver is told about every hello.ack, in plugin order, on the link's read loop.
type HelloAckObserver interface {
	OnHelloAck(ack wire.HelloAck)
}

// SessionObserver is told, on its own goroutine, when the relay forgets a session.
type SessionObserver interface {
	OnSessionRemoved(sessionID string)
}

// InstructionStage names the place in a connection's instructions a contribution goes to.
type InstructionStage uint8

const (
	// InstructionsAfterCore follows the core instructions for the connection's tool profile.
	InstructionsAfterCore InstructionStage = iota
	// InstructionsAfterContract follows the action contract on attended connections; the session
	// hub does not ask for it.
	InstructionsAfterContract
)

// InstructionContributor appends to the instructions the local MCP service gives a connection, in plugin order.
type InstructionContributor interface {
	AppendInstructions(stage InstructionStage, out, profile string, locale agenttext.Locale) string
}

// ToolSchemaAmender may replace the input schema of a core memory, local loop or MCP service management tool. It returns
// the schema unchanged for every tool it does not amend, and never modifies the schema it is given.
// Two plugins amending the same tool fail assembly.
type ToolSchemaAmender interface {
	AmendToolSchema(name string, schema map[string]any) map[string]any
}

// ToolDescriptionAmender may replace the description of a tool the local MCP service lists. It returns
// the description unchanged for every tool it does not amend.
type ToolDescriptionAmender interface {
	AmendToolDescription(name, description string) string
}

// TextOverlayProvider supplies the edition's text overrides. At most one
// daemon plugin in an assembly may provide an overlay.
type TextOverlayProvider interface {
	TextOverlay() mcptools.TextOverlay
}

// ToolLister decides per connection whether the plugin's LocalTools are listed, after the core
// connection tools. Plugins without it have their LocalTools listed after the core memory tools.
// Argument checking always uses the full LocalTools of a ToolLister.
type ToolLister interface {
	LocalToolsListed(ctx context.Context, profile string, role wire.ActionRole) bool
}

// Policy holds behavior switches a plugin turns on. The core combines the plugins' policies with OR.
type Policy struct {
	// PinnedRuntimes keeps managed runtimes at the installed version instead of updating them when used.
	PinnedRuntimes bool
	// DebugPagesNeedOffer lists the debug page request tool only after the relay offers it.
	DebugPagesNeedOffer bool
}

// PolicyProvider reports the plugin's policy once, when the plugins are assembled.
type PolicyProvider interface {
	Policy() Policy
}

// Command runs one daemon subcommand and returns its exit code.
type Command func(args []string, stdout, stderr io.Writer) int

// CommandProvider adds daemon subcommands. They take effect when the process starts, before any
// link exists; core subcommands win over plugin ones, and two plugins naming the same one fail.
type CommandProvider interface {
	Commands() map[string]Command
}

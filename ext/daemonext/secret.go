package daemonext

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// The types below are what a plugin that delivers secrets into sessions works with: the session
// credentials of the core's local MCP service, the HPKE key material and pickup, the two lease
// clocks, the machine owner's account and the egress guard callbacks. The core owns all of them.

// Environment names the core sets on a session's processes so its commands can reach the local MCP
// socket as that session. Readers: secret_run_cli.go.
const (
	SessionIDEnv     = "KITE_SESSION_ID"
	SessionSocketEnv = "KITE_MCP_SOCKET"
	SessionKeyEnv    = "KITE_MCP_SESSION_KEY"
)

// SessionIdentity is one session credential issued by the core's local MCP service. A plugin keeps
// it to tell credentials apart: a resumed or restarted session gets a new credential, which is a
// different value. Readers: secret_manager.go, secret_mcp.go, secret_fetch.go, eco_plugin.go.
type SessionIdentity interface {
	// SecretEligible reports whether the session is of a kind secret delivery is open to; the core
	// decides it when it starts the session.
	SecretEligible() bool
}

// SecretIneligibility is an optional interface that lets plugins explain why a session cannot receive secrets.
type SecretIneligibility interface {
	// SecretIneligibleReason returns the reason a session cannot receive secrets, or an empty string if it can.
	SecretIneligibleReason() string
}

const (
	SecretIneligibleAgent          = "agent"           // The agent, session type, or OS is unsupported.
	SecretIneligiblePermissionMode = "permission_mode" // The session's initial permission mode is unsupported on this OS.
	SecretIneligibleVersion        = "agent_version"   // The version is unknown or below the minimum for the permission mode.
)

// LocalMCP is the core's local MCP service as a plugin's tool or socket handler sees it.
// Each method lists the plugin code that reads it.
type LocalMCP interface {
	// Logger is the service log. Readers: secret_fetch.go.
	Logger() *zap.Logger
	// SessionID is the session the call or connection belongs to, "" when unknown.
	// Readers: secret_mcp.go.
	SessionID(ctx context.Context) string
	// Identity is the credential this connection's hello was verified against, nil when none.
	// Readers: secret_mcp.go.
	Identity(ctx context.Context) SessionIdentity
	// CurrentIdentity is the session's current credential, nil when it has none. Readers: secret_mcp.go.
	CurrentIdentity(sessionID string) SessionIdentity
	// RelayAttached reports whether calls can be forwarded to the relay. Readers: secret_mcp.go.
	RelayAttached() bool
	// ActionCall forwards one tool call to the relay as the session. Readers: secret_mcp.go.
	ActionCall(ctx context.Context, sessionID, method string, raw json.RawMessage) (wire.ActionToolResponse, error)
	// VerifyFetchPeer checks a secret fetch connection against the session: the key (when one is
	// supplied), the session kind, a unix socket, peer credentials on this platform, a bound process
	// tree, and a peer of this user that is alive, inside the session's process tree whose root was
	// not replaced. sessionKey may be empty: the caller has resolved the request's session and the
	// peer is then matched by walking up to its nearest registered session root, which must be this
	// session. step is 0 when every check passed and otherwise the first failed check (5, 1, 2, 3, 4,
	// 6, in that order). The caller releases the peer. Readers: secret_fetch.go.
	VerifyFetchPeer(conn net.Conn, sessionID, sessionKey string, acceptedAt time.Time) (step int, peer FetchPeer, ident SessionIdentity)
}

// FetchPeer is the verified process on the other end of a secret fetch connection.
// Readers: secret_fetch.go.
type FetchPeer interface {
	PID() int
	// Still reports whether it is still the process that was verified.
	Still() bool
	// Release drops the handle kept on the process (a pidfd where the platform has one).
	Release()
}

// ToolText is a local tool's text result. Readers: secret_mcp.go, eco_plugin.go.
type ToolText struct {
	Text    string
	IsError bool
}

// LocalToolCaller runs a plugin's local MCP tools; ok is false when name is not one of them.
// Caller: mcp_server.go.
type LocalToolCaller interface {
	CallLocalTool(s LocalMCP, ctx context.Context, name string, raw json.RawMessage) (result ToolText, ok bool)
}

// SocketAskHandler takes over a connection on the local MCP socket by its first line; it returns
// false for a line it does not know, and the core serves the connection as JSON-RPC.
// Caller: mcp_serve.go.
type SocketAskHandler interface {
	ServeSocketAsk(s LocalMCP, conn net.Conn, r *bufio.Reader, line []byte, acceptedAt time.Time) bool
}

// IdentityObserver is told when a session credential stops being valid (the session process
// exited), whether or not it was still the session's current one. Caller: mcp_identity.go (release).
type IdentityObserver interface {
	IdentityReleased(sessionID string, ident SessionIdentity)
}

// SessionEligibility decides, when the core starts an interactive session, whether the session
// may use the plugin's session capability (secret delivery). Caller: proc_term.go.
type SessionEligibility interface {
	SessionEligible(vendor, kind, purpose string) bool
}

// SecretKeys is one request's one-time HPKE key pair and pickup code, held in the locked pool.
// Readers: secret_manager.go.
type SecretKeys interface {
	Zero()
	RegenPickup() error
	PublicKey() (string, error)
	Verifier() string
	Locator() string
	PickupHeader() string
	OpenDelivery(suite, enc, ct string, aad []byte) ([]byte, error)
}

// SealedDelivery is the sealed value the pickup returns. Readers: secret_manager.go.
type SealedDelivery struct {
	Suite, Enc, Ct string
}

// ErrPickupGone is returned by a pickup whose request no longer exists (revoked, expired, already
// picked up twice or a wrong code); it is not retried. Readers: secret_manager.go.
var ErrPickupGone = errors.New("pickup gone")

// SecretClock is the two clocks a lease is measured against. Readers: secret_manager.go.
type SecretClock interface {
	// Mono is the monotonic reading, without system sleep.
	Mono() time.Duration
	// Boot is the reading that includes sleep; ok is false when it cannot be read.
	Boot() (d time.Duration, ok bool)
}

// OwnerLoginPrompt is a sign-in the user has to complete before this machine knows its owner.
// Readers: secret_setup.go.
type OwnerLoginPrompt struct {
	URL       string
	Code      string
	ExpiresAt time.Time
}

// GuardSink is the egress guard's callbacks: the persistable content changed, and a session's exit
// hit a mask. Only one plugin may attach it. Caller: secret_egress.go.
type GuardSink struct {
	PersistSoon  func()
	NoteGuardHit func(sessionID, exit string)
}

package ext

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type AgentReadinessStore interface {
	Put(context.Context, wire.AgentReadiness) error
	Get(context.Context, string, string) (wire.AgentReadiness, bool, error)
	Invalidate(context.Context, string, string) error
	Delete(context.Context, string, string) error
}

// AgentCaller 是一张智能体凭据的字段（relay 的 agentCredential 以它为底层类型，编解码方法在 relay 侧）。
type AgentCaller struct {
	ClientID string   `json:"-"`
	ID       string   `json:"id"`
	Owner    string   `json:"-"`
	Hash     string   `json:"-"`
	Name     string   `json:"name"`
	Source   string   `json:"source"`
	Scopes   []string `json:"scopes"`
	Machines []string `json:"machines"`
	// MachineMode 只在机器范围被清空（exhausted）时写出；缺省按历史口径读（空列表 = 不限）。
	MachineMode string     `json:"machineMode,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   time.Time  `json:"expiresAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt"`
	Revoked     bool       `json:"revoked"`
	// App is set by the application write bridge after the permission check.
	// It is never serialized and never read from outside the relay.
	App *AppBridge `json:"-"`
}

// AppBridge names the installed application behind a bridge call.
type AppBridge struct {
	InstallID  string
	Permission string
	Title      string
	ThirdParty bool
	// AskFirst stops a third-party app's own-card tool before it writes; the
	// bridge turns the call into an application card instead.
	AskFirst bool
}

// AgentCredential is the existing public snapshot of a verified agent caller.
type AgentCredential = AgentCaller

type toolCallerKey struct{}

// WithToolCaller carries the verified MCP caller after the relay applies its scope.
func WithToolCaller(ctx context.Context, caller AgentCaller) context.Context {
	return context.WithValue(ctx, toolCallerKey{}, caller)
}

// ToolCallerFromContext returns the scoped MCP caller when the relay attached one.
func ToolCallerFromContext(ctx context.Context) (AgentCaller, bool) {
	caller, ok := ctx.Value(toolCallerKey{}).(AgentCaller)
	return caller, ok
}

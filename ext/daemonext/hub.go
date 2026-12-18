package daemonext

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// SessionToolHub is the ecosystem tool entry of one session connection. When the core finds one for
// the connection, the initialize metadata, the instructions, tools/list and the routed tools/call come
// from it; when it finds none there is no hub on that connection.
type SessionToolHub interface {
	// InitializeMeta is the _meta of the initialize result; nil adds none.
	InitializeMeta() map[string]any
	// Instructions is the instruction text for the connection's locale ("zh" or "en"). The core then
	// appends the plugins' sections as it does without a hub.
	Instructions(ctx context.Context, local HubLocal, locale string) string
	// ToolsList is the tools array of tools/list, one JSON object per tool.
	ToolsList(ctx context.Context, local HubLocal) []json.RawMessage
	// ToolsCall answers a tools/call the core routed to the hub (an entry tool or a hub product's tool)
	// with the JSON of the tool result.
	ToolsCall(ctx context.Context, local HubLocal, name string, args json.RawMessage) json.RawMessage
}

// HubLocal is the connection's local tool surface the core hands a hub.
type HubLocal interface {
	// Tools is the full local tool list of the connection, one JSON object per tool.
	Tools(ctx context.Context) []json.RawMessage
	// AddonToolNames reports the complete exposed plugin names for this session when known.
	AddonToolNames(ctx context.Context) (names map[string]bool, complete bool)
	// ActionRole is the action role of the connection's session (a wire.ActionRole), "" outside actions.
	ActionRole(ctx context.Context) string
	// Call runs a local tool through every local gate and returns the JSON of the tool result.
	Call(ctx context.Context, name string, args json.RawMessage) json.RawMessage
}

// SessionToolHubProvider keeps the hubs of daemon-issued call identities: registered when the session
// or one-shot call starts, read by call identity. RegisterSessionHub returns the release for this
// registration only: once the same call identity is registered again, a late release from the earlier
// session leaves the newer hub in place. Release is idempotent and never nil.
type SessionToolHubProvider interface {
	RegisterSessionHub(ctx context.Context, callID string, access *wire.AppMCPAccess, env map[string]string, vendor string) (release func())
	SessionHub(callID string) (SessionToolHub, bool)
}

// IsHubProductName reports whether a tool name belongs to a product served through the hub.
func IsHubProductName(name string) bool {
	if strings.Contains(name, "__") {
		return false
	}
	product, _, _ := strings.Cut(name, "_")
	switch product {
	case "deerlight", "robin", "flicker", "keytail", "beemail", "lumi", "platform", "cli":
		return true
	}
	return false
}

type toolsChangedKey struct{}

// WithToolsChangedNotifier carries the connection's writer for notifications/tools/list_changed.
func WithToolsChangedNotifier(ctx context.Context, emit func([]byte)) context.Context {
	return context.WithValue(ctx, toolsChangedKey{}, emit)
}

// NotifyToolsChanged tells the connection its tool list changed; without a writer it does nothing.
func NotifyToolsChanged(ctx context.Context) {
	if emit, ok := ctx.Value(toolsChangedKey{}).(func([]byte)); ok {
		emit([]byte(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`))
	}
}

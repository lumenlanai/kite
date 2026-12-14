package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lumenlanai/kite/contracts"
	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

var daemonConversationToolNames = sync.OnceValue(func() map[string]bool {
	raw, err := contracts.Snapshots.ReadFile("mcp-tools-daemon.json")
	if err != nil {
		panic(err)
	}
	var catalog struct{ Tools []struct{ Name string } }
	if err := json.Unmarshal(raw, &catalog); err != nil {
		panic(err)
	}
	names := make(map[string]bool, len(catalog.Tools))
	for _, tool := range catalog.Tools {
		names[tool.Name] = true
	}
	return names
})

func (a *App) hasConversationTools() bool {
	for _, tool := range a.gatedTools {
		if tool.Conversation {
			return true
		}
	}
	for _, tool := range a.contributedTools {
		if tool.Conversation {
			return true
		}
	}
	return false
}

// conversationCaller resolves the owner of an eligible running conversation.
func (a *App) conversationCaller(ctx context.Context, origin, sessionID string) (string, error) {
	denied := actionError("session_identity_denied", "session_identity_denied")
	if strings.HasPrefix(sessionID, headlessLeadReqPrefix) {
		return "", denied
	}
	s, found := a.sessions.Get(sessionID)
	if !found || !s.Running || s.MachineID != origin || s.Kind == wire.SessionKindShell {
		return "", actionError("mcp_tool_not_found", "mcp_tool_not_found")
	}
	var owner string
	var err error
	switch s.ActionRole {
	case "":
		owner, err = a.actionTrackingOwnerFor(origin, sessionID)
	case wire.ActionRoleOrchestrator:
		var identity mcpSessionIdentity
		identity, err = a.mcpSessionFor(ctx, origin, sessionID)
		owner = identity.member
	default:
		return "", denied
	}
	if err != nil {
		return "", denied
	}
	return owner, nil
}

func (a *App) conversationToolOffered(access func(string) bool, name string) bool {
	tool, ok := a.gatedTools[name]
	return ok && tool.Gate == ext.ToolGateMember && tool.Conversation &&
		!a.teamPolicy().TeamToolHidden(name) && !a.pluginToolUnavailable(name) && access(name)
}

func (a *App) conversationScopeToolOffered(access func(string) bool, name string) bool {
	tool := a.contributedTools[name]
	return tool.call != nil && tool.Conversation && !a.teamPolicy().TeamToolHidden(name) &&
		!a.pluginToolUnavailable(name) && access(name)
}

func (a *App) listConversationTools(ctx context.Context, origin, sessionID string) (wire.ConversationTools, error) {
	owner, err := a.conversationCaller(ctx, origin, sessionID)
	if err != nil {
		return wire.ConversationTools{}, err
	}
	access := a.toolAccess(ctx, reqOf(localSessionAgent(owner, sessionID)))
	out := wire.ConversationTools{Tools: []json.RawMessage{}}
	for _, name := range a.gatedOrder {
		if !a.conversationToolOffered(access, name) {
			continue
		}
		raw, err := json.Marshal(a.surfaceTool(a.gatedTools[name].Tool))
		if err != nil {
			return wire.ConversationTools{}, err
		}
		out.Tools = append(out.Tools, raw)
	}
	if s, ok := a.sessions.Get(sessionID); ok && attendedSession(s) {
		names := a.descriptionNames()
		for _, name := range slices.Sorted(maps.Keys(a.contributedTools)) {
			if !a.conversationScopeToolOffered(access, name) {
				continue
			}
			tools := a.editionToolContracts([]sessiontools.Tool{a.contributedTools[name].Tool})
			tool := sessiontools.QualifyToolDescriptions(tools, names)[0]
			raw, err := json.Marshal(a.surfaceTool(tool))
			if err != nil {
				return wire.ConversationTools{}, err
			}
			out.Tools = append(out.Tools, raw)
		}
	}
	encoded, err := json.Marshal(out.Tools)
	if err != nil {
		return wire.ConversationTools{}, err
	}
	hash := sha256.Sum256(encoded)
	out.Rev = hex.EncodeToString(hash[:])[:16]
	return out, nil
}

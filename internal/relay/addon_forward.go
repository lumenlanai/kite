package relay

import (
	"bytes"
	"encoding/json"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

// A product that only offers one entry tool is reached through a forwarding
// declaration: the manifest's own tool names stay what people see, risk and
// records are theirs, and the name changes only in the request that is sent.

// forwardCall is the request that carries a call to tool: unchanged for a
// server that takes tools directly, and wrapped in the server's forwarding tool
// otherwise. The arguments travel inside their own field, so nothing in them
// can change which tool is named. ok is false for arguments that are not an
// object. addonToolDefinition is what keeps undeclared names from a forwarding
// server.
func forwardCall(m *addon.Manifest, tool string, args json.RawMessage) (name string, wrapped json.RawMessage, ok bool) {
	definition, forwarded := forwardedTool(m, tool)
	if !forwarded {
		return tool, args, true
	}
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return "", nil, false
	}
	forward := m.Forwards[definition.Server]
	wrapped, err := json.Marshal(map[string]any{
		forward.NameField:      definition.Upstream,
		forward.ArgumentsField: json.RawMessage(trimmed),
	})
	if err != nil {
		return "", nil, false
	}
	return forward.Tool, wrapped, true
}

// forwardedTool reports whether the manifest sends this tool through a
// forwarding server.
func forwardedTool(m *addon.Manifest, tool string) (addon.Tool, bool) {
	definition, declared := m.Tools[tool]
	if !declared {
		return definition, false
	}
	_, forwarded := m.Forwards[definition.Server]
	return definition, forwarded
}

// forwardedRow is the catalog row of a forwarded tool. Everything in it comes
// from the manifest; the other product's own listing is never read for it.
func forwardedRow(prefix, name string, tool addon.Tool, scope wire.MCPSource) mcpCatalogTool {
	// As for a listed tool: a shared connection opens only reads by itself.
	access := "grant"
	if tool.Risk == "read" || scope == "user" {
		access = "open"
	}
	return mcpCatalogTool{
		Name: name, ExposedName: prefix + "_" + name,
		Title: addOnLabel(tool.Label), Description: addOnLabel(tool.Description),
		Access: access, Risk: tool.Risk, ReadOnly: tool.Risk == "read",
		InputSchema: tool.InputSchema,
	}
}

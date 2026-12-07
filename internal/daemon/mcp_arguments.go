package daemon

import (
	"context"
	"encoding/json"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

// Local tools are checked against this daemon's own schema. Forwarded arguments
// stay raw until the relay checks them against its current schema.
func daemonChecksArguments(name string, raw json.RawMessage) bool {
	switch name {
	case toolRemoteShell, toolRemoteAgent, toolRemotePutFile, toolRemoteReadFile, toolAskToShow, toolRequestReview, sessiontools.RequestSecret:
		return true
	case sessiontools.PutActionDoc:
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil {
			return false
		}
		for key := range obj {
			if argcheck.Fold(key) == "localpath" {
				return true
			}
		}
	}
	return false
}

type localArgumentNotesKey struct{}

func (s *mcpServer) checkLocalArguments(ctx context.Context, p toolCallParams) (json.RawMessage, []string, *argcheck.ArgError) {
	tools := s.tools()
	for _, tool := range sessiontools.DossierTools() {
		tools = append(tools, mcpTool{Name: tool.Name, InputSchema: tool.InputSchema})
	}
	tools = append(tools, s.plugins.listerToolCatalog()...)
	for _, tool := range tools {
		if sessiontools.Canonical(tool.Name) == p.Name {
			return argcheck.Check(argcheck.Tool{Name: p.Name, InputSchema: sessiontools.ArgumentSchema(tool.Name, tool.InputSchema)}, argcheck.CallerFacts{SessionID: mcpSessionIDFrom(ctx)}, p.Arguments)
		}
	}
	return p.Arguments, nil, nil
}
func (s *mcpServer) handleLocalArgumentCall(ctx context.Context, req rpcRequest) ([]byte, bool) {
	var denied toolCallParams
	if json.Unmarshal(req.Params, &denied) == nil && sessiontools.Canonical(denied.Name) == "kite_confirm_storage_cleanup" {
		return s.encode(req.ID, textResult("storage_confirm_requires_user", true), nil)
	}
	var notes []string
	result, keep := s.handleCheckedToolsCall(context.WithValue(ctx, localArgumentNotesKey{}, &notes), req)
	if len(notes) == 0 {
		return result, keep
	}
	var response map[string]any
	if json.Unmarshal(result, &response) != nil {
		return result, keep
	}
	if envelope, ok := response["result"].(map[string]any); ok {
		meta, ok := envelope["_meta"].(map[string]any)
		if !ok {
			meta = map[string]any{}
		}
		existing, _ := meta["normalized"].([]any)
		combined := make([]any, 0, len(notes)+len(existing))
		for _, note := range notes {
			combined = append(combined, note)
		}
		combined = append(combined, existing...)
		meta["normalized"] = combined
		envelope["_meta"] = meta
		result, _ = json.Marshal(response)
	}
	return result, keep
}

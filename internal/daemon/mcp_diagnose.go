package daemon

import (
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

const toolDiagnoseDaemon = "kite_diagnose_daemon"

func diagnoseDaemonTool() mcpTool {
	return mcpTool{
		Name:        toolDiagnoseDaemon,
		Annotations: sessiontools.ReadOnly(),
		Description: agenttext.T(agenttext.ZH, "daemon.diag.description", nil),
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	}
}

type diagToolResponse struct {
	*diagSummary
	Path     string `json:"path"`
	Accepted bool   `json:"accepted,omitempty"`
}

func callDiagnoseDaemon() toolResult {
	path, sum, accepted, err := requestDiag("mcp")
	if err != nil {
		return textResult(agenttext.T(agenttext.ZH, "daemon.diag.failed", agenttext.P{"error": err.Error()}), true)
	}
	if accepted {
		out := textResult(agenttext.T(agenttext.ZH, "daemon.diag.accepted", agenttext.P{"path": path}), false)
		out.StructuredContent = diagToolResponse{Path: path, Accepted: true}
		return out
	}
	out := textResult(agenttext.T(agenttext.ZH, "daemon.diag.ready", agenttext.P{"path": path}), false)
	out.StructuredContent = diagToolResponse{Path: path, diagSummary: &sum}
	return out
}

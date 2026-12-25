package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

// Release flows and test environments. Confirming a run, answering what a run
// asks and granting automatic starts are the user's own, on the web: there is
// no tool for them.
const (
	SaveFlow       = "kite_save_flow"
	ListFlows      = "kite_list_flows"
	GetFlow        = "kite_get_flow"
	PreviewFlowRun = "kite_preview_flow_run"
	RequestFlowRun = "kite_request_flow_run"
	GetFlowRun     = "kite_get_flow_run"
	ListFlowRuns   = "kite_list_flow_runs"
	ControlFlowRun = "kite_control_flow_run"
	ListFlowGrants = "kite_list_flow_grants"
)

func IsFlow(name string) bool {
	switch name {
	case SaveFlow, ListFlows, GetFlow, PreviewFlowRun, RequestFlowRun, GetFlowRun, ListFlowRuns, ControlFlowRun, ListFlowGrants:
		return true
	}
	return false
}

func IsFlowChange(name string) bool {
	return name == SaveFlow || name == RequestFlowRun || name == ControlFlowRun
}

func FlowTools() []Tool {
	str := map[string]any{"type": "string"}
	num := map[string]any{"type": "integer", "minimum": 0}
	flag := map[string]any{"type": "boolean"}
	texts := map[string]any{"type": "object", "additionalProperties": str}
	tool := func(name, textKey string, fields map[string]any, required ...string) Tool {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": fields}
		if len(required) > 0 {
			schema["required"] = required
		}
		annotations := ReadOnly()
		if IsFlowChange(name) {
			annotations = Mutating()
		}
		return Tool{Name: name, Description: agenttext.T(agenttext.ZH, textKey, nil), InputSchema: schema, Annotations: annotations}
	}
	return []Tool{
		tool(SaveFlow, "tool.save_flow.desc", map[string]any{"flowId": str, "baseVersion": num, "app": str, "name": str, "note": str,
			"definition": map[string]any{"type": "object"}, "scripts": texts}, "app", "name", "definition"),
		tool(ListFlows, "tool.list_flows.desc", map[string]any{"app": str, "after": str, "limit": num}),
		tool(GetFlow, "tool.get_flow.desc", map[string]any{"flowId": str, "version": num, "against": num}, "flowId"),
		tool(PreviewFlowRun, "tool.preview_flow_run.desc", map[string]any{"flowId": str, "version": num, "inputs": texts}, "flowId", "inputs"),
		tool(RequestFlowRun, "tool.request_flow_run.desc", map[string]any{"flowId": str, "version": num, "inputs": texts,
			"planDigest": str, "idempotencyKey": str, "notifySession": str}, "flowId", "version", "inputs", "planDigest", "idempotencyKey"),
		tool(GetFlowRun, "tool.get_flow_run.desc", map[string]any{"runId": str, "plan": flag, "stepId": str,
			"after": num, "before": num, "limit": num}, "runId"),
		tool(ListFlowRuns, "tool.list_flow_runs.desc", map[string]any{"productId": str, "app": str, "active": flag, "after": str, "limit": num,
			"kind": map[string]any{"type": "string", "enum": []string{"release", "environment"}}}),
		tool(ControlFlowRun, "tool.control_flow_run.desc", map[string]any{"runId": str, "expectedRev": num,
			"action": map[string]any{"type": "string", "enum": []string{"pause", "resume", "stop", "retry", "end_hold", "request_undo",
				"applied", "not_applied", "handled", "console_checked"}}}, "runId", "action", "expectedRev"),
		tool(ListFlowGrants, "tool.list_flow_grants.desc", map[string]any{"flowId": str}),
	}
}

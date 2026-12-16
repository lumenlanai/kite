package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	GetOpsOverview     = "kite_get_ops_overview"
	ListOpsResources   = "kite_list_ops_resources"
	ListOpsTools       = "kite_list_ops_tools"
	ListOpsCalls       = "kite_list_ops_calls"
	ListOpsCatalog     = "kite_list_ops_catalog"
	ListOpsCredentials = "kite_list_ops_credentials"
	GetOpsCall         = "kite_get_ops_call"
	ConnectOpsService  = "kite_connect_ops_service"
	SetOpsPolicy       = "kite_set_ops_policy"
)

func OpsTools() []Tool {
	def := func(name, description string, read bool, fields, required []string) Tool {
		properties := make(map[string]any, len(fields))
		for _, field := range fields {
			properties[field] = map[string]any{"type": "string"}
		}
		schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
		if len(required) != 0 {
			schema["required"] = required
		}
		annotation := Mutating()
		if read {
			annotation = ReadOnly()
		}
		return Tool{Name: name, Description: description, InputSchema: schema, Annotations: annotation}
	}
	setPolicy := def(SetOpsPolicy, agenttext.T(agenttext.ZH, "tool.set_ops_policy.desc", nil), false,
		[]string{"serviceId", "reason"}, []string{"serviceId", "policy", "reason"})
	mode := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	setPolicy.InputSchema["properties"].(map[string]any)["policy"] = map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"read", "write", "cost", "delete", "unrated"},
		"properties": map[string]any{
			"read": mode("direct", "off"), "write": mode("direct", "ask", "off"),
			"cost": mode("ask", "off"), "delete": mode("ask", "off", "direct"), "unrated": mode("ask", "off"),
		},
	}
	return []Tool{
		setPolicy,
		def(GetOpsOverview, agenttext.T(agenttext.ZH, "tool.get_ops_overview.desc", nil), true, nil, nil),
		def(ListOpsResources, agenttext.T(agenttext.ZH, "tool.list_ops_resources.desc", nil), true, []string{"serviceId", "kind", "cursor"}, []string{"serviceId"}),
		def(ListOpsTools, agenttext.T(agenttext.ZH, "ops.tool.list_tools", nil), true, nil, nil),
		def(ListOpsCalls, agenttext.T(agenttext.ZH, "tool.list_ops_calls.desc", nil), true,
			[]string{"serviceId", "installId", "member", "sessionId", "actionId", "since", "cursor"}, nil),
		def(ListOpsCatalog, agenttext.T(agenttext.ZH, "tool.list_ops_catalog.desc", nil), true, nil, nil),
		def(ListOpsCredentials, agenttext.T(agenttext.ZH, "tool.list_ops_credentials.desc", nil), true, []string{"plugin", "cursor"}, []string{"plugin"}),
		def(GetOpsCall, agenttext.T(agenttext.ZH, "tool.get_ops_call.desc", nil), true, []string{"callId"}, []string{"callId"}),
		def(ConnectOpsService, agenttext.T(agenttext.ZH, "tool.connect_ops_service.desc", nil), false,
			[]string{"catalogId", "scope", "reason", "credentialId"}, []string{"catalogId", "reason"}),
	}
}

func IsOps(name string) bool {
	switch name {
	case GetOpsOverview, ListOpsResources, ListOpsTools, ListOpsCalls, ListOpsCatalog, ListOpsCredentials, GetOpsCall, ConnectOpsService, SetOpsPolicy:
		return true
	}
	return false
}

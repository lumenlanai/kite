package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	GetOpsOverview     = "kite_get_ops_overview"
	ListOpsResources   = "kite_list_ops_resources"
	ListOpsTools       = "kite_list_ops_tools"
	ListOpsCalls       = "kite_list_ops_calls"
	ListOpsCredentials = "kite_list_ops_credentials"
	GetOpsCall         = "kite_get_ops_call"
	SetOpsPolicy       = "kite_set_ops_policy"
	TestOpsConnection  = "kite_test_ops_connection"
	ListPluginCards    = "kite_list_plugin_cards"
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
	overview := def(GetOpsOverview, agenttext.T(agenttext.ZH, "tool.get_ops_overview.desc", nil), true, []string{"scope"}, nil)
	overview.InputSchema["properties"].(map[string]any)["refresh"] = map[string]any{"type": "boolean"}
	overview.InputSchema["properties"].(map[string]any)["includeCatalog"] = map[string]any{"type": "boolean"}
	overview.InputSchema["properties"].(map[string]any)["probe"] = map[string]any{"type": "boolean"}
	overview.InputSchema["properties"].(map[string]any)["serviceId"] = map[string]any{"type": "string"}
	cards := def(ListPluginCards, agenttext.T(agenttext.ZH, "tool.list_plugin_cards.desc", nil), true, []string{"installId", "position"}, []string{"installId", "position"})
	cards.InputSchema["properties"].(map[string]any)["position"] = map[string]any{"type": "string", "enum": []string{"plugin_detail", "ops_connection"}}
	return []Tool{
		setPolicy,
		overview,
		def(ListOpsResources, agenttext.T(agenttext.ZH, "tool.list_ops_resources.desc", nil), true, []string{"serviceId", "kind", "cursor", "region", "otherRegions"}, []string{"serviceId"}),
		def(ListOpsTools, agenttext.T(agenttext.ZH, "ops.tool.list_tools", nil), true, nil, nil),
		def(ListOpsCalls, agenttext.T(agenttext.ZH, "tool.list_ops_calls.desc", nil), true,
			[]string{"serviceId", "installId", "member", "sessionId", "actionId", "since", "cursor"}, nil),
		def(ListOpsCredentials, agenttext.T(agenttext.ZH, "tool.list_ops_credentials.desc", nil), true, []string{"plugin", "methodId", "cursor"}, nil),
		def(GetOpsCall, agenttext.T(agenttext.ZH, "tool.get_ops_call.desc", nil), true, []string{"callId"}, []string{"callId"}),
		def(TestOpsConnection, agenttext.T(agenttext.ZH, "tool.test_ops_connection.desc", nil), true, []string{"serviceId"}, []string{"serviceId"}),
		cards,
	}
}

func IsOps(name string) bool {
	switch name {
	case GetOpsOverview, ListOpsResources, ListOpsTools, ListOpsCalls, ListOpsCredentials, GetOpsCall, SetOpsPolicy, TestOpsConnection, ListPluginCards:
		return true
	}
	return false
}

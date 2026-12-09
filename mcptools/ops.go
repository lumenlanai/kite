package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	GetOpsOverview    = "kite_get_ops_overview"
	ListOpsResources  = "kite_list_ops_resources"
	ListOpsCalls      = "kite_list_ops_calls"
	ListOpsCatalog    = "kite_list_ops_catalog"
	GetOpsCall        = "kite_get_ops_call"
	ConnectOpsService = "kite_connect_ops_service"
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
	return []Tool{
		def(GetOpsOverview, agenttext.T(agenttext.ZH, "tool.get_ops_overview.desc", nil), true, nil, nil),
		def(ListOpsResources, agenttext.T(agenttext.ZH, "tool.list_ops_resources.desc", nil), true, []string{"serviceId", "kind", "cursor"}, []string{"serviceId"}),
		def(ListOpsCalls, agenttext.T(agenttext.ZH, "tool.list_ops_calls.desc", nil), true,
			[]string{"serviceId", "member", "sessionId", "actionId", "since", "cursor"}, nil),
		def(ListOpsCatalog, agenttext.T(agenttext.ZH, "tool.list_ops_catalog.desc", nil), true, nil, nil),
		def(GetOpsCall, agenttext.T(agenttext.ZH, "tool.get_ops_call.desc", nil), true, []string{"callId"}, []string{"callId"}),
		def(ConnectOpsService, agenttext.T(agenttext.ZH, "tool.connect_ops_service.desc", nil), false,
			[]string{"catalogId", "scope", "reason"}, []string{"catalogId", "reason"}),
	}
}

func IsOps(name string) bool {
	switch name {
	case GetOpsOverview, ListOpsResources, ListOpsCalls, ListOpsCatalog, GetOpsCall, ConnectOpsService:
		return true
	}
	return false
}

package sessiontools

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
		def(GetOpsOverview, "查看已连接的运维服务、连接状态及费用和资源概况。", true, nil, nil),
		def(ListOpsResources, "分页查看一项运维服务的资源。", true, []string{"serviceId", "kind", "cursor"}, []string{"serviceId"}),
		def(ListOpsCalls, "分页查看运维调用记录。可按服务、成员、对话、会话或时间筛选。", true,
			[]string{"serviceId", "member", "sessionId", "actionId", "since", "cursor"}, nil),
		def(ListOpsCatalog, "查看可连接的运维服务和各自提供的工具。", true, nil, nil),
		def(GetOpsCall, "查询一次运维调用的进度和结局。", true, []string{"callId"}, []string{"callId"}),
		def(ConnectOpsService, "请用户连接指定运维服务。凭据由用户在连接弹框内处理。", false,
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

package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	CallMCPTool             = "kite_call_mcp_tool"
	ListMCPServices         = "kite_list_mcp_services"
	ListSkills              = "kite_list_skills"
	ReadSkill               = "kite_read_skill"
	GetMCPBindingLink       = "kite_get_mcp_binding_link"
	PreviewMCPServiceChange = "kite_preview_mcp_service_change"
	GetMCPServiceChange     = "kite_get_mcp_service_change"
	PreviewSkillChange      = "kite_preview_skill_change"
	GetSkillChange          = "kite_get_skill_change"
	GetMCPLimits            = "kite_get_mcp_limits"
	PreviewMCPLimitsChange  = "kite_preview_mcp_limits_change"
)

func MCPServiceTools() []Tool {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	object := func() map[string]any { return map[string]any{"type": "object"} }
	scope := func() map[string]any { return map[string]any{"type": "string", "enum": []string{"user"}} }
	choices := func(options ...string) map[string]any { return map[string]any{"type": "string", "enum": options} }
	scopeField := func(values ...string) map[string]any {
		field := choices(values...)
		field["description"] = agenttext.T(agenttext.ZH, "mcp.schema.scope", nil)
		return field
	}
	scopeID := func() map[string]any {
		return map[string]any{"type": "string", "description": agenttext.T(agenttext.ZH, "mcp.schema.scope_id", nil)}
	}
	def := func(name, description string, read bool, properties map[string]any, required ...string) Tool {
		schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		t := Tool{Name: name, Description: description, InputSchema: schema, Annotations: Mutating()}
		if read {
			t.Annotations = ReadOnly()
		}
		return t
	}
	integer := func(maximum int) map[string]any {
		return map[string]any{"type": "integer", "minimum": 0, "maximum": maximum}
	}
	limitValues := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"maxUserServices": integer(1000), "bindingCallsPerMin": integer(100000),
		"userCallsPerMin": integer(100000), "userCallsPerDay": integer(10000000),
	}}
	service := map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"name": str(), "displayName": str(), "endpoint": str(), "egressMachineId": str(),
			"egressHosts": map[string]any{"type": "array", "items": str()},
			"scopeId":     scopeID(), "state": choices("enabled", "disabled"),
			"tools": map[string]any{"type": "array", "items": object()},
			"auth": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"kind": choices("none", "token", "oauth", "auto"), "tokenHeader": str(),
					"tokenPrefix": str(), "oauthClientId": str(), "trustCerts": str(),
				},
			},
		},
	}
	return append(append([]Tool{
		def(GetMCPLimits, agenttext.T(agenttext.ZH, "mcp.limits.tool.get", nil), true, map[string]any{}),
		def(PreviewMCPLimitsChange, agenttext.T(agenttext.ZH, "mcp.limits.tool.preview", nil), false, map[string]any{
			"version": map[string]any{"type": "integer", "minimum": 0}, "values": limitValues,
		}, "version", "values"),
		def(CallMCPTool, agenttext.T(agenttext.ZH, "mcp.service.tool.call", nil), false,
			map[string]any{"name": str(), "arguments": object()}, "name"),
		def(ListMCPServices, agenttext.T(agenttext.ZH, "mcp.service.tool.list", nil), true,
			map[string]any{"scope": scopeField("user", "team", "org"), "scopeId": scopeID()}),
		def(ListSkills, agenttext.T(agenttext.ZH, "mcp.skill.tool.list", nil), true,
			map[string]any{"scope": scopeField("user", "team", "org"), "scopeId": scopeID()}),
		def(ReadSkill, agenttext.T(agenttext.ZH, "mcp.skill.tool.read", nil), true,
			map[string]any{"name": str()}, "name"),
		def(GetMCPBindingLink, agenttext.T(agenttext.ZH, "mcp.service.tool.binding", nil), true,
			map[string]any{"serviceId": str()}, "serviceId"),
		def(PreviewMCPServiceChange, agenttext.T(agenttext.ZH, "mcp.service.tool.preview", nil), false,
			map[string]any{"op": choices("create", "update", "enable", "disable", "delete", "refresh", "disconnect", "set_egress"),
				"scope": scope(), "serviceId": str(), "egressMachineId": str(), "service": service, "tools": map[string]any{"type": "array", "items": object()}, "change": mcpScopeChangeSchema()}, "op", "scope"),
		def(GetMCPServiceChange, agenttext.T(agenttext.ZH, "mcp.service.tool.get_change", nil), true, map[string]any{"decisionId": str()}, "decisionId"),
		def(PreviewSkillChange, agenttext.T(agenttext.ZH, "mcp.skill.tool.preview", nil), false,
			map[string]any{"op": choices("create", "update", "enable", "disable", "delete"), "scope": scope(), "skillId": str(),
				"skill": object(), "change": mcpScopeChangeSchema()}, "op", "scope"),
		def(GetSkillChange, agenttext.T(agenttext.ZH, "mcp.skill.tool.get_change", nil), true, map[string]any{"decisionId": str()}, "decisionId"),
	}, OpsTools()...), PluginTools()...)
}

func mcpScopeChangeSchema() map[string]any {
	field := func(kind, key string) map[string]any {
		out := map[string]any{"type": kind}
		if kind == "array" {
			out["items"] = map[string]any{"type": "string"}
		}
		if key != "" {
			out["description"] = agenttext.T(agenttext.ZH, key, nil)
		}
		return out
	}
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"description": agenttext.T(agenttext.ZH, "mcp.change.schema.change", nil),
		"properties": map[string]any{
			"op":        field("string", "mcp.change.schema.op"),
			"serviceId": field("string", ""), "skillId": field("string", ""),
			"teamIds": field("array", ""), "memberIds": field("array", "mcp.change.schema.member_ids"),
			"tool": field("string", ""), "memberId": field("string", ""), "mode": field("string", ""),
		},
	}
}

// MCPManagementSurfaceTools returns the service and Skill tools offered over HTTP MCP.
func MCPManagementSurfaceTools() []Tool {
	var tools []Tool
	for _, tool := range MCPServiceTools() {
		if IsMCPManagementSurface(tool.Name) {
			tools = append(tools, tool)
		}
	}
	return tools
}

func IsMCPManagementSurface(name string) bool {
	switch name {
	case ListMCPServices, ListSkills, ReadSkill, GetMCPServiceChange, GetSkillChange, PreviewMCPServiceChange, PreviewSkillChange, CallMCPTool:
		return true
	default:
		return IsOps(name) || IsPluginTool(name)
	}
}

func IsMCPServiceRead(name string) bool {
	switch name {
	case GetMCPLimits, ListMCPServices, ListSkills, ReadSkill, GetMCPBindingLink, GetMCPServiceChange, GetSkillChange,
		GetOpsOverview, ListOpsResources, ListOpsTools, ListOpsCalls, ListOpsCatalog, ListOpsCredentials, GetOpsCall:
		return true
	default:
		return IsPluginTool(name) && !IsPluginChange(name)
	}
}

func IsMCPServicePreview(name string) bool {
	return name == PreviewMCPServiceChange || name == PreviewSkillChange || name == PreviewMCPLimitsChange || name == ConnectOpsService || name == SetOpsPolicy || IsPluginChange(name)
}

package sessiontools

const (
	SearchPlugins   = "kite_search_plugins"
	ListPlugins     = "kite_list_plugins"
	GetPlugin       = "kite_get_plugin"
	InstallPlugin   = "kite_install_plugin"
	UpgradePlugin   = "kite_upgrade_plugin"
	SetPluginState  = "kite_set_plugin_state"
	UninstallPlugin = "kite_uninstall_plugin"
)

func IsPluginChange(name string) bool {
	switch name {
	case InstallPlugin, UpgradePlugin, SetPluginState, UninstallPlugin:
		return true
	default:
		return false
	}
}

func IsPluginTool(name string) bool {
	return name == SearchPlugins || name == ListPlugins || name == GetPlugin || IsPluginChange(name)
}

func PluginTools() []Tool {
	str := map[string]any{"type": "string"}
	scope := map[string]any{"type": "string", "enum": []string{"user", "team", "org"}}
	runOn := map[string]any{"type": "object", "required": []string{"kind"}, "additionalProperties": false,
		"properties": map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"remote", "cloud", "machine"}}, "machineId": str}}
	tool := func(name, description string, fields map[string]any, required ...string) Tool {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": fields}
		if len(required) > 0 {
			schema["required"] = required
		}
		annotations := ReadOnly()
		if IsPluginChange(name) {
			annotations = Mutating()
		}
		return Tool{Name: name, Description: description, InputSchema: schema, Annotations: annotations}
	}
	return []Tool{
		tool(SearchPlugins, "搜索可添加的插件，按 nextCursor 翻页。", map[string]any{"query": str, "category": str, "cursor": str}),
		tool(ListPlugins, "列出已安装的插件，团队范围须指定 scopeId。", map[string]any{
			"scope": scope, "scopeId": str, "kind": str, "manageable": map[string]any{"type": "boolean"},
		}),
		tool(GetPlugin, "按安装号查看插件，或按名称查看目录中的插件权限。", map[string]any{"installId": str, "name": str, "version": str}),
		tool(InstallPlugin, "按名称安装插件，或从发布地址安装第三方插件。需要本人决定时返回 needs_confirmation；重试请沿用返回的 idempotencyKey。",
			map[string]any{"name": str, "url": str, "version": str, "runOn": runOn, "scope": scope, "scopeId": str,
				"reason": str, "credentialId": str, "idempotencyKey": str}, "reason"),
		tool(UpgradePlugin, "更新已安装的插件。权限变宽时需要本人确认。", map[string]any{"installId": str, "version": str, "reason": str}, "installId", "reason"),
		tool(SetPluginState, "启用、停用或重试插件，也可更换运行位置。", map[string]any{"installId": str,
			"state": map[string]any{"type": "string", "enum": []string{"active", "disabled"}}, "runOn": runOn, "reason": str}, "installId", "state", "reason"),
		tool(UninstallPlugin, "卸载插件。", map[string]any{"installId": str, "reason": str}, "installId", "reason"),
	}
}

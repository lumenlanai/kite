package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	SearchPlugins   = "kite_search_plugins"
	ListPlugins     = "kite_list_plugins"
	GetPlugin       = "kite_get_plugin"
	InstallPlugin   = "kite_install_plugin"
	UpgradePlugin   = "kite_upgrade_plugin"
	SetPluginState  = "kite_set_plugin_state"
	UninstallPlugin = "kite_uninstall_plugin"
	OpenApp         = "kite_open_app"
	SetFileHandler  = "kite_set_file_handler"

	SetPluginConnection = "kite_set_plugin_connection"

	GetAppData = "kite_get_app_data"
	SetAppData = "kite_set_app_data"

	GetLinkedWork = "kite_get_linked_work"
)

func IsPluginChange(name string) bool {
	switch name {
	case InstallPlugin, UpgradePlugin, SetPluginState, UninstallPlugin, SetPluginConnection, SetFileHandler:
		return true
	default:
		return false
	}
}

func IsPluginTool(name string) bool {
	return name == SearchPlugins || name == ListPlugins || name == GetPlugin || name == OpenApp ||
		name == GetAppData || name == SetAppData || name == GetLinkedWork || IsPluginChange(name)
}

func PluginTools() []Tool {
	str := map[string]any{"type": "string"}
	scope := map[string]any{"type": "string", "enum": []string{"user", "team", "org"}}
	runOn := map[string]any{"type": "object", "required": []string{"kind"}, "additionalProperties": false,
		"properties": map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"remote", "cloud", "machine"}}, "machineId": str,
			"machineIds": map[string]any{"type": "array", "items": str}, "allMachines": map[string]any{"type": "boolean"}}}
	tool := func(name, textKey string, fields map[string]any, required ...string) Tool {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": fields}
		if len(required) > 0 {
			schema["required"] = required
		}
		annotations := ReadOnly()
		if IsPluginChange(name) || name == SetAppData {
			annotations = Mutating()
		}
		return Tool{Name: name, Description: agenttext.T(agenttext.ZH, textKey, nil), InputSchema: schema, Annotations: annotations}
	}
	return []Tool{
		tool(SearchPlugins, "tool.search_plugins.desc", map[string]any{"query": str, "category": str, "cursor": str,
			"kind":    map[string]any{"type": "string", "enum": []string{"app", "plugin"}},
			"ext":     map[string]any{"type": "string", "pattern": `^\.[a-z0-9]{1,12}$`},
			"refresh": map[string]any{"type": "boolean"}}),
		tool(ListPlugins, "tool.list_plugins.desc", map[string]any{
			"scope": scope, "scopeId": str, "manageable": map[string]any{"type": "boolean"},
			"kind": map[string]any{"type": "string", "enum": []string{"app", "plugin", "package", "custom_tools", "custom_guide"}},
		}),
		tool(GetPlugin, "tool.get_plugin.desc", map[string]any{"installId": str, "name": str, "version": str}),
		tool(InstallPlugin, "tool.install_plugin.desc",
			map[string]any{"name": str, "url": str, "path": str, "machineId": str, "version": str, "runOn": runOn, "scope": scope, "scopeId": str,
				"reason": str, "credentialId": str, "connectMethod": str, "idempotencyKey": str,
				"withDependencies": map[string]any{"type": "boolean"}}, "reason"),
		tool(UpgradePlugin, "tool.upgrade_plugin.desc", map[string]any{"installId": str, "version": str, "reason": str}, "installId", "reason"),
		tool(SetPluginState, "tool.set_plugin_state.desc", map[string]any{"installId": str,
			"state": map[string]any{"type": "string", "enum": []string{"active", "disabled"}}, "runOn": runOn, "reason": str}, "installId", "state", "reason"),
		tool(UninstallPlugin, "tool.uninstall_plugin.desc", map[string]any{"installId": str, "reason": str}, "installId", "reason"),
		tool(SetPluginConnection, "tool.set_plugin_connection.desc", map[string]any{"installId": str,
			"action":   map[string]any{"type": "string", "enum": []string{"connect", "cancel", "disconnect"}},
			"methodId": str, "credentialId": str, "reason": str, "idempotencyKey": str}, "installId", "action", "reason"),
		tool(SetFileHandler, "tool.set_file_handler.desc", map[string]any{"installId": str, "extension": str,
			"selected": map[string]any{"type": "boolean"}, "reason": str}, "installId", "extension", "selected", "reason"),
		tool(OpenApp, "tool.open_app.desc", map[string]any{
			"name": str, "path": str, "query": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
		}, "name"),
		tool(GetAppData, "tool.get_app_data.desc", map[string]any{"app": str, "key": str}),
		tool(SetAppData, "tool.set_app_data.desc", map[string]any{"app": str, "key": str, "value": map[string]any{},
			"expectedVersion": map[string]any{"type": "integer", "minimum": 0}, "links": appLinksChangeSchema()}),
		tool(GetLinkedWork, "tool.get_linked_work.desc", map[string]any{"app": str, "key": str,
			"view":        map[string]any{"type": "string", "enum": []string{"summary", "sessions", "covers", "cover"}},
			"milestoneId": str, "cover": str, "after": str,
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50}}, "key"),
	}
}

// appLinksChangeSchema is what may be added to or removed from one key of the
// association table.
func appLinksChangeSchema() map[string]any {
	str := map[string]any{"type": "string"}
	texts := map[string]any{"type": "array", "items": str}
	object := func(fields map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "properties": fields, "required": required}
	}
	list := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	part := object(map[string]any{
		"sessions": list(object(map[string]any{"id": str, "roles": texts, "covers": texts}, "id")),
		"actions":  list(object(map[string]any{"id": str, "lanes": map[string]any{"type": "object", "additionalProperties": texts}}, "id")),
		"pulls":    list(object(map[string]any{"repo": str, "number": map[string]any{"type": "integer", "minimum": 1}, "covers": texts}, "repo", "number")),
	})
	return object(map[string]any{"key": str, "add": part, "remove": part}, "key")
}

package sessiontools

// CloudServerTools defines the server tools registered by the cloud edition.
func CloudServerTools() []Tool {
	return []Tool{
		{Name: "kite_list_servers", Description: "List your cloud servers without credentials.", Annotations: ReadOnly(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{Name: "kite_get_server", Description: "Read one of your cloud servers without credentials.", Annotations: ReadOnly(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}}, "required": []string{"serverId"}, "additionalProperties": false}},
		{Name: "kite_add_server", Description: "Create an unverified draft and a decision card. The owner opens the card to enter credentials and verify the server on the Devices page. It appears in the list only after verification. Use kite_get_server to check its state. Unverified drafts expire after 24 hours.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"idempotencyKey": map[string]any{"type": "string"}, "provider": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "purpose": map[string]any{"type": "string"}, "asHost": map[string]any{"type": "boolean"}, "host": map[string]any{"type": "string"}, "port": map[string]any{"type": "integer"}, "username": map[string]any{"type": "string"}}, "additionalProperties": false}},
		{Name: "kite_set_server_access", Description: "Change a server's agent access setting; full access requires the owner's approval.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "enum": []string{"full", "ask", "forbidden"}}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId", "mode"}, "additionalProperties": false}},
		{Name: "kite_preview_server_convert", Description: "Preview a cloud server conversion, subject to its access setting.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "direction": map[string]any{"type": "string", "enum": []string{"to_host", "to_server"}}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId", "direction"}, "additionalProperties": false}},
		{Name: "kite_convert_server", Description: "Confirm a previously previewed server conversion.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "confirmationToken": map[string]any{"type": "string"}}, "required": []string{"serverId", "confirmationToken"}, "additionalProperties": false}},
		{Name: "kite_remove_server", Description: "Preview or confirm removal of a cloud server. Removal only stops Kite from managing it; the server stays in the user's cloud account and keeps being billed until the user releases it with the cloud provider.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "confirmationToken": map[string]any{"type": "string"}}, "required": []string{"serverId"}, "additionalProperties": false}},
		{Name: "kite_rescue_server_host", Description: "Restart the existing cloud host service, subject to its access setting.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId"}, "additionalProperties": false}},
		{Name: "kite_run_server_command", Description: "Run a command according to the server's access setting; when approval is pending, retry with the decision ID after the user answers.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "command": map[string]any{"type": "string"}, "cwd": map[string]any{"type": "string"}, "timeoutSec": map[string]any{"type": "integer"}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId", "command"}, "additionalProperties": false}},
	}
}

// CloudServerToolScope returns the static agent scope for a cloud server tool.
func CloudServerToolScope(name string) string {
	switch name {
	case "kite_list_servers", "kite_get_server":
		return "machines.read"
	case "kite_add_server", "kite_set_server_access", "kite_preview_server_convert", "kite_convert_server", "kite_remove_server":
		return "sessions.write"
	case "kite_run_server_command", "kite_rescue_server_host":
		return "remote.exec"
	}
	return ""
}

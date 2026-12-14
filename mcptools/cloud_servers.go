package sessiontools

// CloudServerTools defines the server tools registered by the cloud edition.
func CloudServerTools() []Tool {
	return append([]Tool{
		{Name: "kite_list_servers", Description: "List your cloud servers without credentials.", Annotations: ReadOnly(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}},
		{Name: "kite_get_server", Description: "Read one of your cloud servers without credentials.", Annotations: ReadOnly(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}}, "required": []string{"serverId"}, "additionalProperties": false}},
		{Name: "kite_add_server", Description: "Add an existing server. The owner opens the decision card to enter credentials and verify the server on the Devices page. Use kite_get_server to check its state. Unverified drafts expire after 24 hours.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"idempotencyKey": map[string]any{"type": "string"}, "provider": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "purpose": map[string]any{"type": "string"}, "asHost": map[string]any{"type": "boolean"}, "host": map[string]any{"type": "string"}, "port": map[string]any{"type": "integer"}, "username": map[string]any{"type": "string"}}, "additionalProperties": false}},
		{Name: "kite_set_server_access", Description: "Change a server's agent access setting; full access requires the owner's approval.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "enum": []string{"full", "ask", "forbidden"}}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId", "mode"}, "additionalProperties": false}},
		{Name: "kite_preview_server_convert", Description: "Preview a cloud server conversion, subject to its access setting. Confirm with kite_convert_server.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "direction": map[string]any{"type": "string", "enum": []string{"to_host", "to_server"}}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId", "direction"}, "additionalProperties": false}},
		{Name: "kite_convert_server", Description: "Confirm a previously previewed server conversion.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "confirmationToken": map[string]any{"type": "string"}}, "required": []string{"serverId", "confirmationToken"}, "additionalProperties": false}},
		{Name: "kite_remove_server", Description: "Preview or confirm removal of a cloud server. Removal only stops Kite from managing it; the server stays in the user's cloud account and keeps being billed until the user releases it with the cloud provider.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "confirmationToken": map[string]any{"type": "string"}}, "required": []string{"serverId"}, "additionalProperties": false}},
		{Name: "kite_rescue_server_host", Description: "Restart the existing cloud host service, subject to its access setting.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId"}, "additionalProperties": false}},
		{Name: "kite_run_server_command", Description: "Run a command according to the server's access setting; when approval is pending, retry with the decision ID after the user answers.", Annotations: Mutating(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serverId": map[string]any{"type": "string"}, "command": map[string]any{"type": "string"}, "cwd": map[string]any{"type": "string"}, "timeoutSec": map[string]any{"type": "integer"}, "decisionId": map[string]any{"type": "string"}}, "required": []string{"serverId", "command"}, "additionalProperties": false}},
	}, cloudProvisionTools()...)
}

func cloudProvisionTools() []Tool {
	def := func(name, description string, read bool, keys []string, required ...string) Tool {
		props := make(map[string]any, len(keys))
		for _, key := range keys {
			kind := "string"
			if key == "deleteDisks" {
				kind = "boolean"
			}
			props[key] = map[string]any{"type": kind}
		}
		annotations := Mutating()
		if read {
			annotations = ReadOnly()
		}
		return Tool{Name: name, Description: description, Annotations: annotations, InputSchema: map[string]any{"type": "object",
			"properties": props, "required": required, "additionalProperties": false}}
	}
	return []Tool{
		def("kite_quote_server", "Read the price and configuration of a new Alibaba Cloud server.", true,
			[]string{"serviceId", "region", "instanceType", "name", "purpose", "accessMode", "idempotencyKey"}, "serviceId", "region", "instanceType", "name", "purpose", "accessMode", "idempotencyKey"),
		def("kite_create_server", "Send the quoted cloud server to the owner for approval. Include why it is needed and when to release it.", false,
			[]string{"quoteId", "reason"}, "quoteId", "reason"),
		def("kite_preview_server_release", "Read what releasing this cloud server will delete and what will continue to accrue charges. Then ask for approval with kite_release_server.", true,
			[]string{"serverId"}, "serverId"),
		def("kite_release_server", "Ask the owner to approve release of the cloud server. Alibaba Cloud supports the optional system disk choice.", false,
			[]string{"serverId", "deleteDisks", "reason"}, "serverId", "reason"),
	}
}

// CloudServerToolScope returns the static agent scope for a cloud server tool.
func CloudServerToolScope(name string) string {
	switch name {
	case "kite_list_servers", "kite_get_server", "kite_quote_server", "kite_preview_server_release":
		return "machines.read"
	case "kite_add_server", "kite_set_server_access", "kite_preview_server_convert", "kite_convert_server", "kite_remove_server",
		"kite_create_server", "kite_release_server":
		return "sessions.write"
	case "kite_run_server_command", "kite_rescue_server_host":
		return "remote.exec"
	}
	return ""
}

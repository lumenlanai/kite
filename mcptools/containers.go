package sessiontools

func IsContainer(name string) bool {
	for _, tool := range ContainerTools() {
		if tool.Name == Canonical(name) {
			return true
		}
	}
	return false
}
func IsContainerRead(name string) bool {
	switch Canonical(name) {
	case "kite_list_containers", "kite_get_container", "kite_get_ops_switches":
		return true
	}
	return false
}
func ContainerTools() []Tool {
	str := map[string]any{"type": "string"}
	boolean := map[string]any{"type": "boolean"}
	rows := []struct {
		name, description string
		properties        map[string]any
		required          []string
	}{
		{"kite_list_containers", "List your interactive containers.", map[string]any{}, nil},
		{"kite_get_container", "Read the current state of one container.", map[string]any{"containerId": str}, []string{"containerId"}},
		{"kite_create_container", "Create a stopped container with a fixed agent and model channel. A bound phone and a usable saved key for byok are required.", map[string]any{"idempotencyKey": str, "agent": str, "channel": str, "name": str}, []string{"idempotencyKey", "agent", "channel"}},
		{"kite_start_container", "Power on a stopped cloud computer.", map[string]any{"containerId": str}, []string{"containerId"}},
		{"kite_restart_container", "Save, power off, and power on a cloud computer. Explain the interruption and obtain the owner's instruction first.", map[string]any{"containerId": str}, []string{"containerId"}},
		{"kite_rename_container", "Change the name of a cloud computer. Names must contain 1 to 40 characters.", map[string]any{"containerId": str, "name": str}, []string{"containerId", "name"}},
		{"kite_stop_container", "Save and stop your container. Do not stop an active container without the user's instruction.", map[string]any{"containerId": str}, []string{"containerId"}},
		{"kite_export_container", "Get a temporary download link for the last successful snapshot of a stopped or archived container.", map[string]any{"containerId": str}, []string{"containerId"}},
		{"kite_restore_container", "Restore an archived container after storage capacity is available.", map[string]any{"containerId": str}, []string{"containerId"}},
		{"kite_remove_container", "Preview removal first, then confirm with the returned token. The container must be stopped. To cancel only a just-created empty container after start failed, pass its original createIdempotencyKey instead; existing or previously started containers are refused.", map[string]any{"containerId": str, "confirmationToken": str, "createIdempotencyKey": str}, []string{"containerId"}},
		{"kite_get_ops_switches", "Read platform-model operations switches; requires your own eligible account token.", map[string]any{}, nil},
		{"kite_set_ops_switch", "Request an operations switch change. The owner must confirm the decision before it takes effect.", map[string]any{"name": str, "value": boolean}, []string{"name", "value"}},
	}
	tools := make([]Tool, 0, len(rows))
	for _, row := range rows {
		annotations := Mutating()
		if IsContainerRead(row.name) {
			annotations = ReadOnly()
		}
		required := row.required
		if required == nil {
			required = []string{}
		}
		tools = append(tools, Tool{Name: row.name, Description: row.description, Annotations: annotations, InputSchema: map[string]any{"type": "object", "properties": row.properties, "required": required, "additionalProperties": false}})
	}
	return tools
}

package sessiontools

const (
	SetCustomAgent    = "kite_set_custom_agent"
	RemoveCustomAgent = "kite_remove_custom_agent"
)

func CustomAgentToolForMethod(method string) string {
	switch name := Canonical(method); name {
	case SetCustomAgent, RemoveCustomAgent:
		return name
	default:
		return ""
	}
}

func CustomAgentTools() []Tool {
	fields := func() map[string]any {
		return map[string]any{
			"machineId":      map[string]any{"type": "string", "minLength": 1},
			"id":             map[string]any{"type": "string", "pattern": "^c[a-z0-9]{8}$"},
			"expectedRev":    map[string]any{"type": "integer", "minimum": 0},
			"idempotencyKey": map[string]any{"type": "string", "minLength": 1, "maxLength": 160},
		}
	}
	upsert := fields()
	upsert["name"] = map[string]any{"type": "string", "minLength": 1, "maxLength": 40}
	upsert["command"] = map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}}
	return []Tool{
		{
			Name: SetCustomAgent, Annotations: Mutating(),
			Description: "Propose adding or editing a custom agent on an owned computer that allows terminal access. Supply the executable and arguments as an array and expectedRev from list_machines. A successful proposal returns confirmation_required and a decisionId. The user confirms it in Kite.",
			InputSchema: map[string]any{"type": "object", "properties": upsert,
				"required": []string{"machineId", "name", "command", "expectedRev", "idempotencyKey"}, "additionalProperties": false},
		},
		{
			Name: RemoveCustomAgent, Annotations: Mutating(),
			Description: "Propose removing a custom agent. Use its id and expectedRev from list_machines. The user confirms the removal in Kite. Existing conversations continue.",
			InputSchema: map[string]any{"type": "object", "properties": fields(),
				"required": []string{"machineId", "id", "expectedRev", "idempotencyKey"}, "additionalProperties": false},
		},
	}
}

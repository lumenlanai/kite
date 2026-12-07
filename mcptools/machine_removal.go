package sessiontools

const (
	PreviewMachineRemoval = "kite_preview_machine_removal"
	GetMachineRemoval     = "kite_get_machine_removal"
	PreviewMachineMerge   = "kite_preview_machine_merge"
	GetMachineMerge       = "kite_get_machine_merge"
)

// MachineIdentityTools defines contracts for previews that create user decisions
// and for reading their results. Implementations are supplied by the relay lane.
var MachineIdentityTools = []Tool{
	{Name: PreviewMachineRemoval, Annotations: Mutating(), Description: "Preview removal of an offline computer and create a user decision. For an online computer use the devices page. Archives are preserved. Only the user can confirm the decision.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"machineId": map[string]any{"type": "string", "maxLength": 191}}, "required": []string{"machineId"}, "additionalProperties": false}},
	{Name: GetMachineRemoval, Annotations: ReadOnly(), Description: "Read a machine removal decision and its result by decisionId.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"decisionId": map[string]any{"type": "string", "maxLength": 191}}, "required": []string{"decisionId"}, "additionalProperties": false}},
	{Name: PreviewMachineMerge, Annotations: Mutating(), Description: "Preview merging an offline computer into another and create a user decision. Only the user can confirm the decision.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"from": map[string]any{"type": "string", "maxLength": 191}, "into": map[string]any{"type": "string", "maxLength": 191}}, "required": []string{"from", "into"}, "additionalProperties": false}},
	{Name: GetMachineMerge, Annotations: ReadOnly(), Description: "Read a machine merge decision and its result by decisionId.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"decisionId": map[string]any{"type": "string", "maxLength": 191}}, "required": []string{"decisionId"}, "additionalProperties": false}},
}

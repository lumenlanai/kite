package sessiontools

const (
	PreviewMachineUpdate   = "kite_preview_machine_update"
	UpdateMachine          = "kite_update_machine"
	GetMachineUpdateStatus = "kite_get_machine_update_status"
)

// MachineUpdateTools is the shared relay/daemon tool contract.
func MachineUpdateTools() []Tool {
	str := map[string]any{"type": "string", "maxLength": 200}
	obj := func(p map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": p, "required": required, "additionalProperties": false}
	}
	return []Tool{
		{Name: PreviewMachineUpdate, Annotations: &ToolAnnotations{ReadOnlyHint: false}, Description: "Preview updating one computer. updateHeld=true means automatic updates are paused; preview held=true and confirm to update only this computer. Use now when the computer is known idle and when_idle when it is busy. If activity is unknown, try again later. Use cancel for an existing schedule. Use skip while windowUntil is present to release waiting messages and defer that window. Review each affected conversation and its recovery result with the user; preview is not consent. After consent confirm with the returned ticket. A stale preview requires a new preview and new consent.", InputSchema: obj(map[string]any{"machineId": str, "mode": map[string]any{"type": "string", "enum": []string{"now", "when_idle", "cancel", "skip"}}}, "machineId", "mode")},
		{Name: UpdateMachine, Annotations: &ToolAnnotations{ReadOnlyHint: false}, Description: "After the user agrees to the preview, confirm with confirmationToken alone, including to skip an active update window. Reuse the same ticket for retries; a stale preview requires a new preview and consent. The legacy machineId-only form chooses when_idle if the computer is busy. preview_stale means the activity or scope changed.", InputSchema: obj(map[string]any{"machineId": str, "confirmationToken": str})},
		{Name: GetMachineUpdateStatus, Annotations: ReadOnly(), Description: "Read the update state, the shutdown list and per-conversation recovery results. resumePlan lists the conversations on the latest shutdown list and how each one ended (sessionId, kind=host|solo|member, state=idle|interrupted|waiting, result=planned|pending|ok|failed|expired, code when failed). Entries stay until the next update replaces the list. lastDownload, when present, reports the version, mode and actual received bytes; absent means not reported. Dispatch does not prove that the update completed. held=true means automatic updates are paused; actions lists what the owner can do now (now / when_idle / cancel / skip). windowUntil gives the active window deadline and allows skip; an empty actions list means no install or cancel action is available right now.", InputSchema: obj(map[string]any{"machineId": str, "runId": str}, "machineId")},
	}
}

func MachineUpdateMethod(tool string) string {
	switch tool {
	case PreviewMachineUpdate:
		return "kite_preview_machine_update"
	case UpdateMachine:
		return "kite_update_machine"
	case GetMachineUpdateStatus:
		return "kite_get_machine_update_status"
	}
	return ""
}

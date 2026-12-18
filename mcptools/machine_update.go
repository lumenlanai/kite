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
		{Name: PreviewMachineUpdate, Annotations: &ToolAnnotations{ReadOnlyHint: false}, Description: "Preview updating one computer. mode=now installs right away: conversations that are working are interrupted and those that can continue are resumed afterwards; if a release job is running, it waits for that job first and does not interrupt anything until then. Each row says whether the conversation is working and why; a conversation waiting for the user counts as idle. mode=when_idle waits until no conversation is working for a short quiet period, then installs the same way. Automatic updates are separate: unless updateHeld is true they may start earlier on their own. Use cancel for an existing schedule; after cancelling, automatic updates may start right away. Use skip while windowUntil is present. If activity is unknown, try again later. Preview is not consent; confirm with the returned ticket after the user agrees. A stale preview requires a new preview and new consent.", InputSchema: obj(map[string]any{"machineId": str, "mode": map[string]any{"type": "string", "enum": []string{"now", "when_idle", "cancel", "skip"}}}, "machineId", "mode")},
		{Name: UpdateMachine, Annotations: &ToolAnnotations{ReadOnlyHint: false}, Description: "Confirm with confirmationToken alone after the user agrees; reuse the same ticket for retries. preview_stale means the version, the computer's connection, or the set of conversations, starting conversations or release jobs changed after the preview; a conversation starting or finishing a reply does not make it stale. backoff returns nextAt: preview again after that time. Without a mode, the preview defaults to when_idle if the computer is busy and now otherwise.", InputSchema: obj(map[string]any{"machineId": str, "confirmationToken": str})},
		{Name: GetMachineUpdateStatus, Annotations: ReadOnly(), Description: "Read the update state, the shutdown list and per-conversation recovery results. resumePlan lists the conversations on the latest shutdown list and how each one ended (sessionId, kind=host|solo|member, state=idle|interrupted|waiting, result=planned|pending|ok|failed|expired, code when failed). Entries stay until the next update replaces the list. lastDownload, when present, reports the version, mode and actual received bytes; absent means not reported. Dispatch does not prove that the update completed. held=true means automatic updates are paused; actions lists what the owner can do now (now / when_idle / cancel / skip). windowUntil gives the active window deadline and allows skip; an empty actions list means no install or cancel action is available right now. updateWaitingFor explains, per scope (activity, auto, scheduled), why nothing is installing yet, naming the conversation or job responsible. A schedule never holds back automatic updates; whichever is ready first installs, once.", InputSchema: obj(map[string]any{"machineId": str, "runId": str}, "machineId")},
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

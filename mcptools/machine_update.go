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
		{Name: PreviewMachineUpdate, Annotations: ReadOnly(), Description: "Preview updating one computer. mode=now installs right away: conversations that are working are interrupted and those that can continue are resumed afterwards; if a release job is running, it waits for that job first and does not interrupt anything until then. Each row says whether the conversation is working and why; a conversation waiting for the user counts as idle. mode=when_idle waits until no conversation is working for a short quiet period, then installs the same way. Automatic updates are separate: unless updateHeld is true they may start earlier on their own. Use cancel for an existing schedule; after cancelling, automatic updates may start right away. Use skip while windowUntil is present. If activity is unknown, try again later. Returns the current plan only. Submit machineId and mode with update_machine to send a plan for the user to review.", InputSchema: obj(map[string]any{"machineId": str, "mode": map[string]any{"type": "string", "enum": []string{"now", "when_idle", "cancel", "skip"}}}, "machineId", "mode")},
		{Name: UpdateMachine, Annotations: Mutating(), Description: "Send an update plan to the user. Supply machineId and mode (now, when_idle, cancel, or skip). An omitted mode means now. User approval runs the frozen plan. Use wait_events with decisionIds to wait for decision.settled or get_decision to read the outcome.", InputSchema: obj(map[string]any{"machineId": str, "mode": map[string]any{"type": "string", "enum": []string{"now", "when_idle", "cancel", "skip"}}, "confirmationToken": str}, "machineId")},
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

package sessiontools

const (
	GetMachineRestartResult = "kite_get_machine_restart_result"
	ListActionDevices       = "kite_list_action_devices"
	PreviewMachineRestart   = "kite_preview_machine_restart"
	RestartMachine          = "kite_restart_machine"
)

func RestartTools() []Tool {
	str := map[string]any{"type": "string", "maxLength": 200}
	obj := func(p map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": p, "required": required, "additionalProperties": false}
	}
	return []Tool{
		{Name: GetMachineRestartResult, Annotations: ReadOnly(), Description: "Read the durable restart receipt by machineId and requestId returned from confirmation. Dispatched is only a send attempt; accepted, draining, exiting, rejected or canceled are daemon reports. Exiting is not proof of reconnection: read online and daemonStartedAt afterwards. Status codes accepted, draining, exiting, rejected, canceled, upgrade_started, drain_timeout; upgrade_started means the restart was superseded by a connector update that began its uniform shutdown.", InputSchema: obj(map[string]any{"machineId": str, "requestId": str}, "machineId", "requestId")},
		{Name: ListActionDevices, Annotations: ReadOnly(), Description: "会话（工具里叫 action）：List computers related to this session, including ended and former conversations and its launch settings. Same data and permissions as the session's Devices tab: online/offline timestamps, connector version and process start time, running conversations and installed agents with versions. Unknown timestamps are omitted. Revoked or out-of-scope computers are omitted.", InputSchema: obj(map[string]any{"actionId": str}, "actionId")},
		{Name: PreviewMachineRestart, Annotations: ReadOnly(), Description: "Preview restarting the connection program on one computer you own. Choose mode now, drain, or cancel. Cancel only cancels the currently previewed drain; it does not disconnect conversations. Drain waits for active work to be idle; idle conversations still disconnect when restart begins. Drain waits at most the connector upgrade deferral cap (default 24h), then cancels and reopens the new-conversation gate; now can preempt drain. activeRemoteCommands always lists affected running remote commands with id, a fixed non-sensitive summary and startedAt; it is [] when none. In-progress remote commands will also be interrupted; drain waits for these commands and rejects new remote work, but does not wait for file uploads, downloads or working-directory preparation, which a restart can interrupt and leave partly done. Lists ALL conversations interrupted, whether context recovery is supported, and hosted sessions left without a host. If this is the current conversation's computer, it also disconnects this conversation. Tell the user these consequences before asking for agreement. Offline or older connectors return method=manual with manualRequired=true and a reason code, and no command text: tell the user it has to be handled by them on that computer, and never run a daemon stop or restart command through run_remote_shell. method=manual with reason restart_audit_unavailable means the computer is online but its restart records cannot be read right now: say so and suggest trying again shortly. Otherwise returns a five-minute confirmationToken binding computer, mode and affected conversations. Preview is not authorization.", InputSchema: obj(map[string]any{"machineId": str, "mode": map[string]any{"type": "string", "enum": []string{"now", "drain", "cancel"}}}, "machineId", "mode")},
		{Name: RestartMachine, Annotations: &ToolAnnotations{ReadOnlyHint: false}, Description: "After the user explicitly agrees to the restart preview, confirm with confirmationToken alone. Same ticket executes at most once; retry using the original ticket. Expired, altered or another account's tickets are refused; preview_stale means the computer or affected sessions changed: preview again and obtain agreement again. Dispatched means the command was sent, not that reconnection succeeded. Read daemonStartedAt and online status afterwards; never promise restorable context when resumable=false.", InputSchema: obj(map[string]any{"confirmationToken": str}, "confirmationToken")},
	}
}
func RestartMethod(tool string) string {
	switch tool {
	case GetMachineRestartResult:
		return "kite_get_machine_restart_result"
	case ListActionDevices:
		return "kite_list_action_devices"
	case PreviewMachineRestart:
		return "kite_preview_machine_restart"
	case RestartMachine:
		return "kite_restart_machine"
	}
	return ""
}
func RestartToolForMethod(m string) string {
	for _, t := range RestartTools() {
		if RestartMethod(t.Name) == m {
			return t.Name
		}
	}
	return ""
}

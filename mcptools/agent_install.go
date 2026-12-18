package sessiontools

const (
	ListAgentInstalls             = "kite_list_agent_installs"
	InstallAgent                  = "kite_install_agent"
	GetMachineSettings            = "kite_get_machine_settings"
	AgentInstallToolDescription   = "Send the user an installation plan for a coding tool on one computer. Supply machineId and agent. The plan shows the target version, download size and disk use where known. After approval the server requests the frozen version. Read the result with get_decision and check installation progress with list_agent_installs."
	ListAgentInstallsDescription  = "Read which coding tools on one computer Kite can install and where each stands: agent (the name used by install_agent), display, state (not_installed / installing / installed / update_available / failed), reason (a code when failed), installedVersion, lockedVersion (the version Kite installs), source (managed = the copy Kite installed, self = the user's own copy), progress while installing: doneBytes downloaded so far and totalBytes to download; totalBytes 0 means the total is not known yet, so report only what has been downloaded; doneBytes equal to totalBytes means the download finished and the install is completing, download (actual network bytes and mode, omitted when unreported), and retryAt when Kite will try again by itself. Only computers the user owns. Coding tools that Kite cannot install but the user installed on that computer are listed too, with installable false, state installed, source self and installedVersion; Kite only reads those, so never offer to install or update them. Nothing here installs anything: use install_agent for that."
	GetMachineSettingsDescription = "Read one computer's settings as the console's machine settings show them: name, purposes and dispatchable (the labels on this computer and whether work can be dispatched to it; change them with set_machine_purposes), which agents may be driven (allowed, installed; for an agent that Kite installs itself, selfInstall, install = requested when installation has been requested but the computer has not started yet, installing or failed with installReason saying why, and status when it is installed but cannot be used yet: dsh_key_missing means the user must first set up the DeepSeek key, dsh_update_required means Kite on that computer must be updated; tell the user these in plain words and never the codes), shellAllowed (whether agents are explicitly allowed to use the computer's terminal), shellOnComputer (on, off, or unknown), and shellOffReason (local_off when the terminal was turned off on the computer, update_required when an older connector reports off, empty otherwise), allowed workspace folders (empty = any folder), default agent, default workspace folder (defaultWorkspace is the folder you set, empty = the computer's own; effectiveWorkspace is the one in use, workspaceSource says who chose it, defaultWorkspaceStale = the folder you set is no longer inside the allowed folders and is being ignored), agent order and each agent's default permission mode. Only computers the user owns." + adminRunSettingsDescription + " An agent row can include sandbox.state when its built-in sandbox needs support on this computer (suggested, stale, enabled, or failed)."
)

const adminRunSettingsDescription = " adminRun lists whether administrator operations are available, the reason when unavailable, the template names and accepted parameters, and any active operation."

func AgentInstallTools() []Tool {
	str := map[string]any{"type": "string"}
	tool := func(name, desc string, readOnly bool, props map[string]any) Tool {
		return Tool{Name: name, Description: desc, Annotations: &ToolAnnotations{ReadOnlyHint: readOnly}, InputSchema: map[string]any{"type": "object", "properties": props, "additionalProperties": false}}
	}
	return []Tool{
		tool(InstallAgent, AgentInstallToolDescription, false, map[string]any{"machineId": str, "agent": str, "confirmationToken": str}),
		tool(ListAgentInstalls, ListAgentInstallsDescription, true, map[string]any{"machineId": str, "agent": str}),
		tool(GetMachineSettings, GetMachineSettingsDescription, true, map[string]any{"machineId": str}),
	}
}
func AgentInstallToolForMethod(method string) string {
	switch method {
	case ListAgentInstalls, InstallAgent, GetMachineSettings:
		return method
	}
	return ""
}

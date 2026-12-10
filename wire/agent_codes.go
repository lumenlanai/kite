package wire

const (
	PermissionKindAsk            = "ask"
	PermissionKindPlan           = "plan"
	PermissionKindReadOnly       = "read_only"
	PermissionKindAcceptEdits    = "accept_edits"
	PermissionKindWorkspaceWrite = "workspace_write"
	PermissionKindAuto           = "auto"
	PermissionKindNoPrompt       = "no_prompt"
	PermissionKindAllowAll       = "allow_all"

	PermissionLimitNoSuggestedCommands = "no_suggested_commands"
	PermissionLimitSandboxKept         = "sandbox_kept"
	PermissionLimitBlocksDangerous     = "blocks_dangerous"
	PermissionLimitBuiltinToolsOnly    = "builtin_tools_only"

	AgentQuotaReadYes = "yes"
	AgentQuotaReadNo  = "no"

	AgentQuotaReasonLocalBilling   = "local_billing"
	AgentQuotaReasonNoUnifiedQuota = "no_unified_quota"
	AgentQuotaReasonNotExported    = "not_exported"

	AgentSayHiReasonBillingRisk = "billing_risk"
	AgentSayHiReasonOneShot     = "one_shot"

	AgentLoginWhereTUI   = "tui"
	AgentLoginWhereShell = "shell"

	TermInputCodePasteUnavailable = "paste_unavailable"
)

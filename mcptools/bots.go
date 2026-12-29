package sessiontools

import "github.com/lumenlanai/kite/wire"

const (
	BotList       = "kite_bot_list"
	BotGet        = "kite_bot_get"
	BotOptions    = "kite_bot_options"
	BotCreate     = "kite_bot_create"
	BotUpdate     = "kite_bot_update"
	BotPause      = "kite_bot_pause"
	BotResume     = "kite_bot_resume"
	BotTry        = "kite_bot_try"
	BotDelete     = "kite_bot_delete"
	BotListRuns   = "kite_bot_list_runs"
	BotGetRun     = "kite_bot_get_run"
	BotReadResult = "kite_bot_read_result"
	BotFollowUp   = "kite_bot_follow_up"
	SetTimezone   = "kite_set_timezone"
	BotPost       = "kite_bot_post"
)

func botToolDefinition(name, description string, properties map[string]any, required ...string) Tool {
	a := Mutating()
	if BotToolReadOnly(name) {
		a = ReadOnly()
	}
	return Tool{Name: name, Description: description, Annotations: a, InputSchema: map[string]any{
		"type": "object", "properties": properties, "required": append([]string{}, required...), "additionalProperties": false,
	}}
}

func BotTools() []Tool {
	str := func(n int) map[string]any { return map[string]any{"type": "string", "maxLength": n} }
	integer := func() map[string]any { return map[string]any{"type": "integer", "minimum": 0} }
	enum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	boolean := map[string]any{"type": "boolean"}
	object := func(p map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": p, "additionalProperties": false}
	}
	configuration := func() map[string]any {
		return map[string]any{
			"name": str(80), "brief": str(65536), "machineId": str(160), "agent": str(64), "model": str(120),
			"effort": str(16), "workdir": str(512), "offline": enum("skip", "catch_up"),
			"files":    enum(wire.BotFilesReadOnly, wire.BotFilesWrite),
			"services": map[string]any{"type": "array", "items": str(160)},
			"triggers": map[string]any{"type": "array", "minItems": 1, "maxItems": 4, "items": object(map[string]any{
				"kind": enum("daily", "weekly", "interval", "once", "event"), "time": str(5), "weekdays": map[string]any{
					"type": "array", "maxItems": 7, "items": map[string]any{"type": "integer", "minimum": 1, "maximum": 7},
				},
				"everyMinutes": map[string]any{"type": "integer", "minimum": 60, "maximum": 1440},
				"at":           str(16), "event": enum("group_mention", "session_waiting", "session_ended", "review_requested", "ci_failed", "session_stalled"),
				"groupId": str(40), "taskId": str(64),
			})},
			"deliver": object(map[string]any{"groupId": str(40), "decide": boolean, "notify": boolean,
				"notifyWhen": enum(wire.BotNotifyAlways, wire.BotNotifyIssues, wire.BotNotifyNever)}),
			"limits": object(map[string]any{"runUsdMicros": integer(), "monthUsdMicros": integer(), "runMinutes": integer(), "monthRuns": integer()}),
		}
	}
	bot := func() map[string]any { return map[string]any{"botId": str(40)} }
	run := func() map[string]any { return map[string]any{"botId": str(40), "runId": str(40)} }
	create, update := configuration(), configuration()
	create["idemKey"] = str(160)
	update["botId"], update["rev"] = str(40), integer()
	configCodes := CodeBotInvalid + ", " + CodeBotEventUnknown + ", " + CodeBotMachineUnknown + ", " +
		CodeBotAgentUnsupported + ", " + CodeBotGroupNotMember
	// 能改文件的风险与确认：两个写入工具都写明。
	fileRisk := " files=write lets the automation change and delete files on that computer and run commands without asking again; " +
		"a group mention that triggers it is followed too. Tell the user this before asking. Creating such an automation, turning it on, or changing one that has it " +
		"puts a card to the user and replies with decisionId; nothing is saved until they agree. Changing back to readOnly saves at once. " +
		"Omit files or deliver.notifyWhen on update to keep the current value. notifyWhen: always, issues (only when something is wrong) or never (results only; failures, missed and paused runs are always reported)."
	return []Tool{
		botToolDefinition(BotList, "List the account’s automations.", map[string]any{}),
		botToolDefinition(BotGet, "Read an automation. "+CodeBotNotFound+".", bot(), "botId"),
		botToolDefinition(BotOptions, "List available computers, agents, models, services, groups, events and the account timezone. agents can run read-only; writeCap marks those that can also use files=write, writeReason why not. otherAgents cannot run read-only (writeCap: files=write only). timezoneSet is false until the account stores one.", map[string]any{}),
		botToolDefinition(BotCreate, "Create an automation from an explicit schedule or event and a fixed computer. "+configCodes+", "+CodeBotTooMany+"."+fileRisk,
			create, "name", "brief", "triggers", "machineId", "agent", "workdir", "deliver"),
		botToolDefinition(BotUpdate, "Replace an automation configuration using its current revision. "+configCodes+", "+CodeBotRevConflict+"."+fileRisk,
			update, "botId", "rev", "name", "brief", "triggers", "machineId", "agent", "workdir", "deliver"),
		botToolDefinition(BotPause, "Pause an automation and skip future triggers while paused.", bot(), "botId"),
		botToolDefinition(BotResume, "Resume an automation from its next scheduled time. "+CodeBotOverLimit+".", bot(), "botId"),
		botToolDefinition(BotTry, "Run once with the configured limits. The run counts toward monthly cost and runs. A user-paused automation can still be tried; one paused by its limits cannot. "+CodeBotBusy+", "+
			CodeBotPaused+", "+CodeBotMachineOffline+", "+CodeBotMachineOutdated+", "+CodeBotOverLimit+", "+CodeBotLimitReached+".",
			map[string]any{"botId": str(40), "idemKey": str(116)}, "botId"),
		botToolDefinition(BotDelete, "Delete an automation by botId. The call puts the deletion to the user as a card and replies with decisionId; the result arrives in your conversation, and get_decision also shows it. After the user agrees it is deleted once; if the automation was changed after you asked, the outcome is preview_stale and nothing is deleted. Repeating the same request returns the same card. request_unavailable.",
			map[string]any{"botId": str(40), "confirmationToken": str(160)}),
		botToolDefinition(BotListRuns, "List an automation’s runs, newest first. Pass nextBefore as before for the next page.",
			map[string]any{"botId": str(40), "before": str(200), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50}}, "botId"),
		botToolDefinition(BotGetRun, "Read a run, its result, and its user confirmations. The blocked list can report ops_pending_limit or mcp_attended_required.", run(), "botId", "runId"),
		botToolDefinition(BotReadResult, "Read the full result of an automation run.", run(), "botId", "runId"),
		botToolDefinition(BotFollowUp, "Continue a finished run in an attended conversation. "+CodeBotRunNotFinished+".", run(), "botId", "runId"),
		botToolDefinition(SetTimezone, "Set the IANA account timezone and reschedule enabled automations. A browser suggestion only applies if the account has no timezone and no enabled automation would get a different next run; otherwise nothing changes and the stored value is returned. "+
			"Pass preview=true first: it changes nothing and returns affected (at most 3, those that will not run again first, nextAt null) and affectedTotal.",
			map[string]any{"tz": str(64), "source": enum("user", "browser"), "preview": boolean}, "tz"),
	}
}

func BotPostTool() Tool {
	return botToolDefinition(BotPost, "Post to this automation’s configured group. "+CodeBotToolNotAllowed+", "+CodeBotGroupTopicClosed+".",
		map[string]any{"text": map[string]any{"type": "string", "maxLength": 65536}, "idemKey": map[string]any{"type": "string", "maxLength": 100}}, "text")
}

func BotToolForMethod(name string) string {
	switch name {
	case BotList, BotGet, BotOptions, BotCreate, BotUpdate, BotPause, BotResume, BotTry, BotDelete,
		BotListRuns, BotGetRun, BotReadResult, BotFollowUp, SetTimezone, BotPost:
		return name
	}
	return ""
}

func BotToolReadOnly(name string) bool {
	switch name {
	case BotList, BotGet, BotOptions, BotListRuns, BotGetRun, BotReadResult:
		return true
	}
	return false
}

// BotToolAllowlist is shared by the relay and daemon tool boundaries.
var BotToolAllowlist = map[string]bool{
	List: true, Get: true, ListHistory: true, SearchHistory: true, ReadConversation: true, ListConversationUtterances: true,
	FindAction: true, GetActionResumePack: true, ReadActionDoc: true, ListActionFiles: true, ListActionLog: true, ListActionTodos: true,
	GroupGet: true, GroupReadMessages: true, GroupReadFile: true,
	MemoryOverview: true, MemorySearch: true, "kite_lookup_workspace": true, "kite_list_workspaces": true,
	BotGet: true, BotListRuns: true, BotGetRun: true, BotReadResult: true, BotPost: true,
	wire.MethodMCPServicesList: true, wire.MethodMCPServicesCall: true,
	ListNotifyChannels: true, SetNotifySubscription: true,
}

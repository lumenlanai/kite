package sessiontools

// 智能体推进任务和请求用户决定的工具。
//
// 远程 MCP（智能体凭据）与会话内本地 MCP（daemon 注入）看到的是同一组定义：名字、参数与语义只在这里写一次。
// 本地那一侧由 daemon 原样转给 relay（wire.ActionToolRequest），守门、限频、审计全在 relay。
//
// 🔴 两条硬约束：
//   - 任何一次等待都必须低于 MCP 客户端自己的单次调用上限（Claude Code 实测约 11 分钟）。到点返回
//     「仍在等」与续等用的游标 / decisionId，绝不让客户端先把调用掐断。
//   - 「没有答复」不是「拒绝」。待决项没有答复就结束（过期 / 撤回）与用户答复「不同意」分属两种状态。

import (
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
)

const (
	// RequestReview 请用户决定一条待决项（回复进你的对话，等不到不是拒绝）。
	RequestReview = "kite_request_review"
	// GetDecision 读一条待决项的当前状态与答复。
	ReadReviewImage = "kite_read_review_image"
	GetDecision     = "kite_get_decision"
	// ListDecisions 列出用户的待决队列（与网页「等你决定」同一份）。
	ListDecisions = "kite_list_decisions"
	// WithdrawDecision 发问方撤回自己发起的待决项（问题已不需要用户回答）。
	WithdrawDecision = "kite_withdraw_decision"
	// RetryDecision：用户已同意、但执行时失败（且可重试）的操作，重跑一次；不可重试的回 decision_not_retryable。
	RetryDecision = "kite_retry_decision"
	// NotifyUser 给用户发一条进展 / 完成 / 卡住通知（进通知中心并推到手机锁屏）。
	NotifyUser = "kite_notify_user"
	// WaitEvents 长轮询：等一组会话或待决项的状态变化，事件到达即返回。
	WaitEvents = "kite_wait_events"
	// HandoffTask 把陪同行动的主对话交给另一个对话：主对话上下文太长时用。
	HandoffTask = "kite_handoff_task"
	// EndAction 结束一条陪同行动并写下行动记录：先预览、凭确认执行。
	EndAction = "kite_end_action"
)

// 会话内本地 MCP 经 wire.ActionToolRequest 转发时用的方法名（与工具名一一对应，去掉 kite_ 前缀）。
const (
	MethodReadReviewImage  = "kite_read_review_image"
	MethodGetDecision      = "kite_get_decision"
	MethodListDecisions    = "kite_list_decisions"
	MethodWithdrawDecision = "kite_withdraw_decision"
	MethodRetryDecision    = "kite_retry_decision"
	MethodNotifyUser       = "kite_notify_user"
	MethodWaitEvents       = "kite_wait_events"
	MethodHandoffTask      = "kite_handoff_task"
	MethodEndAction        = "kite_end_action"
)

// LoopMethod 把工具名映射成转发方法名；不是本组工具返回空。
func LoopMethod(tool string) string {
	if IsAgentKey(tool) {
		return tool
	}
	switch tool {
	case ReadReviewImage:
		return MethodReadReviewImage
	case GetDecision:
		return MethodGetDecision
	case ListDecisions:
		return MethodListDecisions
	case WithdrawDecision:
		return MethodWithdrawDecision
	case RetryDecision:
		return MethodRetryDecision
	case NotifyUser:
		return MethodNotifyUser
	case WaitEvents:
		return MethodWaitEvents
	case HandoffTask:
		return MethodHandoffTask
	case EndAction:
		return MethodEndAction
	}
	if m := ActionCreateMethod(tool); m != "" {
		return m
	}
	if m := ReleaseMethod(tool); m != "" {
		return m
	}
	if m := DossierMethod(tool); m != "" {
		return m
	}
	if m := MachineUpdateMethod(tool); m != "" {
		return m
	}
	if m := RestartMethod(tool); m != "" {
		return m
	}
	if m := RuleMethod(tool); m != "" {
		return m
	}
	return MemberEventMethod(tool)
}

// LoopToolForMethod 是 LoopMethod 的反向映射。
func LoopToolForMethod(method string) string {
	if IsAgentKey(method) {
		return method
	}
	switch method {
	case MethodReadReviewImage:
		return ReadReviewImage
	case MethodGetDecision:
		return GetDecision
	case MethodListDecisions:
		return ListDecisions
	case MethodWithdrawDecision:
		return WithdrawDecision
	case MethodNotifyUser:
		return NotifyUser
	case MethodWaitEvents:
		return WaitEvents
	case MethodHandoffTask:
		return HandoffTask
	case MethodEndAction:
		return EndAction
	}
	if t := ActionCreateToolForMethod(method); t != "" {
		return t
	}
	if t := ReleaseToolForMethod(method); t != "" {
		return t
	}
	if t := DossierToolForMethod(method); t != "" {
		return t
	}
	for _, candidate := range MachineUpdateTools() {
		if MachineUpdateMethod(candidate.Name) == method {
			return candidate.Name
		}
	}
	if t := RestartToolForMethod(method); t != "" {
		return t
	}
	if t := RuleToolForMethod(method); t != "" {
		return t
	}
	return MemberEventToolForMethod(method)
}

// 事件等待的上限：会话内本地 MCP 走 daemon 的长连，可以等到 9 分钟；远程 MCP 走公网 HTTP，
// 生产反向代理对 /v1/ 的读超时是 60 秒，所以单次等待压在 50 秒内（到点返回、凭游标续等）。
const (
	WaitEventsLocalMax   = 9 * time.Minute
	WaitEventsLocalDef   = 5 * time.Minute
	WaitEventsRemoteMax  = 50 * time.Second
	WaitEventsRemoteDef  = 45 * time.Second
	NotifyMessageMaxRune = 500
	NotifyTitleMaxRune   = 60
)

// 通知种类（notify_user.kind）。
const (
	NotifyKindProgress = "progress"
	NotifyKindDone     = "done"
	NotifyKindBlocked  = "blocked"
)

// 事件种类（wait_events 返回的 events[].kind）。
const (
	EventSessionWaiting    = "session.waiting"    // 会话停下来等人（菜单 / 审批 / 待决项 / 原生提示）
	EventSessionIdle       = "session.idle"       // 智能体这一轮做完了，停在输入处
	EventSessionEnded      = "session.ended"      // 会话结束（进程退出）
	EventSessionNotice     = "session.notice"     // 会话里的智能体给用户发了一条通知（进展 / 完成 / 卡住）
	EventDecisionRequested = "decision.requested" // 发起了一条待决项
	EventReviewShots       = "review.shots"
	EventDecisionAnswered  = "decision.answered"  // 用户答复了
	EventDecisionExpired   = "decision.expired"   // 到期仍没有答复（不是拒绝）
	EventDecisionWithdrawn = "decision.withdrawn" // 被撤回（不是拒绝）
)

// LoopTools 返回这一组工具的定义。remote=true 给远程 MCP（等待上限 50 秒），false 给会话内本地 MCP。
func LoopTools(remote bool, extraKinds ...string) []Tool {
	str := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	waitMax, waitDef := int(WaitEventsLocalMax/time.Second), int(WaitEventsLocalDef/time.Second)
	if remote {
		waitMax, waitDef = int(WaitEventsRemoteMax/time.Second), int(WaitEventsRemoteDef/time.Second)
	}
	ids := map[string]any{"type": "array", "maxItems": 50, "items": str(160)}
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	tools := append([]Tool{
		{Name: ReadReviewImage, Annotations: ReadOnly(), Description: agenttext.T(agenttext.ZH, "review.loop.1", nil), InputSchema: obj(map[string]any{"decisionId": str(160), "imageId": str(40), "region": obj(map[string]any{"x": map[string]any{"type": "integer"}, "y": map[string]any{"type": "integer"}, "w": map[string]any{"type": "integer"}, "h": map[string]any{"type": "integer"}}, "x", "y", "w", "h"), "max_edge": map[string]any{"type": "integer", "minimum": 512, "maximum": 2048, "default": 1568}}, "decisionId", "imageId")},
		{
			Name:        GetDecision,
			Annotations: ReadOnly(),
			Description: "读一条待决项（request_review 发起的、等用户决定的事）的当前状态：pending 仍在等用户；" +
				"answered 用户已答复（answer 是答复原文，answeredBy=user 表示是用户本人在云鸢里答的）；" +
				"expired 到期仍没有答复、withdrawn 被撤回——这两种都**不是拒绝**，只是没有答复。" +
				"答复没能送进发问对话时另带 undeliverable（update_required 对方电脑需更新、更新后自动补送；gave_up 多次没送到、已停止重试）与 deliveryAttempts，answer 照常可读，不要因此重复发问。" +
				"decisionId 以 vw_ 开头的是 ask_to_show 的“请你看一眼”（kind=view）：返回 view（端口、路径、名称、说明、评审重点 reviewFocus、版本）、" +
				agenttext.T(agenttext.ZH, "review.loop.2", nil) +
				"shownAt（提醒首次出现在用户屏幕上，不代表看过）、openedAt（用户点开了这一页；只表示云鸢已为他签发进入票）与一句 meaning。" +
				"decisionId 以 cc_ 开头的是主持的“申请改达成条件”（kind=criteria_change）：返回 changes（每条改动的旧 → 新）、reason、status 与 outcome（applied 用户同意且已全部生效 / rejected 用户没同意 / stale 条件在申请之后被用户改过、没有应用）和一句 meaning。" +
				"decisionId 以 sr_ 开头的是密钥请求（kind=secret，request_secret 发起的“请用户粘贴一个密钥”）：只给元数据（谁想要什么密钥、用途、截止时间），没有值；" +
				"status 沿用 pending / answered / withdrawn / expired，cardStatus 是更细的 pending / approved / rejected / withdrawn / expired；actionable=false，表示这一步只能由用户本人在云鸢界面里粘贴或拒绝，智能体不能代做、也不要让用户把密钥贴进对话；" +
				"要取消自己发起的这一条用 cancel_secret_request（cancelTool 会标出来），看是否已可用用 get_secret_request。需要 secrets.read 权限。" +
				agenttext.T(agenttext.ZH, "d1.tool.decision.action_ask", nil) +
				"它出现在用户的「等你决定」里，只有用户本人能答，答复后会话按答复继续。带机器范围的凭据看不到。" +
				agenttext.T(agenttext.ZH, "d1.tool.decision.workflow", nil) +
				"用户回应过的是 answered，reply 是他的回应（approve / revise / continue / abort）；会话自己往下走了或已结束的是 withdrawn。批计划、继续、终止只有用户本人能做。带机器范围的凭据看不到。" +
				"decisionId 以 at_ 或 az_ 开头的是授权类请求（kind=access）：at_ 是智能体请求控制另一台电脑，az_ 是请求在另一台电脑上执行一项操作。" +
				"只返回骨架：sub（attach / command）、status、createdAt、expiresAt、originMachine / targetMachine 与一句 meaning，不含命令原文、理由、目录和智能体。" +
				"只有用户本人能在「等你决定」里处理；answered 表示授权已处理，不表示已经执行成功。带机器范围的凭据看不到（一律 not_found）。",
			InputSchema: obj(map[string]any{"decisionId": str(160)}, "decisionId"),
		},
		{
			Name:        ListDecisions,
			Annotations: ReadOnly(),
			Description: "列出用户的待决队列（与云鸢网页「等你决定」同一份）。status 省略时只列仍在等的；all 连已结束的一起列（最近的在前）。" +
				agenttext.T(agenttext.ZH, "d1.tool.decisions.kinds", agenttext.P{"mediaQuotesTool": PlatformListMediaQuotesTool}) +
				"只用来了解现状——答复必须由用户本人做，智能体不能替用户答复。" +
				agenttext.T(agenttext.ZH, "d1.tool.decisions.media_quote", agenttext.P{"mediaQuotesTool": PlatformListMediaQuotesTool}),
			InputSchema: obj(map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"pending", "all"}},
				"kind":   DecisionKindFilter(extraKinds...),
				"cursor": map[string]any{"type": "string", "maxLength": 300, "description": "仅 kind=secret：上一页的 nextCursor。"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			}),
		},
		{
			Name:        RetryDecision,
			Annotations: Mutating(),
			Description: "读一条审批卡的执行结局，必要时重试：只对已经同意、但执行时失败且可重试的操作有效；不可重试（校验、权限、请求已失效）回 decision_not_retryable。重试只生效一次，重复调用不会执行两遍。用户还没答复、已经生效或已被拒绝的卡不能用它。",
			InputSchema: obj(map[string]any{"decisionId": str(160)}, "decisionId"),
		},
		{
			Name:        WithdrawDecision,
			Annotations: Mutating(),
			Description: "撤回你自己发起的一条待决项：问题已经不需要用户回答时用（例如你已另找到答案）。只能撤回自己发起的；" +
				"撤回后它从用户的待决队列里消失，状态记为 withdrawn。" +
				"对 vw_ 开头的页面请求（ask_to_show）：多个发问方合并到同一条时，撤回只退出你自己（result=withdrawn_participant，remaining 是还在要的发问方数），" +
				"最后一个发问方撤回时才整条撤下（result=withdrawn）；不是发问方的调用返回 not_asker。" +
				"对 cc_ 开头的改条件申请（propose_action_criteria_change）：发问的主持（或此刻的主持）可以撤回，条件不变；其他调用返回 not_asker。" +
				"aq_ 开头的托管会话提问没有撤回（返回 not_asker）：前提不成立时云鸢会自己作废它，会话结束时一并作废。" +
				"wp_ 开头的工作流等待同样没有撤回（返回 not_asker）：不需要了由用户本人终止这场会话。" +
				"at_ / az_ 开头的授权类请求也没有撤回（返回 not_asker）：只能由用户本人处理。",
			InputSchema: obj(map[string]any{"decisionId": str(160)}, "decisionId"),
		},
		{
			Name:        NotifyUser,
			Annotations: Mutating(),
			Description: coreText("tool.notify_user.desc"),
			InputSchema: obj(map[string]any{
				"kind":    map[string]any{"type": "string", "enum": []string{NotifyKindProgress, NotifyKindDone, NotifyKindBlocked}},
				"message": map[string]any{"type": "string", "minLength": 1, "maxLength": NotifyMessageMaxRune * 4},
				"title":   str(NotifyTitleMaxRune * 4),
			}, "kind", "message"),
		},
		{
			Name:        WaitEvents,
			Annotations: Mutating(), // 认领并确认已送达的成员通知、推进行动的通知游标、登记等待租约（见 agent_loop.go agentWaitEvents）
			Description: agenttext.T(agenttext.ZH, "wait.tool.member_waiting", nil) + "对话（工具里叫 session）：等事件：你派出去的对话做完了一轮、停下来等人、结束了，或你关心的待决项被用户答复 / 过期 / 撤回时返回。" +
				"sessionIds、decisionIds 与 actionIds 都不给时，默认等「你派出的对话」与「你发起的待决项」。" +
				"actionIds 按事件的 detail.taskId 订阅某条行动（协理路没有对话时也要收到 lane.pushed / lane.ci）。" +
				"agent.install {machineId, agent, state, reason?} 在任何 installState 变化时发出，包括进入或离开 updating / updateFailed。事件只是提醒，以 get_machine_settings 为准。" +
				agenttext.T(agenttext.ZH, "wait.tool.return_conditions", agenttext.P{"default": waitDef, "max": waitMax}) +
				"拿返回的 cursor 再调一次即可接着等，不会漏事件。返回里的 watching 是被等对象此刻的状态，" +
				"不带 cursor 的首次调用给完整状态，据它判断「是不是早就做完了」；带 cursor 续等时只给仍在运行、仍待答复或本批有事件的对象，没有这些对象就省略 watching。摘要没有变化时也省略 digest。" +
				"Claude Code 推荐在后台运行命令 `kite-daemon wait-events`（同一语义，等到即退出、叫醒你，不占住这一轮）；" +
				"Codex / OpenCode 没有后台叫醒，不必阻塞等：你没在等时，云鸢会在你空闲时往你的终端送一条标明来源的提醒。",
			InputSchema: obj(map[string]any{
				"sessionIds":   ids,
				"decisionIds":  ids,
				"actionIds":    ids,
				"kinds":        map[string]any{"type": "array", "maxItems": 20, "items": str(48)},
				"classes":      map[string]any{"type": "array", "maxItems": 4, "items": str(16)},
				"minSeverity":  str(16),
				"cursor":       str(40),
				"wait_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": waitMax},
			}),
		},
		{
			Name:        HandoffTask,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：把陪同会话的主持的对话交给另一个对话来主持。你是某个任务的主持的对话、上下文已经很长（开始记混前面定下的事、" +
				"或快要被自动压缩）时用它：先写一份交接说明（任务目标、已定的决定、进展、未决事项、每个成员在做什么、下一步），" +
				"放进 summary；接手的对话从这份说明开始，不背你的全部上下文，需要细节时它会自己去读你的对话。" +
				"successorSessionId 不给时新开一个对话（同一台机器、同一目录、同一智能体）；给了就交给任务里那个在跑的对话。" +
				"接手对话正在作答时返回 successor_waiting_question，交接尚未成立，等它答完再发起交接。" +
				"closePrevious 默认 true：交接成立后关闭你这个对话并把它从对话列表移除（你发起的，云鸢等你这一轮回复完再收，不会截断你还没说完的话；对话记录和归档都保留）。" +
				"用户在网页上已经确认过交接时，云鸢会在你的对话里给出 requestId：带上它和 summary 直接执行，不必再问用户。" +
				"否则第一次调用只拿预览（谁接手、会不会关掉你），把它告诉用户、得到同意后只带 confirmationToken 再调一次；确认是幂等的。" +
				"远程调用（不在任务的对话里）时必须给 taskId。",
			InputSchema: obj(map[string]any{
				"taskId":             str(64),
				"requestId":          str(64),
				"summary":            map[string]any{"type": "string", "maxLength": 32000},
				"successorSessionId": str(160),
				"closePrevious":      map[string]any{"type": "boolean"},
				"confirmationToken":  str(200),
			}),
		},
		{
			Name:        EndAction,
			Annotations: Mutating(),
			Description: "会话（工具里叫 action）：结束一条陪同会话（主持的对话 + 它派出的成员），并把这次任务写进会话记录：目标、成员的对话各自的结论、" +
				"产出、结束原因。事情做完了、不做了、或要换个方式做时用；只是暂时停一停不要用。" +
				"summary 填你写的收尾记录——写给以后回来翻记录的人：目标、做了什么、产出（PR / 版本 / 文件 / 证据路径，写全链接或路径）、" +
				"每个成员的结论、没做完或留给以后的事。reason：done 做完了（默认）/ abandoned 不做了 / changed_course 换个方式做 / other；note 一句补充。" +
				"结束时会把成员的对话一并收起：在跑的先关闭、停下后从对话列表移除，已关闭的（含还能继续的）直接移除；机器离线的（挂起、在跑却连不上机器、或被云鸢判为已结束而机器还没上线确认的）不会立刻删，等那台机器重新上线、云鸢确认机器上的进程已结束（没报活，或补发结束指令后收到结束回报；还在跑的先关闭）才移除。会话记录、成员快照和对话归档都保留，以后仍可用 get_action 与归档工具回看，但被移除的对话不能再恢复（包括还能继续的）。" +
				"结束后收起在后台进行：get_action 里成员 tidying=true 表示正在收起，waitingOnline=true 表示机器离线、上线后自动收起，这两种都不要自己去关、去删；只有收起结束后仍带 notTidied=true 的（重试用尽、已放弃）才需要手动处理。收起放弃的、以及结束会话之后用户对它操作过（恢复、在终端里输入、发送消息、答菜单、改名；终端自己自动发出的应答不算）的成员，之后不会再被自动收起。" +
				"closeSessionIds 不给时：会话里仍在对话列表中的主持的对话与成员（在跑与否）都收起；给了就只收起列出的这些，没列出的保留（解除归属、继续存在；空数组 = 一个都不收起）。要全部收起就别传 closeSessionIds，不要只列在跑的——已关闭、还能继续的成员不在名单里就会留在对话列表里。" +
				"你自己是主持的对话时也在收起名单里：云鸢等你这一轮回复完（最多十分钟）再关闭并移除你，不会截断你正在写的回复，所以不要为了怕被打断把自己列为保留——保留下来的主持的对话会脱离会话，成为没人认领的孤立对话。" +
				"用户在网页上已经确认过结束时，云鸢会在你的对话里给出 requestId：带上它和 summary 直接执行，不必再问用户。" +
				"否则第一次调用只拿预览。预览 status=blocked 时 blockers 把所有没过的门（达成条件、复盘）一次列全，逐项处理后再重新预览（处理办法见 Skill『结束会话』），mainReach.canAsk=false 时不要请主持的对话写；门全过才有确认票（sessions 里每个对话的 state 与 effect：close_and_remove 先关闭再移除、remove 直接移除、close_and_remove_when_online 机器离线上线后再关再移除、keep 保留；state=resumable 的对话收起后不能再继续，要向用户说明），把它告诉用户、得到同意后只带 confirmationToken 再调一次；确认是幂等的，" +
				"已经结束的会话再结束只回现状。不在这个会话里调用时（远程，或你是派出它的另一个会话的主持的对话）必须给 actionId（tk_ 开头，取自 list_actions 的 companions）；这个会话自己的成员不能结束它。" +
				"机器离线、被云鸢判为已结束的成员会显示 removeNow=true：机器上线前不会自动移除，用户确认后可用 remove_session 现在移除（机器上的进程可能还在跑，先告诉用户）。" +
				"结束后用 get_action 读这个会话的记录。",
			InputSchema: obj(map[string]any{
				"actionId":          str(64),
				"requestId":         str(64),
				"summary":           map[string]any{"type": "string", "maxLength": 32000},
				"reason":            map[string]any{"type": "string", "enum": []string{"done", "abandoned", "changed_course", "other"}},
				"note":              map[string]any{"type": "string", "maxLength": 500},
				"closeSessionIds":   map[string]any{"type": "array", "maxItems": 64, "items": str(160)},
				"confirmationToken": str(200),
			}),
		},
	}, append(append(append(append(MemberEventTools(remote), ActionCreateTools()...), ReleaseTools()...), DossierTools()...), RuleTools()...)...)
	// 项目页两件只读工具：远程凭据和用户自己的会话 MCP 已经通过 workbench 清单列出，只有会话内本地 MCP（remote=false）要在这里补上，
	// 否则新会话里的智能体绑定行动时查不到项目与里程碑编号。
	if !remote {
		tools = append(tools, ProjectTools()...)
	}
	return append(tools, AgentKeyTools()...)
}

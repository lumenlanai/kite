package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const (
	ListMemberEvents    = "kite_list_member_events"
	SetMemberEvents     = "kite_set_member_events"
	SetDispatchNotify   = "kite_set_dispatch_notify"
	EventSessionStalled = "session.stalled"
	// EventSessionStalledByModel —— 这一轮因模型侧错误停下；与 stalled（无输出兜底）、idle（做完了）互斥。
	EventSessionStalledByModel = "session.stalled_by_model"
	EventSessionResumed        = "session.resumed"
)

func MemberEventMethod(tool string) string {
	switch tool {
	case ListMemberEvents:
		return "kite_list_member_events"
	case SetMemberEvents:
		return "kite_set_member_events"
	case SetDispatchNotify:
		return "kite_set_dispatch_notify"
	case ReportStatus:
		return "kite_report_status"
	}
	return ""
}
func MemberEventToolForMethod(method string) string {
	switch method {
	case "kite_list_member_events":
		return ListMemberEvents
	case "kite_set_member_events":
		return SetMemberEvents
	case "kite_set_dispatch_notify":
		return SetDispatchNotify
	case "kite_report_status":
		return ReportStatus
	}
	return ""
}
func MemberEventTools(remote bool) []Tool {
	tools := []Tool{
		// ListMemberEvents 只读查询；保留写类声明，免得已授权的调用方因注解变化被重新询问。
		{Name: ListMemberEvents, Annotations: Mutating(), Description: agenttext.T(agenttext.ZH, "member_events.tool.list", nil) +
			"只返回你有权看的成员的动态，网页上能看到的不一定都在；按权限过滤后一页可能不满，以 hasOlder 为准继续翻。结束的会话长期保存最近 2000 条：trimmed 为 true 表示超出上限、更早的确实没有保留；mayHaveExpired 为 true 表示会话开始得早、更早的可能已过留存期（不代表一定丢了）；final 为 true 表示结束后稳定窗口内的动态都已收进来（之后才落下的，例如挂起的成员等机器上线才被收起，会在收起完成后补进来）。", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"cursor": map[string]any{"type": "string", "maxLength": 40}, "wait_seconds": map[string]any{"type": "integer", "minimum": 0, "description": agenttext.T(agenttext.ZH, "member_events.tool.wait_seconds", nil)},
			"task_id": map[string]any{"type": "string", "maxLength": 64}, "before": map[string]any{"type": "string", "maxLength": 40}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}}}},
		{Name: SetMemberEvents, Annotations: Mutating(), Description: "会话（工具里叫 action）：调整你主持任务的成员通知：选择唤醒事件、普通通知间隔和无输出多久算卡住。等输入通知不受普通间隔限制；模型报错停下为 session.stalled_by_model：已排自动续接是 routine，其余是 outcome；用 get_session 看原因、熔断和续接结果，再决定是否手动续。设置只影响注入，事件日志仍完整保留。", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"taskId", "events", "intervalSeconds", "stalledSeconds"}, "properties": map[string]any{"taskId": map[string]any{"type": "string", "maxLength": 64}, "events": map[string]any{"type": "array", "maxItems": 10, "items": map[string]any{"type": "string", "enum": []string{EventSubmissionRequested, EventSessionIdle, EventSessionWaiting, EventSessionStalled, EventSessionStalledByModel, EventSessionEnded, EventSessionResumed, EventSessionStatus, EventSessionNotice, EventSessionBackground}}}, "intervalSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 3600}, "stalledSeconds": map[string]any{"type": "integer", "minimum": 120, "maximum": 86400}}}},
		{Name: SetDispatchNotify, Annotations: Mutating(), Description: agenttext.T(agenttext.ZH, "member_events.tool.dispatch_notify", nil), InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"sessionId", "enabled"}, "properties": map[string]any{"sessionId": map[string]any{"type": "string", "maxLength": 160}, "enabled": map[string]any{"type": "boolean"}}}},
	}
	if remote {
		return ArgumentTools(tools)
	}
	refs := map[string]any{"type": "array", "maxItems": 10, "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "value"}, "properties": map[string]any{
		"type": map[string]any{"type": "string", "enum": []string{"file", "decision", "url", "commit", "pr", "session"}}, "value": map[string]any{"type": "string", "maxLength": 500}}}}
	need := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind"}, "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"input", "approval", "choice"}}, "question": map[string]any{"type": "string", "maxLength": 300}}}
	return append(tools, Tool{Name: ReportStatus, Annotations: Mutating(), Description: "对话（工具里叫 session）：向派你出来的对话声明你此刻的状态（你是被派出的对话时用）。云鸢自己能看出你停在审批 / 菜单上、或这一轮结束但后台还有任务在跑，这些不用声明；" +
		"它看不出来的才用这个：需要派发者给信息（needs_input）或批准（needs_approval，附 need）、阶段交付（delivered）、全部完成（done）、失败（failed）、受阻（blocked）。progress 只入事件流、不打扰派发者。" +
		"summary 一句话写结论（不贴日志），refs 给文件路径 / 决策编号 / 链接等指向。这是你的自述，不是用户授权。", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "summary"}, "properties": map[string]any{
		"state": map[string]any{"type": "string", "enum": StatusStates}, "summary": map[string]any{"type": "string", "minLength": 1, "maxLength": 800}, "refs": refs, "need": need}}})
}

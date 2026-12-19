package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

// ErrToolRetired 是已下线工具被按名字调用时的错误码。
const ErrToolRetired = "tool_retired"

// waitRetiredHint 给照旧习惯调用等待工具的智能体：立即返回，告诉它进展会被推送、要看状态用哪些查询。
// 这句提示与 RetiredToolError 在 v0.52.0 删除（在线的智能体都已拿到不含等待工具的 Skill 之后）。
var waitRetiredHint = agenttext.T(agenttext.ZH, "tool.wait_events.retired", nil)

// RetiredReadTools 是替代等待的查询工具。
var RetiredReadTools = []string{"kite_list_sessions", "kite_get_session", "kite_get_action_digest", "kite_get_decision"}

// RetiredToolError 是已下线工具的结构化原因：MCP 回 content 文本，同时把 Detail 放进 structuredContent。
type RetiredToolError struct {
	Tool string
}

func (e *RetiredToolError) Error() string { return ErrToolRetired + "：" + waitRetiredHint }

// Detail 是 structuredContent。
func (e *RetiredToolError) Detail() map[string]any {
	return map[string]any{"error": ErrToolRetired, "tool": e.Tool, "replacedBy": "push", "read": RetiredReadTools, "message": waitRetiredHint}
}

// WaitEventsRetired 是 kite_wait_events 下线后的回答。
func WaitEventsRetired() error { return &RetiredToolError{Tool: WaitEvents} }

// WaitRetiredHint 供不走工具调用的入口（命令行、查询工具的等待参数）复用同一句提示。
func WaitRetiredHint() string { return waitRetiredHint }

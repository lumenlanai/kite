package sessiontools

import (
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 托管观察与有限次定时器的六个工具。
// 观察：成员把命令交给云鸢，在它自己的电脑上代跑，结束时叫醒它。relay 只落库和转发，从不执行。
// 定时器：只存在 relay；次数有上限，用完即停并通知派发者。
const (
	StartWatch  = "kite_start_watch"
	GetWatch    = "kite_get_watch"
	CancelWatch = "kite_cancel_watch"
	ResumeWatch = "kite_resume_watch"
	SetTimer    = "kite_set_timer"
	CancelTimer = "kite_cancel_timer"

	// EventSessionTimerExhausted：定时器次数用完并已停止，通知派发者。detail {note, fired}。
	EventSessionTimerExhausted = "session.timer_exhausted"
)

// WatchToolNames 是本组全部工具名（能力过滤、Skill 点名核对都用它）。
func WatchToolNames() []string {
	return []string{StartWatch, GetWatch, CancelWatch, ResumeWatch, SetTimer, CancelTimer}
}

// IsWatch 判断是不是本组工具。
func IsWatch(name string) bool {
	switch name {
	case StartWatch, GetWatch, CancelWatch, ResumeWatch, SetTimer, CancelTimer:
		return true
	}
	return false
}

// IsWatchRead：只读的那一件。
func IsWatchRead(name string) bool { return name == GetWatch }

// WatchMethod 把工具名映射成会话内本地 MCP 转发给 relay 的方法名（与工具正名一致）。
func WatchMethod(tool string) string {
	if IsWatch(tool) {
		return tool
	}
	return ""
}

// WatchToolForMethod 是 WatchMethod 的反向映射。
func WatchToolForMethod(method string) string {
	if IsWatch(method) {
		return method
	}
	return ""
}

// WatchTools 返回本组工具的定义。远程和会话内本地两侧看到同一份；谁能调由 relay 判。
func WatchTools() []Tool {
	str := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	stepProps := map[string]any{
		"label":          str(wire.WatchMaxLabelRunes * 4),
		"command":        str(wire.WatchMaxCommandBytes),
		"file":           str(1024),
		"shell":          map[string]any{"type": "string", "enum": []string{"auto", "bash", "sh", "zsh", "pwsh", "powershell", "cmd"}},
		"timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": wire.WatchMaxTimeoutSeconds},
		"onSuccess":      map[string]any{"type": "string", "enum": []string{wire.WatchOnSuccessContinue, wire.WatchOnSuccessNotify, wire.WatchOnSuccessPause}},
		"onFailure":      map[string]any{"type": "string", "enum": []string{wire.WatchOnFailureStop, wire.WatchOnFailureContinue}},
	}
	return []Tool{
		{
			Name:        StartWatch,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "watch.tool.start", nil),
			InputSchema: obj(map[string]any{
				"command":        str(wire.WatchMaxCommandBytes),
				"steps":          map[string]any{"type": "array", "maxItems": wire.WatchMaxSteps, "items": obj(stepProps, "label")},
				"label":          str(wire.WatchMaxLabelRunes * 4),
				"timeoutSeconds": map[string]any{"type": "integer", "minimum": wire.WatchMinTimeoutSeconds, "maximum": wire.WatchMaxTimeoutSeconds},
				"shell":          map[string]any{"type": "string", "enum": []string{"auto", "bash", "sh", "zsh", "pwsh", "powershell", "cmd"}},
				"workdir":        str(1024),
				"logPath":        str(1024),
				"idempotencyKey": str(80),
			}),
		},
		{
			Name:        GetWatch,
			Annotations: ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "watch.tool.get", nil),
			InputSchema: obj(map[string]any{"watchId": str(40), "tailLines": map[string]any{"type": "integer", "minimum": 1, "maximum": wire.WatchGetTailMaxLines}}, "watchId"),
		},
		{
			Name:        CancelWatch,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "watch.tool.cancel", nil),
			InputSchema: obj(map[string]any{"watchId": str(40)}, "watchId"),
		},
		{
			Name:        ResumeWatch,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "watch.tool.resume", nil),
			InputSchema: obj(map[string]any{"watchId": str(40), "step": map[string]any{"type": "integer", "minimum": 1, "maximum": wire.WatchMaxSteps}}, "watchId", "step"),
		},
		{
			Name:        SetTimer,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "watch.tool.timer_set", nil),
			InputSchema: obj(map[string]any{
				"delaySeconds":   map[string]any{"type": "integer", "minimum": wire.TimerMinDelaySeconds, "maximum": wire.TimerMaxDelaySeconds},
				"maxWakes":       map[string]any{"type": "integer", "minimum": 1, "maximum": wire.TimerMaxWakes},
				"everySeconds":   map[string]any{"type": "integer", "minimum": wire.TimerMinEverySeconds, "maximum": wire.TimerMaxEverySeconds},
				"note":           map[string]any{"type": "string", "minLength": 1, "maxLength": wire.TimerNoteMaxRunes * 4},
				"idempotencyKey": str(80),
			}, "delaySeconds", "maxWakes", "note"),
		},
		{
			Name:        CancelTimer,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "watch.tool.timer_cancel", nil),
			InputSchema: obj(map[string]any{"timerId": str(40)}, "timerId"),
		},
	}
}

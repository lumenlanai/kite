package daemon

import (
	"strings"
	"sync"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// pty_wakeup.go —— Claude Code 的定时唤醒（ScheduleWakeup，/loop 动态模式）。
//
// 成员用它暂停：定好几分钟后回来，这一轮就收尾。收尾时没有后台 shell，Stop 载荷的 background_tasks 是空的，
// relay 看到的就是「停下了」（session.idle），派发者被叫醒——可成员只是在等时间，到点会自己续上。
// 可靠信号是 ScheduleWakeup 工具自己的 PostToolUse 钩子：它在这一轮里成功返回，且没有带 stop:true，
// 这一轮收尾时就有一个挂着的唤醒。钩子载荷和 Stop 载荷都带同一个 prompt_id，按它对上，
// 对不上（唤醒到点后成员开了新的一轮、用户插话开了新的一轮）一律当没有挂着的唤醒。
// 读不到钩子（socket 没连上、旧版 Claude Code 没有工具钩子）时这里什么也没记，照旧报 idle——宁可多报不可漏报。

const (
	wakeupToolName = "ScheduleWakeup"
	// wakeupTaskType 是挂在这一轮 turn.done 的 Background 里的一项：relay 按「仍有后台工作」记 session.background。
	wakeupTaskType   = "wakeup"
	wakeupTaskStatus = "pending"
)

// wakeupLatch 记最近一次成功挂上唤醒的那一轮（prompt_id）。
type wakeupLatch struct {
	mu     sync.Mutex
	prompt string
}

// observe 喂一条 Claude 执行钩子。只看 ScheduleWakeup 的 PostToolUse：带 stop:true 的是结束循环，清掉；
// 失败（PostToolUseFailure）没有挂上新的唤醒，不改记录。
func (w *wakeupLatch) observe(sig convproj.ToolSignal) {
	if sig.ToolName != wakeupToolName || sig.Event != convproj.ToolPost {
		return
	}
	prompt := strings.TrimSpace(sig.PromptID)
	if prompt == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if sig.Input.Stop {
		if w.prompt == prompt {
			w.prompt = ""
		}
		return
	}
	w.prompt = prompt
}

// pendingFor 说这一轮（prompt_id）收尾时是否挂着唤醒。
func (w *wakeupLatch) pendingFor(prompt string) bool {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prompt == prompt
}

// withWakeupTask 把「挂着的唤醒」补进这一轮的后台清单（上限与 Stop 载荷一样 10 项）。
func withWakeupTask(tasks []wire.BackgroundTask) []wire.BackgroundTask {
	for _, task := range tasks {
		if task.Type == wakeupTaskType {
			return tasks
		}
	}
	out := append([]wire.BackgroundTask{{Type: wakeupTaskType, Status: wakeupTaskStatus, Description: "定时唤醒"}}, tasks...)
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

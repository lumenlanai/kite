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
// 可靠信号是 ScheduleWakeup 工具自己的钩子：设定 = 这一轮里它成功返回（PostToolUse）且没带 stop:true；
// 取消 = 带 stop:true 的调用（PreToolUse 一到就算，不等 Post——Post 可能丢）。钩子载荷和 Stop 载荷都带同一个
// prompt_id，按它对上。
//
// 判定宁可多报不可漏报：这一轮只有设定、没有任何取消，才补一项 wakeup；出现过取消（不论先后、不论只收到
// Pre）、对不上 prompt_id、读不到钩子，一律不补，照旧报 idle。记录跟着轮次走：收尾时一次性取走并清空，
// 已收尾的轮次再到的迟到信号直接丢弃，不会碰下一轮新挂上的设定。

const (
	wakeupToolName = "ScheduleWakeup"
	// wakeupTaskType 是挂在这一轮 turn.done 的 Background 里的一项：relay 按「仍有后台工作」记 session.background。
	wakeupTaskType   = "wakeup"
	wakeupTaskStatus = "pending"
	// wakeupTaskCap 与 Stop 载荷解析出的后台清单上限一致。
	wakeupTaskCap = 10
	// wakeupClosedKeep 是记住的已收尾轮次个数（迟到信号按它丢弃）。
	wakeupClosedKeep = 16
)

// wakeupLatch 记当前这一轮的唤醒设定与取消，按工具调用编号去重。
type wakeupLatch struct {
	mu      sync.Mutex
	prompt  string
	sets    map[string]struct{}
	cancels map[string]struct{}
	closed  []string
}

// observe 喂一条 Claude 执行钩子。
func (w *wakeupLatch) observe(sig convproj.ToolSignal) {
	if sig.ToolName != wakeupToolName {
		return
	}
	prompt, id := strings.TrimSpace(sig.PromptID), strings.TrimSpace(sig.ToolUseID)
	if prompt == "" || id == "" {
		return
	}
	var cancel bool
	switch sig.Event {
	case convproj.ToolPre:
		if !sig.StopLoop {
			return
		}
		cancel = true
	case convproj.ToolPost:
		cancel = sig.StopLoop
	default:
		return // 失败的调用没有挂上新的唤醒；它的 Pre（若是取消）已经算过了
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, done := range w.closed {
		if done == prompt {
			return
		}
	}
	if w.prompt != prompt {
		w.prompt, w.sets, w.cancels = prompt, map[string]struct{}{}, map[string]struct{}{}
	}
	if cancel {
		w.cancels[id] = struct{}{}
	} else {
		w.sets[id] = struct{}{}
	}
}

// take 在这一轮（prompt_id）收尾时一次性取走记录：返回此刻是否挂着唤醒，并清空这一轮的记录、
// 把这一轮记为已收尾。重复调用（含同一 prompt_id 的重放）一律返回 false。
func (w *wakeupLatch) take(prompt string) bool {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	pending := false
	if w.prompt == prompt {
		pending = len(w.sets) > 0 && len(w.cancels) == 0
		w.prompt, w.sets, w.cancels = "", nil, nil
	}
	for _, done := range w.closed {
		if done == prompt {
			return pending
		}
	}
	w.closed = append(w.closed, prompt)
	if len(w.closed) > wakeupClosedKeep {
		w.closed = w.closed[len(w.closed)-wakeupClosedKeep:]
	}
	return pending
}

// wakeupTakerFor 返回取走这一轮唤醒记录的函数：不是 Claude 载体的会话恒为 false。取走是幂等的，
// 成功、失败、被中断的轮次都要调用，取走后记录清空，之后的轮次不能再命中。
func wakeupTakerFor(sess any, vendor, prompt string) func() bool {
	if ps, ok := sess.(*ptySession); ok && carrierFor(vendor) == carrierClaudeTx {
		return func() bool { return ps.wakeup.take(prompt) }
	}
	return func() bool { return false }
}

// withWakeupTask 返回补上「挂着的唤醒」的上行副本（不改入参）：清单不满就追加；已满时顶掉一项已结束的；
// 全是没结束的就原样返回——此时 relay 本来就会记成后台。
func withWakeupTask(tasks []wire.BackgroundTask) []wire.BackgroundTask {
	for _, task := range tasks {
		if task.Type == wakeupTaskType {
			return tasks
		}
	}
	wake := wire.BackgroundTask{Type: wakeupTaskType, Status: wakeupTaskStatus}
	out := append([]wire.BackgroundTask(nil), tasks...)
	if len(out) < wakeupTaskCap {
		return append(out, wake)
	}
	for i := range out {
		if backgroundFinished(out[i].Status) {
			out[i] = wake
			return out
		}
	}
	return tasks
}

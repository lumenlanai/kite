package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// blocked_probe.go —— 会话阻塞信号探测。
//
// 真 TUI 转向后 PTY 只有渲染好的终端字节，relay/web 无从得知「agent 正卡着等人」。本文件把 daemon
// 早已会算、只在自更新避让时用的 `awaitingInput()`（屏尾结构化菜单 = 卡在原生 permission /
// AskUserQuestion / plan-review 提示）周期上行，并叠 claude transcript 尾部**未配对 tool_use** 取
// 「卡在什么工具上」的语义：
//
//   - **活性判据 = 屏上有菜单**（awaitingInput）：区分「卡着等人」与「长命令在跑」——后者屏上无菜单、
// 不报。误报会点亮假灯，**置信度不足一律不报**（同款红线）。
//   - **语义判据 = transcript 未配对 tool_use**（仅 claude，实测台账③）：assistant 的 tool_use 记录在
//     agent 开始等的那一刻就已落盘（实测 84 分钟后才出现配对 tool_result），尾部未配对 = 实时、结构化、
//     带工具名。读不到 transcript 时只有活性判据（Tool 空）。
// 只为 Claude 会话上报。Codex 的 rollout 首轮才落盘，无法及时提供信号，
// OpenCode 的 SQLite 记录同样不提供实时信号。
//
// 上行帧 session.blocked 只在**翻转时**发（blocked 变化 / blocked 中工具名变化），relay 据此点亮/熄灭
// 「等待中」灯（buildFleetSnapshot 折进 waitingAgents）。

// blockedProbeInterval 是阻塞探测周期。探测成本 = 每个 claude 会话一次屏尾快照 + （阻塞时）一次
// transcript 尾读（128KB 有界 + fsCall 超时），10s 一轮对灯的时延足够、对 daemon 无感。
const blockedProbeInterval = 10 * time.Second

// blockedProbeLoop 周期探测各会话阻塞态、翻转时上行 session.blocked（daemon 常驻，ctx 取消退出）。
func (l *RelayLink) blockedProbeLoop(ctx context.Context) {
	if !l.cfg.BlockedProbe {
		return
	}
	tick := time.NewTicker(blockedProbeInterval)
	defer tick.Stop()
	last := map[string]wire.SessionBlocked{} // sessionID → 上次上报态（含 blocked=false 的静默基线）
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		states := l.sup.BlockedSessions()
		seen := make(map[string]bool, len(states))
		for _, st := range states {
			seen[st.SessionID] = true
			prev, had := last[st.SessionID]
			if ps, _ := l.sup.deliveryTarget(st.SessionID); ps != nil && len(ps.tty.programStatus.states) > 0 {
				tool := st.Tool
				if !st.Blocked {
					tool = prev.Tool
				}
				kind := ""
				switch {
				case tool == "AskUserQuestion":
					kind = "question"
				case tool != "":
					kind = "permission"
				}
				if kind != "" && ps.programStatus.covers(ps.tty.programStatus, "blocked", kind) {
					continue
				}
			}
			if had && prev.Blocked == st.Blocked && prev.Tool == st.Tool {
				continue // 无翻转不刷帧
			}
			last[st.SessionID] = st
			if !had && !st.Blocked {
				continue // 新会话的初始 false 态：无需上报（relay 默认即不亮灯）
			}
			// Route the sampled fallback through the same per-session outcome latch as native hooks.
			// Otherwise a menu that appears in turn.done's final-check -> outbox-fsync gap can be
			// emitted later as a contradictory waiting terminal state.
			if l.sup.setTUIBlocked(st.SessionID, l.sup.sessionVendor(st.SessionID), st.Blocked, st.Tool, st.Source, "", 0) {
				l.log.Debug("会话阻塞态翻转上报", zap.String("session", st.SessionID),
					zap.Bool("blocked", st.Blocked), zap.String("tool", st.Tool))
			}
		}
		// 会话已消失：曾报 blocked=true 的补发 false 收口（belt&braces——relay 在 session.done 也会清）。
		for id, prev := range last {
			if seen[id] {
				continue
			}
			delete(last, id)
			if prev.Blocked {
				if f, err := wire.NewFrame(wire.TypeSessionBlocked,
					wire.SessionBlocked{SessionID: id, Blocked: false}); err == nil {
					l.emit(f)
				}
			}
		}
	}
}

// BlockedSessions 计算此刻各 **claude agent 会话**的阻塞态。
// 锁序沿 ActiveSessions 范式：先持 p.mu 快照会话集，释锁后再逐个扫屏（Snapshot 取 emuMu，不嵌套持锁）。
// 仅 claude 有探测器（menuDetect + transcript），codex/opencode/shell 不在返回集（诚实无信号，不臆造）。
func (p *ProcSupervisor) BlockedSessions() []wire.SessionBlocked {
	type cand struct {
		id        string
		sess      awaitInputProbe
		ended     runtimeEndedProbe
		workspace string
		archiveID string
	}
	p.mu.Lock()
	cands := make([]cand, 0, len(p.sessions))
	for id, s := range p.sessions {
		meta := p.sessMeta[id]
		if meta.kind == wire.SessionKindShell || nativePanelFor(wire.VendorOf(meta.vendor)) == nil {
			continue
		}
		aw, ok := s.(awaitInputProbe)
		if !ok {
			continue
		}
		c := cand{id: id, sess: aw, workspace: meta.workspace, archiveID: meta.archiveID}
		if e, ok := s.(runtimeEndedProbe); ok {
			c.ended = e
		}
		cands = append(cands, c)
	}
	p.mu.Unlock()

	out := make([]wire.SessionBlocked, 0, len(cands))
	for _, c := range cands {
		st := wire.SessionBlocked{SessionID: c.id}
		if c.ended != nil && c.ended.runtimeEnded() {
			out = append(out, st) // 已退出残项：blocked=false（清灯）
			continue
		}
		if c.sess.awaitingInput() {
			st.Blocked = true
			st.Source = "menu"
			// 语义叠加：transcript 尾部未配对 tool_use 的工具名（读不到 / 无未配对 → Tool 空，只有活性判据）。
			if c.archiveID != "" {
				if tool := latestUnpairedToolUse(c.workspace, c.archiveID); tool != "" {
					st.Tool = tool
					st.Source = "menu+transcript"
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// latestUnpairedToolUse 读 claude transcript 尾（有界 + 超时，复用 ai-title 的定位/读取件），
// 返回最近一个**未配对 tool_use** 的工具名；无 / 读不到返回 ""（诚实降级，不臆造）。
func latestUnpairedToolUse(workspace, sessionID string) string {
	path, err := locateClaudeTranscript(workspace, sessionID)
	if err != nil {
		return ""
	}
	data, err := fsCall(aiTitleReadTimeout, func() ([]byte, error) {
		return readFileTail(path, aiTitleTailBytes)
	})
	if err != nil {
		return ""
	}
	return unpairedToolUseFromJSONL(data)
}

// unpairedToolUseFromJSONL 在 transcript jsonl 尾窗内配对 tool_use ↔ tool_result，返回最近一个未配对
// tool_use 的工具名（纯函数，便于单测）。
//
// 记录形态（本机 claude 2.1.x transcript 实测）：
//   - assistant：{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_…","name":"Bash",…}]}}
//   - user 回执：{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_…",…}]}}
//
// tool_result 总在 tool_use 之后落盘：尾窗含 tool_use 而配对 result 已存在时，result 必也在窗内
// （文件尾总在窗内）——不会把「已完成的工具」误判成未配对。窗口截断的半行 / 非数组 content 静默跳过。
func unpairedToolUseFromJSONL(data []byte) string {
	type contentBlock struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		ToolUseID string `json:"tool_use_id"`
	}
	type record struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	pending := map[string]string{} // tool_use id → 工具名
	order := []string{}            // 落盘序（取「最近」未配对）
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"tool_use`)) { // 快筛（含 "tool_use" 与 "tool_use_id"）
			continue
		}
		var rec record
		if json.Unmarshal(line, &rec) != nil {
			continue // 尾窗截断半行 / 异形记录：跳过
		}
		var blocks []contentBlock
		if json.Unmarshal(rec.Message.Content, &blocks) != nil {
			continue // content 是 string 等非数组形态：跳过
		}
		for _, b := range blocks {
			switch {
			case rec.Type == "assistant" && b.Type == "tool_use" && b.ID != "":
				if _, dup := pending[b.ID]; !dup {
					order = append(order, b.ID)
				}
				pending[b.ID] = b.Name
			case b.Type == "tool_result" && b.ToolUseID != "":
				delete(pending, b.ToolUseID)
			}
		}
	}
	for i := len(order) - 1; i >= 0; i-- {
		if name, ok := pending[order[i]]; ok && name != "" {
			return name
		}
	}
	return ""
}

func (p *ProcSupervisor) sessionVendor(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessMeta[id].vendor
}

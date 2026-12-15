package convproj

import (
	"github.com/lumenlanai/kite/wire"
)

// DSH（DeepSeek Harness，ACP 承载）的投影。
//
// Claude / Codex 的条目来自它们落盘的原生记录，投影只收「完整的一行记录」。DSH 没有可读的原生记录：
// daemon 的 ACP 后端自己就是事件的唯一来源，所以这里不收记录行（feed 什么也不做），而是提供几个
// 按事件喂的入口。喂进来的文本必须已经过秘密过滤；条目编号由调用方给出（同一个编号重复调用只更新）。
//
// 一轮的开合、EndReason、非阻塞提问卡（WaitingSpec.Queued）都走原有的轮状态机和等待卡，所以 conv.turn、
// conv.event 的形态与另两家一致：relay 的暂存队列、网页对话页不需要认识第三种。

type dshImpl struct{}

func (dshImpl) feed(*Projection, []byte, int64, int64) {}

func (p *Projection) dshLocked(f func()) {
	p.mu.Lock()
	if p.impl != nil && p.degraded == nil {
		f()
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// DSHTurnOpen 开一轮。key 是云鸢生成的轮标识（每个 session/prompt 一个）；已经有一轮开着就什么也不做并返回 false。
func (p *Projection) DSHTurnOpen(key string, at int64) (opened bool) {
	p.dshLocked(func() { opened = p.beginTurn(key, at) })
	return opened
}

// DSHTurnClose 收束开着的一轮。state 是 done / interrupted / ended；endReason 只在非正常收尾时给
// （max_tokens / max_turn_requests / refusal / cancelled / unknown），写进这一轮条目的 EndReason。
func (p *Projection) DSHTurnClose(key, state, endReason string, at int64) {
	p.dshLocked(func() {
		if !p.turnOpen {
			return
		}
		if cur := p.st.get(p.turnID); cur != nil && endReason != "" {
			it := *cur
			it.EndReason = endReason
			p.st.put(it)
		}
		p.endTurnLocked(state, key, at, 0)
	})
}

// DSHUser 放一条用户消息（云鸢送入的，或 REPL 里本地提交的）。source 是 wire.ConvSourceKite / ConvSourceTerminal。
func (p *Projection) DSHUser(id, text string, at int64, deliveryID, source string, sender *wire.ConvSender, atts []wire.ConvAttachment) {
	p.dshLocked(func() {
		it := wire.ConvItem{ID: p.id(id), Kind: wire.ConvKindUser, At: at, Text: p.cut(text, maxItemText), Source: source, DeliveryID: deliveryID,
			Attachments: mergeAttachments(atts, nil)}
		if sender != nil {
			copy := *sender
			it.Sender = &copy
		}
		p.addItem(it)
	})
}

// DSHText 放（或更新）助手的一段正文：text 是这一段到目前为止的全文。
func (p *Projection) DSHText(id, text string, at int64) {
	p.dshLocked(func() {
		p.addItem(wire.ConvItem{ID: p.id(id), Kind: wire.ConvKindText, At: at, Text: p.cut(text, maxItemText)})
	})
}

// DSHThought 放（或更新）一段已过滤的思考；空内容不产生条目。
func (p *Projection) DSHThought(id, text string, at int64) {
	if text == "" {
		return
	}
	p.dshLocked(func() {
		p.addItem(wire.ConvItem{ID: p.id(id), Kind: wire.ConvKindThinking, At: at, Text: p.cut(text, maxItemText)})
	})
}

// DSHAction 放（或更新）一次工具调用。state 是 wire.ConvAction* 之一；actionKind 是 wire.ConvAction* 里的种类；
// tool 是给用户看的工具名（ACP 的 title）。tool_call_update 可能不带 title：更新时保留已有名字，不能清空；
// 第一次就没有 title 时按 actionKind 归一个名字。工具调用编号只作标识，不放进这里。
func (p *Projection) DSHAction(id, tool, actionKind, title, state, path string, at int64) {
	p.dshLocked(func() {
		aid := p.id(id)
		cur := p.st.get(aid)
		name := tool
		if name == "" && cur != nil {
			name = cur.Tool
		}
		if name == "" {
			name = dshActionToolName(actionKind)
		}
		it := wire.ConvItem{ID: aid, Kind: wire.ConvKindAction, At: at, State: state, ActionKind: actionKind, Tool: name,
			Summary: &wire.ConvActionSummary{Command: p.cut(title, maxCommand), Path: path}}
		if cur != nil {
			it.At, it.StartedAt = cur.At, cur.StartedAt
			it.Result, it.Changes = cur.Result, cur.Changes
			if path == "" && cur.Summary != nil {
				it.Summary.Path = cur.Summary.Path
			}
		} else {
			it.StartedAt = at
		}
		if state != wire.ConvActionRunning {
			it.EndedAt = at
		}
		p.addItem(it)
		p.trackAction(aid, state == wire.ConvActionRunning)
	})
}

// DSHActionOutcome publishes a terminal ACP tool result and its filtered edits.
func (p *Projection) DSHActionOutcome(id string, result *wire.ConvActionResult, changes []wire.ConvChange, patches []string) {
	p.dshLocked(func() {
		aid := p.id(id)
		cur := p.st.get(aid)
		if cur == nil {
			return
		}
		item := *cur
		if result != nil {
			copy := *result
			copy.Ref = p.bodyRef(copy.Preview, maxPreview)
			copy.Preview = p.resultPreview(copy.Preview)
			item.Result = &copy
		}
		if len(changes) > 0 {
			edits := make([]editChange, len(changes))
			item.Changes = make([]wire.ConvChange, len(changes))
			for i, change := range changes {
				change.Diffable = change.Diffable && i < len(patches) && patches[i] != ""
				edits[i].Change, item.Changes[i] = change, change
				if change.Diffable {
					edits[i].Patch = patches[i]
				}
			}
			p.setPatches(aid, edits, item.Changes)
		}
		p.addItem(item)
	})
}

// dshActionToolName 是 ACP 没给 title 时按动作种类归出的工具名。给的是用户能读的名字，不是内部枚举值：
// 这些名字与另两家工具行里的工具名同形（Read / Bash 这类），网页只把它们当名字显示，不做翻译键。
func dshActionToolName(actionKind string) string {
	switch actionKind {
	case wire.ConvActionCommand:
		return "Command"
	case wire.ConvActionRead:
		return "Read"
	case wire.ConvActionEdit:
		return "Edit"
	case wire.ConvActionWrite:
		return "Write"
	case wire.ConvActionSearch:
		return "Search"
	case wire.ConvActionImage:
		return "Image"
	case wire.ConvActionWeb:
		return "Web"
	case wire.ConvActionMCP:
		return "MCP"
	case wire.ConvActionAgent:
		return "Agent"
	case wire.ConvActionTodo:
		return "Todo"
	}
	return "Tool"
}

// DSHProcessExited 对象退出：开着的一轮记为 ended，开着的（非排队）等待撤回，排队卡标为已结束。
func (p *Projection) DSHProcessExited(at int64) {
	p.dshLocked(func() {
		p.endTurnLocked(wire.ConvTurnEnded, "", at, 0)
		for wid := range p.openWaits {
			if cur := p.st.get(wid); cur != nil && cur.State == wire.ConvWaitOpen {
				w := *cur
				w.State = wire.ConvWaitEnded
				p.st.put(w)
			}
			delete(p.openWaits, wid)
		}
	})
}

package convproj

import (
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

type codexChildStream struct {
	last  int64
	turns map[string]bool
}

// A child's file can appear before the parent's spawn receipt is flushed.
// The reader must retain offset zero until the path is bound to its action.
func (p *Projection) CodexChildReady(meta CodexMeta) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.impl.(*codexImpl)
	if !ok || p.processExited || meta.ParentThreadID != c.threadID || meta.ParentThreadID == "" {
		return false
	}
	item := p.st.get(c.children[codexChildKey(meta.ParentThreadID, meta.AgentPath)])
	return item != nil && item.Subtask != nil
}

func codexChildKey(parent, path string) string { return parent + "\x00" + path }
func (c *codexImpl) subtaskResponse(p *Projection, r *codexRecord, at int64) {
	var b struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		CallID    string `json:"call_id"`
		Arguments string `json:"arguments"`
		Output    string `json:"output"`
		Author    string `json:"author"`
		Content   []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(r.Payload, &b) != nil {
		return
	}
	switch b.Type {
	case "function_call":
		if b.Name != "spawn_agent" {
			return
		}
		var input struct {
			Name string `json:"task_name"`
		}
		if json.Unmarshal([]byte(b.Arguments), &input) != nil || input.Name == "" || b.CallID == "" {
			return
		}
		id := p.id(b.CallID)
		p.st.put(wire.ConvItem{ID: id, Kind: wire.ConvKindAction, At: at, State: wire.ConvActionRunning, ActionKind: wire.ConvActionAgent, Tool: b.Name, Subtask: &wire.ConvSubtask{Title: p.cut(strings.ReplaceAll(strings.TrimPrefix(input.Name, "/root/"), "_", " "), maxCommand), State: wire.ConvSubtaskRunning, Background: true, StartedAt: at}})
	case "function_call_output":
		current := p.st.get(p.id(b.CallID))
		if current == nil || current.Subtask == nil {
			return
		}
		item := *current
		child := *item.Subtask
		item.State, item.EndedAt = wire.ConvActionDone, at
		if strings.Contains(b.Output, "agent thread limit reached") {
			item.State = wire.ConvActionFailed
			child.State, child.Failure, child.EndedAt = wire.ConvSubtaskFailed, wire.ConvSubtaskFailThreadLimit, at
		} else {
			var output struct {
				Path string `json:"task_name"`
			}
			if json.Unmarshal([]byte(b.Output), &output) == nil && output.Path != "" && c.threadID != "" {
				c.children[codexChildKey(c.threadID, output.Path)] = item.ID
			}
		}
		item.Subtask = &child
		p.st.put(item)
	case "agent_message":
		id := c.children[codexChildKey(c.threadID, b.Author)]
		current := p.st.get(id)
		if current == nil || current.Subtask == nil {
			return
		}
		for _, block := range b.Content {
			if !strings.HasPrefix(block.Text, "Message Type: FINAL_ANSWER\n") {
				continue
			}
			_, result, ok := strings.Cut(block.Text, "\nPayload:\n")
			if !ok {
				continue
			}
			item := *current
			child := *item.Subtask
			child.Result = p.cut(result, maxItemText)
			item.Subtask = &child
			p.st.put(item)
		}
	}
}

// CodexChildLine accepts only a proven direct child's native stream. Inherited
// parent history precedes HistoryStartOrdinal and never contributes child work.
// Child records update the original spawn action; none enter the main stream.
// 子线程记录只更新派生动作的摘要（状态、步数、模型），不产生字节数与差异，瘦身统计在这里没有消费者。
func (p *Projection) CodexChildLine(meta CodexMeta, l Line) {
	line := l.Data
	p.mu.Lock()
	c, ok := p.impl.(*codexImpl)
	if p.processExited || !ok || meta.ParentThreadID == "" || meta.ParentThreadID != c.threadID || meta.AgentPath == "" || meta.ThreadID == "" {
		p.mu.Unlock()
		return
	}
	current := p.st.get(c.children[codexChildKey(meta.ParentThreadID, meta.AgentPath)])
	if current == nil || current.Subtask == nil {
		p.mu.Unlock()
		return
	}
	var r codexRecord
	if json.Unmarshal(line, &r) != nil || r.Ordinal == nil || *r.Ordinal < meta.HistoryStartOrdinal {
		p.mu.Unlock()
		return
	}
	stream := c.childStreams[meta.ThreadID]
	if stream == nil {
		stream = &codexChildStream{last: -1, turns: map[string]bool{}}
		c.childStreams[meta.ThreadID] = stream
	}
	if *r.Ordinal <= stream.last {
		p.mu.Unlock()
		return
	}
	stream.last = *r.Ordinal
	at := parseMS(r.Timestamp)
	item := *current
	child := *item.Subtask
	if meta.Role != "" {
		child.Role = p.cut(meta.Role, maxCommand)
	}
	if r.Type == "event_msg" {
		var event struct {
			Type   string `json:"type"`
			TurnID string `json:"turn_id"`
			Last   string `json:"last_agent_message"`
			Info   struct {
				Total struct {
					Tokens int64 `json:"total_tokens"`
				} `json:"total_token_usage"`
			} `json:"info"`
		}
		if json.Unmarshal(r.Payload, &event) != nil {
			p.mu.Unlock()
			return
		}
		switch event.Type {
		case "task_started":
			if event.TurnID != "" && !stream.turns[event.TurnID] {
				stream.turns[event.TurnID] = true
				if n := len(stream.turns); n >= 2 {
					child.Rounds = n
				}
			}
			child.State, child.EndedAt, child.Failure = wire.ConvSubtaskRunning, 0, ""
		case "task_complete":
			child.State, child.EndedAt, child.Recent = wire.ConvSubtaskDone, at, nil
			if child.Result == "" {
				child.Result = p.cut(event.Last, maxItemText)
			}
		case "turn_aborted":
			child.State, child.EndedAt, child.Recent, child.Failure = wire.ConvSubtaskStopped, at, nil, wire.ConvSubtaskFailInterrupted
		case "token_count":
			if event.Info.Total.Tokens > 0 {
				child.Tokens, child.TokenBasis = event.Info.Total.Tokens, wire.ConvTokenBasisCodexCumulative
			}
		}
	} else if r.Type == "turn_context" {
		var ctx struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
		}
		if json.Unmarshal(r.Payload, &ctx) == nil && ctx.Model != "" {
			child.Model, child.Effort = p.cut(ctx.Model, maxCommand), p.cut(ctx.Effort, maxCommand)
		}
	} else if r.Type == "response_item" {
		var call struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Input     string `json:"input"`
		}
		if json.Unmarshal(r.Payload, &call) == nil && (call.Type == "function_call" || call.Type == "custom_tool_call") {
			child.Steps++
			if child.State == wire.ConvSubtaskRunning {
				kind, tool := codexCallKind(codexResponse{Type: call.Type, Name: call.Name, Input: call.Input, Arguments: call.Arguments})
				label := tool
				if kind == wire.ConvActionCommand {
					if command := codexExecCmd(call.Input); command != "" {
						label = command
					}
				}
				child.Recent = append(append([]wire.ConvSubtaskStep(nil), child.Recent...), wire.ConvSubtaskStep{Kind: kind, Label: p.cut(label, maxCommand)})
				if len(child.Recent) > 3 {
					child.Recent = child.Recent[len(child.Recent)-3:]
				}
			}
		}
	}
	item.Subtask = &child
	p.st.put(item)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

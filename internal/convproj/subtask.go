package convproj

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

var taskNotificationRE = regexp.MustCompile(`(?s)<task-notification>.*?</task-notification>`)

func (c *claudeImpl) subtaskHandback(p *Projection, r *claudeRecord) {
	origin := r.Origin
	if origin == nil || origin.Kind != "peer" || !origin.Handback || origin.SenderTaskID == "" || origin.From != origin.SenderTaskID {
		return
	}
	current := p.st.get(c.subtasks[origin.SenderTaskID])
	if current == nil || current.Subtask == nil {
		return
	}
	item, child := *current, *current.Subtask
	child.Result = p.cut(origin.Report, maxItemText)
	if c.handbacks == nil {
		c.handbacks = map[string]string{}
	}
	c.handbacks[item.ID] = child.Result
	item.Subtask = &child
	p.st.put(item)
}

func notificationTag(text, tag string) string {
	start := strings.Index(text, "<"+tag+">")
	if start < 0 {
		return ""
	}
	text = text[start+len(tag)+2:]
	end := strings.Index(text, "</"+tag+">")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(text[:end])
}
func claudeBackground(raw json.RawMessage) bool {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var text string
	_ = json.Unmarshal(raw, &text) // 宽松解析：取不到就当不是后台
	return text == "true"
}
func (c *claudeImpl) subtaskUse(p *Projection, b claudeBlock, at int64) *wire.ConvSubtask {
	if claudeActionKind(b.Name) != wire.ConvActionAgent {
		return nil
	}
	var input struct {
		Description string          `json:"description"`
		Role        string          `json:"subagent_type"`
		Background  json.RawMessage `json:"run_in_background"`
	}
	_ = json.Unmarshal(b.Input, &input)
	return &wire.ConvSubtask{Title: p.cut(input.Description, maxCommand), Role: p.cut(input.Role, maxCommand), State: wire.ConvSubtaskRunning, Background: claudeBackground(input.Background), StartedAt: at}
}
func (c *claudeImpl) subtaskResult(p *Projection, r *claudeRecord, it *wire.ConvItem, at int64) {
	if it.Subtask == nil {
		return
	}
	var result struct {
		AgentID string          `json:"agentId"`
		IsAsync bool            `json:"isAsync"`
		Status  string          `json:"status"`
		Content json.RawMessage `json:"content"`
		Tokens  int64           `json:"totalTokens"`
		Steps   int             `json:"totalToolUseCount"`
		// ResolvedModel 是派出回执里该子任务实际用的模型（不是父的）。
		ResolvedModel string `json:"resolvedModel"`
	}
	_ = json.Unmarshal(r.ToolUseResult, &result)
	if result.AgentID != "" {
		c.subtasks[result.AgentID] = it.ID
	}
	if it.Subtask.Model == "" && result.ResolvedModel != "" {
		child := *it.Subtask
		child.Model = p.cut(result.ResolvedModel, maxCommand)
		it.Subtask = &child
	}
	if result.IsAsync {
		child := *it.Subtask
		child.Background = true
		it.Subtask = &child
	} else if result.Status == "completed" {
		child := *it.Subtask
		child.State, child.EndedAt, child.Recent = wire.ConvSubtaskDone, at, nil
		child.Result = p.cut(toolResultText(result.Content), maxItemText)
		child.Steps = result.Steps
		if result.Tokens > 0 {
			child.Tokens, child.TokenBasis = result.Tokens, wire.ConvTokenBasisClaude
		}
		it.Subtask = &child
	}
}
func (c *claudeImpl) taskNotifications(p *Projection, r *claudeRecord, at int64) {
	var raw json.RawMessage
	if r.Message != nil {
		raw = r.Message.Content
	} else if r.Attachment != nil {
		raw = r.Attachment.Prompt
	}
	blocks, ok := claudeBlocks(raw)
	if !ok {
		return
	}
	for _, block := range blocks {
		for _, text := range taskNotificationRE.FindAllString(block.text(), -1) {
			id := c.subtasks[notificationTag(text, "task-id")]
			if id == "" {
				if tool := notificationTag(text, "tool-use-id"); tool != "" {
					id = p.id(tool)
				}
			}
			current := p.st.get(id)
			if current == nil || current.Subtask == nil {
				continue
			}
			item := *current
			child := *item.Subtask
			child.EndedAt = at
			child.Recent = nil
			switch status := notificationTag(text, "status"); status {
			case "completed":
				child.State = wire.ConvSubtaskDone
			case "failed":
				child.State = wire.ConvSubtaskFailed
			case "killed":
				child.State = wire.ConvSubtaskStopped
				child.Failure = wire.ConvSubtaskFailKilled
			case "stopped":
				child.State = wire.ConvSubtaskStopped
				child.Failure = wire.ConvSubtaskFailSessionEnded
			default:
				child.State = wire.ConvSubtaskStopped
				p.unknown("subtask.status:" + status)
			}
			if report, ok := c.handbacks[item.ID]; ok && child.State == wire.ConvSubtaskDone {
				child.Result = report
			} else {
				child.Result = p.cut(notificationTag(text, "result"), maxItemText)
			}
			delete(c.handbacks, item.ID)
			if n, err := strconv.ParseInt(notificationTag(text, "subagent_tokens"), 10, 64); err == nil && n > 0 {
				child.Tokens = n
				child.TokenBasis = wire.ConvTokenBasisClaude
			}
			if n, err := strconv.Atoi(notificationTag(text, "tool_uses")); err == nil && n >= 0 {
				child.Steps = n
			}
			item.Subtask = &child
			p.st.put(item)
		}
	}
}
func (p *Projection) stopSubtasksLocked(at int64) {
	for _, current := range p.st.order {
		if current.Subtask == nil || current.Subtask.State != wire.ConvSubtaskRunning {
			continue
		}
		item := *current
		child := *item.Subtask
		child.State = wire.ConvSubtaskStopped
		child.Failure = wire.ConvSubtaskFailSessionEnded
		child.EndedAt = at
		child.Recent = nil
		item.Subtask = &child
		p.st.put(item)
	}
}
func (p *Projection) SubtaskProgress(agentID string, steps int, recent []wire.ConvSubtaskStep) {
	p.mu.Lock()
	c, ok := p.impl.(*claudeImpl)
	if !ok {
		p.mu.Unlock()
		return
	}
	current := p.st.get(c.subtasks[agentID])
	if current == nil || current.Subtask == nil || current.Subtask.State != wire.ConvSubtaskRunning {
		p.mu.Unlock()
		return
	}
	item := *current
	child := *item.Subtask
	if steps > child.Steps {
		child.Steps = steps
	}
	if len(recent) > 3 {
		recent = recent[len(recent)-3:]
	}
	child.Recent = append([]wire.ConvSubtaskStep(nil), recent...)
	for i := range child.Recent {
		child.Recent[i].Label = p.cut(child.Recent[i].Label, maxCommand)
	}
	item.Subtask = &child
	p.st.put(item)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// SubtaskModel 把子任务自己记录里读到的模型与思考深度成对写进它的条目（任何状态都写，不改状态）。
// 模型为空或占位行（<synthetic>）不算；与现值相同不重复投递。
func (p *Projection) SubtaskModel(agentID, model, effort string) {
	if model == "" || model == "<synthetic>" {
		return
	}
	p.mu.Lock()
	c, ok := p.impl.(*claudeImpl)
	if !ok {
		p.mu.Unlock()
		return
	}
	current := p.st.get(c.subtasks[agentID])
	if current == nil || current.Subtask == nil {
		p.mu.Unlock()
		return
	}
	item := *current
	child := *item.Subtask
	child.Model, child.Effort = p.cut(model, maxCommand), p.cut(effort, maxCommand)
	if child.Model == current.Subtask.Model && child.Effort == current.Subtask.Effort {
		p.mu.Unlock()
		return
	}
	item.Subtask = &child
	p.st.put(item)
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
}

// ClaudeSubtaskAgents 返回投影里仍带子任务条目的全部 agentId（不论状态），供结束后补读模型用。
func (p *Projection) ClaudeSubtaskAgents() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.impl.(*claudeImpl)
	if !ok {
		return nil
	}
	var ids []string
	for agentID, id := range c.subtasks {
		if item := p.st.get(id); item != nil && item.Subtask != nil {
			ids = append(ids, agentID)
		}
	}
	return ids
}
func (p *Projection) ClaudeRunningSubtasks() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.impl.(*claudeImpl)
	if !ok {
		return nil
	}
	var ids []string
	for agentID, id := range c.subtasks {
		if item := p.st.get(id); item != nil && item.Subtask != nil && item.Subtask.State == wire.ConvSubtaskRunning {
			ids = append(ids, agentID)
		}
	}
	return ids
}

// ClaudeUnregisteredSubtasks 返回在跑、但还不知道 agentId 的子任务动作的 tool_use id。
// 前台子任务的派出回执要到做完才写进主记录，这段时间只能靠子任务目录里的元数据对上。
func (p *Projection) ClaudeUnregisteredSubtasks() map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.impl.(*claudeImpl)
	if !ok {
		return nil
	}
	known := map[string]bool{}
	for _, id := range c.subtasks {
		known[id] = true
	}
	pending := map[string]bool{}
	for _, item := range p.st.order {
		if item.Subtask != nil && item.Subtask.State == wire.ConvSubtaskRunning && !known[item.ID] {
			pending[strings.TrimPrefix(item.ID, p.id(""))] = true
		}
	}
	return pending
}

// RegisterClaudeSubtask 给在跑的子任务动作登记 agentId。只认主记录里现有的动作；
// 已经登记过的动作和编号都不改挂，状态与结论仍只由主记录决定。
func (p *Projection) RegisterClaudeSubtask(toolUseID, agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.impl.(*claudeImpl)
	if !ok || c.subtasks[agentID] != "" {
		return
	}
	item := p.st.get(p.id(toolUseID))
	if item == nil || item.Subtask == nil || item.Subtask.State != wire.ConvSubtaskRunning {
		return
	}
	for _, id := range c.subtasks {
		if id == item.ID {
			return
		}
	}
	c.subtasks[agentID] = item.ID
}

// Child progress uses exactly the same classification and summary clipping as
// formal main-thread tool actions, without adding child messages to that stream.
func (p *Projection) ClaudeSubtaskStep(name string, input json.RawMessage) wire.ConvSubtaskStep {
	p.mu.Lock()
	defer p.mu.Unlock()
	summary := claudeSummary(p, name, input)
	label := summary.Path
	if label == "" {
		label = summary.Command
	}
	if label == "" {
		label = summary.Pattern
	}
	if label == "" {
		label = summary.URL
	}
	if label == "" {
		label = summary.Desc
	}
	return wire.ConvSubtaskStep{Kind: claudeActionKind(name), Label: label}
}
func (p *Projection) Subtasks() wire.ConvSubtaskSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subtasksLocked()
}
func (p *Projection) subtasksLocked() wire.ConvSubtaskSummary {
	summary := wire.ConvSubtaskSummary{SessionID: p.opt.SessionID}
	for _, item := range p.st.order {
		child := item.Subtask
		if child == nil {
			continue
		}
		switch child.State {
		case wire.ConvSubtaskRunning:
			summary.Running++
			if child.StartedAt > 0 && (summary.LongestRunningSince == 0 || child.StartedAt < summary.LongestRunningSince) {
				summary.LongestRunningSince = child.StartedAt
			}
		case wire.ConvSubtaskDone:
			summary.Done++
		case wire.ConvSubtaskFailed:
			summary.Failed++
		case wire.ConvSubtaskStopped:
			summary.Stopped++
		}
	}
	return summary
}

// SubtaskSource 回答「派出 actionID 这条动作的子任务，它自己的原生记录在哪份里找」：
// Claude 回 agentId（记录是 <主记录>/subagents/agent-<agentId>.jsonl）；
// Codex 回子线程的 agent path（接入程序再按「父线程 + agent path」找到那份子线程 rollout）。
// 子任务还没登记上原生编号（同步子任务做完之前、Codex 没拿到派出回执）时 ok=false。
func (p *Projection) SubtaskSource(actionID string) (vendor, key string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch c := p.impl.(type) {
	case *claudeImpl:
		for agentID, id := range c.subtasks {
			if id == actionID {
				return VendorClaude, agentID, true
			}
		}
	case *codexImpl:
		for k, id := range c.children {
			if id != actionID {
				continue
			}
			if _, path, found := strings.Cut(k, "\x00"); found {
				return VendorCodex, path, true
			}
		}
	}
	return "", "", false
}

// SubtaskActionExists：这条动作在投影里是不是一条带子任务的动作（区分 not_found 与「还没有原生记录」）。
func (p *Projection) SubtaskActionExists(actionID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	it := p.st.get(actionID)
	return it != nil && it.Subtask != nil
}

// subtaskFinal follows the child process state, independently of its outer action.
func subtaskFinal(child *wire.ConvSubtask) bool {
	if child == nil {
		return true
	}
	switch child.State {
	case wire.ConvSubtaskDone, wire.ConvSubtaskFailed, wire.ConvSubtaskStopped:
		return true
	}
	return false
}

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// DSH 的 ACP 通知（session/update）与批准（session/request_permission）。
//
// 批准与提问都是 daemon 里的 wait 对象。网页卡片（permission.response）、REPL 内联菜单（Port.AnswerWait）、
// MCP / 对话页（conv.answer）三个入口答的是同一个 wait：谁先拿到就生效（CAS），后到的收到 answer_taken，
// 不静默丢弃。
//
// 记录（dsh-records）走白名单：session/new 只记 cwd 与 mcpServers 的名称、不记 command/args/env；工具调用只记
// id/kind/title/status、过滤后的短摘要、过滤并截断的输出预览与过滤后的改动差异；不记 rawInput/rawOutput 原文。

var (
	errDSHNoWait              = errors.New("dsh: no such wait")
	errDSHBadValue            = errors.New("dsh: option not offered")
	errDSHAskRelayUnavailable = errors.New("dsh: answer relay unavailable")
)

type dshWait struct {
	permission      *wire.PermissionRequest
	id              string
	kind            string // dshWaitPermission | dshWaitAsk
	title           string
	options         []acpPermissionOption
	multi           bool
	queued          bool
	result          chan map[string]any
	taken           bool
	permissionClass string
	localAlwaysID   string
}

func (w *dshWait) view() *dshWaitView {
	v := &dshWaitView{WaitID: w.id, Kind: w.kind, Title: w.title, Multi: w.multi, Free: w.kind == dshWaitAsk, WaitQueued: w.queued}
	for _, o := range w.options {
		v.Options = append(v.Options, dshWaitOption{ID: o.OptionID, Label: o.Name})
	}
	return v
}

// secretText 把一小段文本过一遍秘密出口（整段批量扫；跨块切分的流式正文走 textPump）。
func secretText(sessionID, s string) string {
	return string(secretEgressText(sessionID, []byte(s), secretExitTurnDelta))
}

// ── 通知 ──────────────────────────────────────────────────────────────────────

type dshUpdate struct {
	SessionUpdate string `json:"sessionUpdate"`
	// Text updates carry a ContentBlock object; tool updates carry an array.
	// Decode the union only in the branch that consumes its contents.
	Content       json.RawMessage   `json:"content"`
	ToolCallID    string            `json:"toolCallId"`
	Title         string            `json:"title"`
	Kind          string            `json:"kind"`
	Status        string            `json:"status"`
	RawInput      json.RawMessage   `json:"rawInput"`
	RawOutput     json.RawMessage   `json:"rawOutput"`
	Used          int64             `json:"used"`
	Size          int64             `json:"size"`
	ConfigOptions []dshConfigOption `json:"configOptions"`
	Locations     []struct {
		Path string `json:"path"`
		Line int    `json:"line"`
	} `json:"locations"`
	Entries []struct {
		Content, Priority, Status string
	} `json:"entries"`
}

func (s *acpSession) handleNotification(method string, raw json.RawMessage) {
	s.mu.Lock()
	closed, agentID := s.state == dshClosed, s.agentID
	s.mu.Unlock()
	replaying := s.restoreReplaying.Load()
	if closed {
		return
	}
	if method != "session/update" {
		if !replaying {
			s.noteIgnored(s.acpDiagKey("method", method))
		}
		return
	}
	var p struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	parseErr := json.Unmarshal(raw, &p)
	if p.SessionID != "" && agentID != "" && p.SessionID != agentID {
		return
	}
	var u dshUpdate
	if parseErr != nil || json.Unmarshal(p.Update, &u) != nil {
		if !replaying {
			s.noteIgnored("malformed")
		}
		return
	}
	if replaying {
		s.applyACPReplay(u)
		return
	}
	switch u.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(u.Content, &content) != nil || content.Type != "text" {
			s.noteIgnored(s.acpDiagKey("content", u.SessionUpdate, content.Type))
			return
		}
		if content.Text == "" {
			return
		}
		if u.SessionUpdate == "agent_message_chunk" {
			s.thoughtPump.Flush()
			s.textPump.Write([]byte(sanitizeDSHChunk(s.id, content.Text)))
		} else {
			s.textPump.Flush()
			s.thoughtPump.Write([]byte(sanitizeDSHChunk(s.id, content.Text)))
		}
	case "tool_call", "tool_call_update":
		s.flushOutputPumps() // 工具调用前同时放行正文和思考，保留事件顺序
		if u.SessionUpdate == "tool_call" && strings.Contains(u.Title, "ask_user") && (strings.Contains(u.Title, mcpServerName) || strings.Contains(u.Title, legacyMCPServerName)) {
			view, err := dshAskFromTool(u.ToolCallID, u.Title, u.RawInput)
			if err == nil {
				opts := make([]dshAskOption, 0, len(view.Options))
				for _, o := range view.Options {
					opts = append(opts, dshAskOption(o))
				}
				err = s.OpenAsk(view.WaitID, u.ToolCallID, view.Title, opts, view.Multi)
			}
			if err != nil {
				s.askProjectionFailed()
				u.Status, u.Title = "failed", agenttext.T(agenttext.ZH, "acp.question_failed", nil)
			}
		}
		s.onTool(u)
	case "plan":
		s.flushOutputPumps()
		entries := u.Entries[:min(len(u.Entries), 100)]
		todos := make([]wire.TodoItem, 0, len(entries))
		for _, entry := range entries {
			status := wire.TodoStatus(entry.Status)
			if status != wire.TodoInProgress && status != wire.TodoCompleted {
				status = wire.TodoPending
			}
			todos = append(todos, wire.TodoItem{Content: secretText(s.id, sanitizeACPText(entry.Content, 500)), Status: status})
		}
		s.mu.Lock()
		s.publishTodosLocked(todos)
		s.mu.Unlock()
	case "config_option_update":
		s.mu.Lock()
		model := s.config[dshOptModel]
		s.setConfigEchoLocked(u.ConfigOptions)
		if model != s.config[dshOptModel] {
			s.dropEffortIfAbsentLocked(u.ConfigOptions)
		}
		s.noteSelectionEchoLocked()
		if s.isDSH() && s.modelNativeLocked() != s.lastSavedModel {
			s.saveStateLocked()
		}
		model = s.config[dshOptModel]
		effort, hasEffort := s.config[dshOptEffort]
		cb := s.onConfig
		s.mu.Unlock()
		if cb != nil {
			cb(model, effort, !hasEffort)
		}
	case "usage_update":
		s.rec.add(s.clock.Now(), "usage", map[string]any{"used": max(0, u.Used), "size": max(0, u.Size)})
	default:
		if !acpKnownIgnoredUpdates[u.SessionUpdate] {
			s.noteIgnored(s.acpDiagKey("update", u.SessionUpdate))
		}
	}
}

// applyACPReplay restores the snapshot without opening a live turn or sending a tool or wait frame.
func (s *acpSession) applyACPReplay(u dshUpdate) {
	var content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(u.Content, &content) != nil || content.Type != "text" || content.Text == "" {
		return
	}
	switch u.SessionUpdate {
	case "user_message_chunk", "agent_message_chunk", "agent_thought_chunk":
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restoreChunkKind != u.SessionUpdate {
		s.restoreChunkKind = u.SessionUpdate
		s.restoreChunkText = ""
		s.restoreChunkID++
	}
	s.restoreChunkText += secretText(s.id, content.Text)
	const maxReplayChunkBytes = 64 << 10
	if len(s.restoreChunkText) > maxReplayChunkBytes {
		s.restoreChunkText = strings.ToValidUTF8(s.restoreChunkText[:maxReplayChunkBytes], "")
	}
	id := fmt.Sprintf("acp-replay:%d", s.restoreChunkID)
	at := s.clock.Now().UnixMilli()
	switch u.SessionUpdate {
	case "user_message_chunk":
		s.proj.DSHUser(id, s.restoreChunkText, at, "", wire.ConvSourceTerminal, nil, nil)
	case "agent_message_chunk":
		s.proj.DSHText(id, s.restoreChunkText, at)
	case "agent_thought_chunk":
		s.proj.DSHThought(id, s.restoreChunkText, at)
	}
}

// Keep a readable notice and a durable, bounded audit even if an invalid tool id
// prevents the ordinary tool action from being projected. Never record raw arguments.
func (s *acpSession) askProjectionFailed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return
	}
	message := agenttext.T(agenttext.ZH, "acp.question_failed", nil)
	s.rec.add(s.clock.Now(), "ask_error", map[string]any{"code": "question_unavailable", "message": message})
	s.log.Warn("DSH question unavailable", zap.String("session", s.id))
}

// Streaming whitespace belongs to the message. Metadata sanitizers trim each value,
// which would join words and change the cross-block secret stream.
func sanitizeDSHChunk(sessionID, text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, text)
	runes := []rune(text)
	if len(runes) <= acpAgentChunkMaxRunes {
		return text
	}
	// Mask a complete value before a bounded chunk can cut it in half.
	runes = []rune(secretText(sessionID, text))
	if len(runes) <= acpAgentChunkMaxRunes {
		return string(runes)
	}
	return string(runes[:acpAgentChunkMaxRunes]) + "…"
}

// onAgentText 是秘密过滤泵放行的一块助手正文（已过滤）。
func (s *acpSession) onAgentText(chunk string) {
	if chunk == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed || s.turn == nil {
		return
	}
	s.thought.id, s.thought.acc = "", ""
	if s.text.id == "" {
		s.text.counter++
		s.text.id = fmt.Sprintf("text:%s:%d", s.turn.key, s.text.counter)
		s.text.acc = ""
	}
	s.text.acc += chunk
	s.text.dirty = true
	// Match the existing completion summary normalization while bounding memory
	// across all text segments, including those separated by tool calls.
	for _, ch := range chunk {
		if unicode.IsSpace(ch) {
			s.turn.messageSpace = len(s.turn.message) > 0
			continue
		}
		if unicode.IsControl(ch) {
			continue
		}
		if s.turn.messageSpace && len(s.turn.message) < tuiSummaryMaxRunes+2 {
			s.turn.message = append(s.turn.message, ' ')
		}
		s.turn.messageSpace = false
		if len(s.turn.message) < tuiSummaryMaxRunes+2 {
			s.turn.message = append(s.turn.message, ch)
		}
	}
	s.outFrame(wire.TypeTurnDelta, wire.TurnDelta{SessionID: s.id, Text: chunk})
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryText, TurnID: s.turn.key, Text: chunk})
	if s.text.timer == nil {
		s.text.timer = s.clock.AfterFunc(dshTextFlushEvery, s.onTextTimer)
	}
}

func (s *acpSession) onTextTimer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text.timer = nil
	s.flushTextLocked()
}

// flushTextLocked 把到目前为止放行的正文整段交给投影（合批：避免每个 token 都重发整条）。
func (s *acpSession) flushTextLocked() {
	if s.text.timer != nil {
		s.text.timer.Stop()
		s.text.timer = nil
	}
	if s.text.dirty && s.text.id != "" {
		at := s.clock.Now().UnixMilli()
		s.proj.DSHText(s.text.id, s.text.acc, at)
		s.text.dirty = false
		if s.turn != nil {
			// An empty text fact marks where the projection took the text (see restoreProjectionHistory).
			s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryText, TurnID: s.turn.key, At: at})
		}
	}
}

func (s *acpSession) onThought(text string) {
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed || s.turn == nil {
		return
	}
	s.flushTextLocked()
	s.text.id, s.text.acc = "", ""
	if s.thought.id == "" {
		s.thought.counter++
		s.thought.id = fmt.Sprintf("thought:%s:%d", s.turn.key, s.thought.counter)
	}
	s.thought.acc += text
	s.proj.DSHThought(s.thought.id, s.thought.acc, s.clock.Now().UnixMilli())
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryThought, TurnID: s.turn.key, Text: text})
	s.rec.add(s.clock.Now(), "thought", map[string]any{"text": text})
}

// acpToolPump 是一个工具调用的流式过滤泵：工具输出可能分多块上报，一个泵把同一工具调用的
// 各块接成一条流（E7），块边界上的值也能整段遮掉。调用方持 s.mu。
type acpToolPump struct {
	pump *secretOutputPump
	mu   sync.Mutex
	acc  []byte
}

// append 在两处被调用：泵的投递回调（可能在空闲定时器上）与 onTool 的读取方；
// 用独立锁保护，不能依赖 s.mu——泵的回调不拿 s.mu。
func (p *acpToolPump) append(out filteredOutput) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.acc = append(p.acc, out.Bytes()...)
}

func (p *acpToolPump) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return string(p.acc)
}

func (s *acpSession) toolPumpLocked(id string) *acpToolPump {
	if s.toolPumps == nil {
		s.toolPumps = map[string]*acpToolPump{}
	}
	if p := s.toolPumps[id]; p != nil {
		return p
	}
	p := &acpToolPump{}
	p.pump = newSecretOutputPump(s.id, secretExitDSH, secretStreamIdleFlush, p.append)
	s.toolPumps[id] = p
	return p
}

// closeToolPumpLocked 收掉一个工具调用的泵：放行扣住的尾巴，返回这条流至今放行的全文。
// 释放后从表里删掉，工具调用的后续块不再进这条流。调用方持 s.mu（泵的回调只写自己的
// 累加缓冲，不拿 s.mu，所以这里同步 Close 不会死锁）。
func (s *acpSession) closeToolPumpLocked(id string) string {
	p := s.toolPumps[id]
	if p == nil {
		return ""
	}
	p.pump.Close()
	delete(s.toolPumps, id)
	return p.text()
}

// closeToolPumps 收掉全部工具调用的泵（会话结束）。自己拿 mu：closeLocked 在这里是放锁的。
func (s *acpSession) closeToolPumps() {
	s.mu.Lock()
	pumps := s.toolPumps
	s.toolPumps = map[string]*acpToolPump{}
	s.mu.Unlock()
	for _, p := range pumps {
		p.pump.Close()
	}
}

func (s *acpSession) publishTodosLocked(todos []wire.TodoItem) {
	sig := panelSig(todos)
	if s.state != dshClosed && sig != s.lastPlanSig && (len(todos) > 0 || s.lastPlanSig != "") {
		s.lastPlanSig = sig
		s.outFrame(wire.TypeTodoUpdate, wire.TodoUpdate{SessionID: s.id, Todos: todos})
	}
}

func acpStepsTodos(sessionID string, u dshUpdate) ([]wire.TodoItem, bool) {
	title := strings.TrimSpace(u.Title)
	if u.Kind != "other" || title != "Run update_steps" && title != "update_steps" {
		return nil, false
	}
	var input struct {
		Steps []struct{ Title, Status string }
	}
	if json.Unmarshal(u.RawInput, &input) != nil || len(input.Steps) == 0 {
		return nil, false
	}
	todos := make([]wire.TodoItem, 0, min(len(input.Steps), 100))
	for i, step := range input.Steps {
		if strings.TrimSpace(step.Title) == "" {
			return nil, false
		}
		if i >= 100 {
			continue
		}
		status := wire.TodoPending
		switch step.Status {
		case "in_progress":
			status = wire.TodoInProgress
		case "done", "completed":
			status = wire.TodoCompleted
		}
		todos = append(todos, wire.TodoItem{Content: secretText(sessionID, sanitizeACPText(step.Title, 500)), Status: status})
	}
	return todos, true
}

const (
	acpToolOutcomesMax = 64
	acpToolPreviewMax  = 64 << 10
	acpToolChangesMax  = 16
	acpToolPatchMax    = 256 << 10
	acpSessionPatchMax = 8 << 20
)

type acpToolOutcome struct {
	contentSum  [32]byte
	preview     string
	previewSize int64
	changes     []wire.ConvChange
	patches     []string
	patchBytes  int64
}

type acpToolContent struct {
	Type    string
	Path    string
	OldText *string
	NewText *string
	Content struct{ Type, Text string }
}

func (s *acpSession) parseToolOutcome(content json.RawMessage, sum [32]byte, budget int64) (*acpToolOutcome, []string) {
	var items []json.RawMessage
	if err := json.Unmarshal(content, &items); err != nil || items == nil {
		return nil, nil
	}
	outcome := &acpToolOutcome{contentSum: sum}
	budget = min(budget, acpToolPatchMax)
	var text strings.Builder
	var ignored []string
	for _, raw := range items {
		var item acpToolContent
		if err := json.Unmarshal(raw, &item); err != nil {
			ignored = append(ignored, s.acpDiagKey("tool_item", ""))
			continue
		}
		switch item.Type {
		case "content":
			if item.Content.Type == "text" {
				text.WriteString(item.Content.Text)
			} else {
				ignored = append(ignored, s.acpDiagKey("tool_block", item.Content.Type))
			}
		case "diff":
			if len(outcome.changes) >= acpToolChangesMax {
				continue
			}
			change, patch, ok := s.toolEditChange(item, budget-outcome.patchBytes)
			if ok {
				outcome.changes = append(outcome.changes, change)
				outcome.patches = append(outcome.patches, patch)
				outcome.patchBytes += int64(len(patch))
			}
		default:
			ignored = append(ignored, s.acpDiagKey("tool_item", item.Type))
		}
	}
	outcome.previewSize = int64(text.Len())
	filtered := secretText(s.id, text.String())
	outcome.preview = strings.ToValidUTF8(filtered[:min(len(filtered), acpToolPreviewMax)], "")
	return outcome, ignored
}

func (s *acpSession) toolEditChange(item acpToolContent, budget int64) (wire.ConvChange, string, bool) {
	if item.NewText == nil || len(item.Path) > 1024 || !filepath.IsAbs(item.Path) ||
		strings.IndexFunc(item.Path, unicode.IsControl) >= 0 {
		return wire.ConvChange{}, "", false
	}
	path := secretText(s.id, item.Path)
	newText := secretText(s.id, *item.NewText)
	var oldText *string
	if item.OldText != nil {
		if *item.OldText == *item.NewText {
			return wire.ConvChange{}, "", false
		}
		old := secretText(s.id, *item.OldText)
		if old == newText {
			return wire.ConvChange{Path: path, Op: wire.ConvChangeModify}, "", true
		}
		oldText = &old
	}
	return convproj.DSHEditChange(path, oldText, newText, budget)
}

func (s *acpSession) clearToolOutcomesLocked() {
	s.toolOutcomes, s.toolOutcomeOrder = nil, nil
}

func (s *acpSession) onTool(u dshUpdate) {
	title := secretText(s.id, sanitizeACPText(u.Title, 512))
	id := sanitizeACPText(u.ToolCallID, 256)
	var path string
	if len(u.Locations) > 0 {
		candidate := u.Locations[0].Path
		if len(candidate) <= 1024 && filepath.IsAbs(candidate) && strings.IndexFunc(candidate, unicode.IsControl) < 0 {
			path = secretText(s.id, candidate)
		}
	}
	s.mu.Lock()
	turn, prior, budget := s.turn, s.toolOutcomes[id], int64(acpSessionPatchMax)-s.patchBytes
	s.mu.Unlock()
	var next *acpToolOutcome
	if len(u.Content) > 0 {
		sum := sha256.Sum256(u.Content)
		if prior == nil || sum != prior.contentSum {
			var ignored []string
			next, ignored = s.parseToolOutcome(u.Content, sum, budget)
			if len(ignored) > 0 {
				s.noteIgnored(ignored...)
			}
		}
	}
	todos, isTodo := acpStepsTodos(s.id, u)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed || turn == nil || s.turn != turn || id == "" {
		return
	}
	if next != nil {
		if s.toolOutcomes == nil {
			s.toolOutcomes = make(map[string]*acpToolOutcome)
		}
		if s.toolOutcomes[id] == nil {
			if len(s.toolOutcomeOrder) == acpToolOutcomesMax {
				delete(s.toolOutcomes, s.toolOutcomeOrder[0])
				s.toolOutcomeOrder = s.toolOutcomeOrder[1:]
			}
			s.toolOutcomeOrder = append(s.toolOutcomeOrder, id)
		}
		s.toolOutcomes[id] = next
		s.patchBytes += next.patchBytes
	}
	s.flushTextLocked()
	s.text.id, s.text.acc = "", "" // 后面的正文是新的一段
	s.thought.id, s.thought.acc = "", ""
	status := dshACPToolStatus(u.Status)
	kind := dshACPToolKind(u.Kind)
	if u.SessionUpdate == "tool_call" && validACPToken(u.ToolCallID, 128) && validACPToken(u.Title, 128) {
		if len(s.permissionTools) >= 512 {
			clear(s.permissionTools)
		}
		s.permissionTools[u.ToolCallID] = u.Title
	}
	if status == "completed" || status == "failed" {
		delete(s.permissionTools, u.ToolCallID)
	}
	state := wire.ConvActionRunning
	switch status {
	case "completed":
		state = wire.ConvActionDone
	case "failed":
		state = wire.ConvActionFailed
	}
	// 工具行显示智能体给的名字（ACP title），toolCallId 只进条目编号作标识。
	actionID := "tool:" + s.turn.key + ":" + id
	actionKind := convActionKind(kind)
	if isTodo {
		actionKind = wire.ConvActionTodo
	}
	s.proj.DSHAction(actionID, title, actionKind, title, state, path, s.clock.Now().UnixMilli())
	if isTodo {
		s.publishTodosLocked(todos)
	}
	history := &dshHistoryToolView{ID: id, Kind: kind, Title: title, Status: status, Path: path}
	if outcome := s.toolOutcomes[id]; outcome != nil && (status == "completed" || status == "failed") {
		history.Preview = truncateACPRunes(outcome.preview, 2000)
		history.PreviewBytes = outcome.previewSize
		if status == "completed" {
			history.Changes, history.Patches = outcome.changes, outcome.patches
		}
		s.proj.DSHActionOutcome(actionID, history.result(), history.Changes, history.Patches)
		delete(s.toolOutcomes, id)
		if i := slices.Index(s.toolOutcomeOrder, id); i >= 0 {
			s.toolOutcomeOrder = slices.Delete(s.toolOutcomeOrder, i, i+1)
		}
	}
	if u.SessionUpdate == "tool_call" {
		toolKind := wire.ToolOther
		switch kind {
		case "read":
			toolKind = wire.ToolRead
		case "edit":
			toolKind = wire.ToolEdit
		case "execute":
			toolKind = wire.ToolExec
		}
		s.outFrame(wire.TypeToolCall, wire.ToolCall{SessionID: s.id, Kind: toolKind, Target: title})
	}
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryTool, TurnID: s.turn.key, Tool: history})
	fields := map[string]any{"toolCallId": id, "kind": kind, "title": title, "status": status}
	summary := ""
	if len(u.RawOutput) > 0 {
		// E7：按工具调用编号接成一条流再遮；跨块的值也能整段认出来。
		p := s.toolPumpLocked(id)
		p.pump.Write(u.RawOutput)
		summary = p.text()
	}
	if status == "completed" || status == "failed" {
		if closed := s.closeToolPumpLocked(id); closed != "" {
			summary = closed
		}
	}
	if summary != "" {
		fields["summary"] = truncateACPRunes(summary, 256)
	}
	s.rec.add(s.clock.Now(), "tool", fields)
}

// ACP 工具调用的 kind / status 是枚举：白名单之外一律归 unknown，免得对端塞进来的任意文字原样出现在视图与记录里。
var (
	dshACPToolKinds    = map[string]bool{"read": true, "edit": true, "delete": true, "move": true, "search": true, "execute": true, "think": true, "fetch": true, "switch_mode": true, "other": true}
	dshACPToolStatuses = map[string]bool{"pending": true, "in_progress": true, "completed": true, "failed": true}
)

func dshACPToolKind(k string) string {
	if dshACPToolKinds[k] {
		return k
	}
	if k == "" {
		return "other"
	}
	return "unknown"
}

func dshACPToolStatus(st string) string {
	switch {
	case st == "":
		return "pending"
	case dshACPToolStatuses[st]:
		return st
	}
	return "unknown"
}

func convActionKind(kind string) string {
	switch kind {
	case "read":
		return wire.ConvActionRead
	case "search":
		return wire.ConvActionSearch
	case "edit":
		return wire.ConvActionEdit
	case "delete", "move":
		return wire.ConvActionWrite
	case "execute":
		return wire.ConvActionCommand
	case "fetch":
		return wire.ConvActionWeb
	}
	return wire.ConvActionOther
}

// ── 批准 ──────────────────────────────────────────────────────────────────────

var dshCancelledOutcome = map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}

func (s *acpSession) handleRequest(ctx context.Context, req acp.Request) (any, *acp.Error) {
	if req.Method != "session/request_permission" {
		s.noteIgnored(s.acpDiagKey("request", req.Method))
		return nil, &acp.Error{Code: -32601, Message: "method not implemented by Kite ACP client"}
	}
	// Pair every permission response, including automatic answers and validation
	// errors, with AfterRespond. Manual answers increment before waking the waiter.
	counted := false
	defer func() {
		if !counted {
			s.mu.Lock()
			s.permRespPending++
			s.mu.Unlock()
		}
	}()
	var p struct {
		SessionID string                `json:"sessionId"`
		Options   []acpPermissionOption `json:"options"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
	}
	s.mu.Lock()
	agentID := s.agentID
	s.mu.Unlock()
	if json.Unmarshal(req.Params, &p) != nil || p.SessionID != agentID || !validACPToken(p.ToolCall.ToolCallID, 128) || len(p.Options) == 0 || len(p.Options) > acpPermissionMax {
		return nil, &acp.Error{Code: -32602, Message: "invalid permission request"}
	}
	seen := make(map[string]struct{}, len(p.Options))
	for _, o := range p.Options {
		if !validACPToken(o.OptionID, 256) || !validACPPermissionKind(o.Kind) {
			return nil, &acp.Error{Code: -32602, Message: "invalid permission option"}
		}
		if _, dup := seen[o.OptionID]; dup {
			return nil, &acp.Error{Code: -32602, Message: "duplicate permission option"}
		}
		seen[o.OptionID] = struct{}{}
	}
	// 选项文字在入口过一次秘密出口：之后的 wait 视图、投影、dsh-records 都只见过滤后的值。OptionID 不动，答复靠它匹配。
	for i := range p.Options {
		p.Options[i].Name = secretText(s.id, sanitizeACPText(p.Options[i].Name, 64))
	}
	if s.identity.Purpose == wire.SessionPurposeAutomation {
		// 自动化代答当场给出答案，从不开等待：不计入「批准应答在途」，会话任何时刻都不算卡在审批上。
		counted = true
		reqID := "acp:" + p.ToolCall.ToolCallID
		kind := dshACPToolKind(p.ToolCall.Kind)
		title := secretText(s.id, sanitizeACPText(p.ToolCall.Title, 120))
		decision := automationAnswer(kind, p.ToolCall.RawInput, s.profile.ownMCPCall, s.mcpDeclared)
		if decision == wire.DecisionAllowOnce && chooseACPOption(p.Options, decision) == "" {
			decision = wire.DecisionDenyOnce
		}
		s.mu.Lock()
		if s.state == dshClosed || s.state == dshCancelling {
			s.mu.Unlock()
			return dshCancelledOutcome, nil
		}
		if s.waitTaken(reqID) {
			s.mu.Unlock()
			return nil, &acp.Error{Code: -32600, Message: "duplicate permission request"}
		}
		s.noteWaitDone(reqID)
		s.rec.add(s.clock.Now(), "permission_auto", map[string]any{
			"waitId": reqID, "action": kind, "title": title, "decision": decision,
		})
		s.mu.Unlock()
		s.outFrame(wire.TypePermissionAuto, wire.PermissionAuto{
			ReqID: reqID, SessionID: s.id, Vendor: s.vendor, Action: kind, Command: title, Decision: decision,
		})
		if option := chooseACPOption(p.Options, decision); option != "" {
			return selectOption(option), nil
		}
		return dshCancelledOutcome, nil
	}
	toolKind := dshACPToolKind(p.ToolCall.Kind)
	command := sanitizeACPText(p.ToolCall.Title, 512)
	if len(p.ToolCall.RawInput) > 0 {
		command += " " + sanitizeACPText(string(p.ToolCall.RawInput), 1536)
	}
	command = secretText(s.id, command)
	reqID := "acp:" + p.ToolCall.ToolCallID
	s.mu.Lock()
	class := s.permissionTools[p.ToolCall.ToolCallID]
	if class == "" && p.ToolCall.Kind != "" && toolKind != "unknown" && toolKind != "other" {
		class = "kind:" + toolKind
	}
	switch {
	case s.state == dshClosed || s.state == dshCancelling:
		s.mu.Unlock()
		return dshCancelledOutcome, nil
	case s.waits[reqID] != nil:
		s.mu.Unlock()
		return nil, &acp.Error{Code: -32600, Message: "duplicate permission request"}
	}
	if agentID != "" && s.profile.ownMCPCall != nil && !s.permissionUnapplied &&
		s.profile.permissions[s.identity.PermissionMode].reach >= permissionGuarded {
		server, tool, ok := s.profile.ownMCPCall(p.ToolCall.RawInput)
		kiteServer := ok && server == mcpServerName && slices.ContainsFunc(s.mcpDeclared, func(declared wire.SessionMCPListingServer) bool {
			return declared.Name == server && declared.Source == "kite"
		})
		if option := chooseACPOption(p.Options, wire.DecisionAllowOnce); kiteServer && option != "" {
			if s.waitTaken(reqID) {
				s.mu.Unlock()
				return nil, &acp.Error{Code: -32600, Message: "duplicate permission request"}
			}
			s.noteWaitDone(reqID)
			classKey := "mcp:" + server + "/" + tool
			s.rec.add(s.clock.Now(), "permission_auto", map[string]any{
				"waitId": reqID, "action": toolKind, "title": truncateACPRunes(command, 256),
				"decision": wire.DecisionAllowOnce, "classKey": classKey,
			})
			s.mu.Unlock()
			s.outFrame(wire.TypePermissionAuto, wire.PermissionAuto{
				ReqID: reqID, SessionID: s.id, Vendor: s.vendor, Action: toolKind, Command: command,
				Decision: wire.DecisionAllowOnce, ClassKey: classKey,
			})
			return selectOption(option), nil
		}
	}
	if s.identity.PermissionMode == "fullAccess" || class != "" && s.permissionClasses[class] {
		option := chooseACPOption(p.Options, wire.DecisionAllowOnce)
		if option == "" {
			option = chooseACPOption(p.Options, wire.DecisionAllowAlways)
		}
		if option != "" {
			s.mu.Unlock()
			s.outFrame(wire.TypePermissionAuto, wire.PermissionAuto{ReqID: reqID, SessionID: s.id, Vendor: s.vendor, Action: toolKind, Command: command, Decision: wire.DecisionAllowAlways, ClassKey: class})
			return selectOption(option), nil
		}
	}
	localAlwaysID := ""
	if class != "" && chooseACPOption(p.Options, wire.DecisionAllowOnce) != "" && chooseACPOption(p.Options, wire.DecisionAllowAlways) == "" {
		localAlwaysID = "kite:allow-session"
		for {
			if _, exists := seen[localAlwaysID]; !exists {
				break
			}
			localAlwaysID += "_"
		}
		p.Options = append(p.Options, acpPermissionOption{OptionID: localAlwaysID, Name: "Allow for this conversation", Kind: "allow_always"})
	}
	permission := wire.PermissionRequest{ReqID: reqID, SessionID: s.id, Vendor: s.vendor, Workspace: s.workspace, Action: toolKind, Command: command, Danger: toolKind == "execute" || toolKind == "delete"}
	w := &dshWait{id: reqID, kind: dshWaitPermission, title: command, options: p.Options, permissionClass: class, localAlwaysID: localAlwaysID, result: make(chan map[string]any, 1), permission: &permission}
	s.waits[reqID] = w
	s.openWaitLocked(w)
	s.rec.add(s.clock.Now(), "request_permission", map[string]any{"waitId": reqID, "kind": toolKind, "title": truncateACPRunes(command, 256), "options": permissionOptionNames(p.Options)})
	s.mu.Unlock()
	s.outFrame(wire.TypePermissionReq, permission)
	select {
	case out := <-w.result:
		counted = true
		return out, nil
	case <-ctx.Done():
		return dshCancelledOutcome, nil
	case <-s.peer.Done():
		return dshCancelledOutcome, nil
	}
}

func automationAnswer(kind string, args json.RawMessage, mcpCall func(json.RawMessage) (string, string, bool), declared []wire.SessionMCPListingServer) wire.Decision {
	switch kind {
	case "edit", "delete", "move", "execute", "fetch", "switch_mode":
		return wire.DecisionDenyOnce
	case "read", "search", "think":
		return wire.DecisionAllowOnce
	}
	if mcpCall != nil {
		server, _, ok := mcpCall(args)
		if ok && slices.ContainsFunc(declared, func(entry wire.SessionMCPListingServer) bool {
			return entry.Name == server && entry.Source == "kite"
		}) {
			return wire.DecisionAllowOnce
		}
	}
	return wire.DecisionDenyOnce
}

func permissionOptionNames(opts []acpPermissionOption) []map[string]string {
	out := make([]map[string]string, 0, len(opts))
	for _, o := range opts {
		out = append(out, map[string]string{"id": o.OptionID, "kind": o.Kind, "name": sanitizeACPText(o.Name, 64)})
	}
	return out
}

// openWaitLocked：展示一个新开的 wait（view 事件 + 投影的等待卡）。
func (s *acpSession) openWaitLocked(w *dshWait) {
	spec := convproj.WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: w.id, Prompt: w.title, Queued: w.queued, Risk: wire.ApprovalRiskNormal}
	if w.kind == dshWaitAsk {
		spec.Kind, spec.Risk = wire.ConvWaitQuestion, ""
		spec.Multi = w.multi
	}
	for i, o := range w.options {
		option := wire.ConvOption{Index: i, Label: o.Name}
		if w.kind == dshWaitPermission {
			option.Decision = permissionOptionDecision(o.Kind)
		}
		spec.Options = append(spec.Options, option)
	}
	if w.kind == dshWaitAsk {
		q := wire.ConvQuestion{Text: w.title, Multi: w.multi, Free: w.view().Free}
		for i, o := range w.options {
			q.Options = append(q.Options, wire.ConvQuestionOption{Index: i, Label: o.Name})
		}
		spec.Questions = []wire.ConvQuestion{q}
	}
	s.proj.OpenWaiting(spec)
}

// closeWaitLocked 收起一个 wait（已答或撤回）。
func (s *acpSession) closeWaitLocked(w *dshWait, state string) {
	delete(s.waits, w.id)
	s.noteWaitDone(w.id) // 不论怎么关的（答了、撤回了），之后别的入口再答都得到 answer_taken
	s.proj.ResolveWaiting(w.id, state, "")
	s.rec.add(s.clock.Now(), "wait_close", map[string]any{"waitId": w.id, "state": state})
	if s.state != dshClosed {
		s.convStream.wakeDeferredResync()
	}
	if w.kind == dshWaitAsk {
		for i := range s.asks {
			if s.asks[i].WaitID == w.id {
				s.asks[i].ClosedAt = s.clock.Now()
			}
		}
		s.pruneAsksLocked()
		s.saveStateLocked()
	}
}

func (s *acpSession) hasBlockingPermissionLocked() bool {
	if s.permRespPending > 0 {
		return true
	}
	for _, w := range s.waits {
		if w.kind == dshWaitPermission && !w.taken {
			return true
		}
	}
	return false
}

func (s *acpSession) afterACPResponse(method string) {
	if method != "session/request_permission" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permRespPending > 0 {
		s.permRespPending--
	}
	s.releaseHeldLocked()
}

// cancelWaitsLocked：这一轮结束或被取消，所有还开着的批准以 cancelled 应答（ACP 要求，不等用户点）；
// 非阻塞提问卡跨轮保留，不动。
func (s *acpSession) cancelWaitsLocked() {
	for _, w := range s.waits {
		if w.kind != dshWaitPermission || w.taken {
			continue
		}
		w.taken = true
		s.permRespPending++
		w.result <- dshCancelledOutcome
		s.closeWaitLocked(w, wire.ConvWaitWithdrawn)
	}
}

// withdrawAsksLocked is session-close only. Turn completion leaves queued asks open.
func (s *acpSession) withdrawAsksLocked() {
	for _, w := range s.waits {
		if w.kind == dshWaitAsk {
			w.taken = true
			s.closeWaitLocked(w, wire.ConvWaitWithdrawn)
		}
	}
}

// answerLocked 是三个入口共用的 CAS：第一个拿到的生效，后到的得到 ErrAnswerTaken。pick 在抢到之前不改变任何状态。
func (s *acpSession) answerLocked(waitID string, choose func(w *dshWait) (map[string]any, error)) (*dshWait, error) {
	w := s.waits[waitID]
	if w == nil {
		if s.waitTaken(waitID) {
			return nil, errDSHAnswerTaken
		}
		return nil, errDSHNoWait
	}
	if w.taken {
		return nil, errDSHAnswerTaken
	}
	outcome, err := choose(w)
	if err != nil {
		return nil, err
	}
	w.taken = true
	if w.result != nil {
		if w.kind == dshWaitPermission {
			s.permRespPending++
		}
		w.result <- outcome
	}
	s.closeWaitLocked(w, wire.ConvWaitAnswered)
	return w, nil
}

const dshWaitDoneKeep = 256

func (s *acpSession) noteWaitDone(id string) {
	if s.waitDone == nil {
		s.waitDone = map[string]struct{}{}
	}
	if len(s.waitDone) >= dshWaitDoneKeep {
		s.waitDone = map[string]struct{}{}
	}
	s.waitDone[id] = struct{}{}
}

func (s *acpSession) waitTaken(id string) bool { _, ok := s.waitDone[id]; return ok }

func selectOption(optionID string) map[string]any {
	return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": optionID}}
}

func (s *acpSession) selectPermissionLocked(w *dshWait, optionID string) (map[string]any, error) {
	for _, o := range w.options {
		if o.OptionID != optionID {
			continue
		}
		if o.Kind == "allow_always" && w.permissionClass != "" {
			s.permissionClasses[w.permissionClass] = true
			if o.OptionID == w.localAlwaysID {
				if once := chooseACPOption(w.options, wire.DecisionAllowOnce); once != "" {
					return selectOption(once), nil
				}
				return nil, errDSHBadValue
			}
		}
		return selectOption(o.OptionID), nil
	}
	return nil, errDSHBadValue
}

// AnswerWait 是 REPL 内联菜单的作答入口。输了返回 ErrAnswerTaken。
func (s *acpSession) AnswerWait(waitID string, optionIDs []string) error {
	s.mu.Lock()
	if s.state == dshClosed {
		s.mu.Unlock()
		return errDSHClosed
	}
	if w := s.waits[waitID]; w != nil && w.kind == dshWaitAsk {
		if w.taken {
			s.mu.Unlock()
			return errDSHAnswerTaken
		}
		_, err := dshAskReply(*w.view(), optionIDs)
		cb := s.onAskAnswered
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if cb == nil {
			return errDSHAskRelayUnavailable
		}
		return cb(waitID, optionIDs)
	}

	_, err := s.answerLocked(waitID, func(w *dshWait) (map[string]any, error) {

		if len(optionIDs) != 1 {
			return nil, errDSHBadValue
		}
		return s.selectPermissionLocked(w, optionIDs[0])
	})
	s.mu.Unlock()
	return err
}

// Resolve 是网页批准卡（permission.response）的入口。不是本对象的请求就当没看见；输了的那一方得到一条
// conv.answer.result(answer_taken)，不静默丢弃。
func (s *acpSession) Resolve(r wire.PermissionResponse) error {
	s.mu.Lock()
	w, mine := s.waits[r.ReqID]
	if mine && w.kind != dshWaitPermission {
		s.mu.Unlock()
		return errDSHBadValue
	}
	if !mine && !s.waitTaken(r.ReqID) {
		s.mu.Unlock()
		return nil
	}
	_, err := s.answerLocked(r.ReqID, func(w *dshWait) (map[string]any, error) {
		if opt := chooseACPOption(w.options, r.Decision); opt != "" {
			return s.selectPermissionLocked(w, opt)
		}
		return dshCancelledOutcome, nil
	})
	s.mu.Unlock()
	if errors.Is(err, errDSHAnswerTaken) {
		s.outFrame(wire.TypeConvAnswerResult, wire.ConvAnswerResult{SessionID: s.id, WaitID: r.ReqID, Result: wire.ConvAnswerFailed, Reason: wire.ConvReasonAnswerTaken})
	}
	return err
}

// AnswerConv 是 MCP / 对话页作答（conv.answer）的入口：Picks 是卡上选项的位置。
func (s *acpSession) AnswerConv(cmd wire.ConvAnswer) wire.ConvAnswerResult {
	res := wire.ConvAnswerResult{SessionID: s.id, WaitID: cmd.WaitID, RequestID: cmd.RequestID, Result: wire.ConvAnswerApplied}
	var ids []string
	s.mu.Lock()
	if s.state == dshClosed {
		s.mu.Unlock()
		res.Result, res.Reason = wire.ConvAnswerFailed, wire.ConvReasonSessionEnded
		return res
	}
	if w := s.waits[cmd.WaitID]; w != nil && w.kind == dshWaitAsk {
		var selected []string
		valid := !cmd.Discuss && len(cmd.Answers) == 1 && cmd.Answers[0].Text == ""
		if valid {
			for _, i := range cmd.Answers[0].Picks {
				if i < 0 || i >= len(w.options) {
					valid = false
					break
				}
				selected = append(selected, w.options[i].OptionID)
			}
		}
		s.mu.Unlock()
		if !valid {
			res.Result = wire.ConvAnswerFailed
			res.Reason = wire.ConvReasonAnswersInvalid
			return res
		}
		err := s.AnswerWait(cmd.WaitID, selected)
		if err != nil {
			res.Result = wire.ConvAnswerFailed
			res.Reason = wire.ConvReasonSessionEnded
			if errors.Is(err, errDSHAnswerTaken) {
				res.Reason = wire.ConvReasonAnswerTaken
			} else if errors.Is(err, errDSHBadValue) {
				res.Reason = wire.ConvReasonAnswersInvalid
			} else if errors.Is(err, errDSHAskRelayUnavailable) {
				res.Reason = wire.ConvReasonUnsupported
			}
		}
		return res
	}

	_, err := s.answerLocked(cmd.WaitID, func(w *dshWait) (map[string]any, error) {
		if cmd.Discuss || len(cmd.Answers) != 1 {
			return nil, errDSHBadValue
		}
		for _, idx := range cmd.Answers[0].Picks {
			if idx < 0 || idx >= len(w.options) {
				return nil, errDSHBadValue
			}
			ids = append(ids, w.options[idx].OptionID)
		}

		if len(ids) != 1 {
			return nil, errDSHBadValue
		}
		return s.selectPermissionLocked(w, ids[0])
	})
	s.mu.Unlock()
	switch {
	case err == nil:
	case errors.Is(err, errDSHAnswerTaken):
		res.Result, res.Reason = wire.ConvAnswerFailed, wire.ConvReasonAnswerTaken
	case errors.Is(err, errDSHBadValue):
		res.Result, res.Reason = wire.ConvAnswerFailed, wire.ConvReasonAnswersInvalid
	default:
		res.Result, res.Reason = wire.ConvAnswerFailed, wire.ConvReasonSessionEnded
	}
	return res
}

// ── 非阻塞提问 ─────────────────────────────────────────────────────────────

// OpenAsk 开一张非阻塞提问卡。题面通过投影交给 relay 的公共等待存储；
// 卡不占输入框，不让会话进入「等你」，跨轮保留。
func (s *acpSession) OpenAsk(waitID, toolCallID, title string, options []dshAskOption, multi bool) error {
	if s.identity.Purpose == wire.SessionPurposeAutomation {
		message := secretText(s.id, sanitizeACPText(title, 120))
		s.rec.add(s.clock.Now(), "permission_auto", map[string]any{
			"waitId": waitID, "action": "ask", "title": message, "decision": wire.DecisionDenyOnce,
		})
		s.outFrame(wire.TypePermissionAuto, wire.PermissionAuto{
			ReqID: waitID, SessionID: s.id, Vendor: s.vendor, Action: "ask", Command: message, Decision: wire.DecisionDenyOnce,
		})
		return errors.New("cancelled")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return errDSHClosed
	}
	if s.waits[waitID] != nil || s.waitTaken(waitID) {
		return nil
	}
	open := 0
	for _, a := range s.asks {
		if a.ClosedAt.IsZero() {
			open++
		}
	}
	if open >= dshAskOpenMax {
		return errors.New("ask_limit")
	}
	safeOptions := make([]dshAskOption, len(options))
	for i, o := range options {
		o.Label = secretText(s.id, o.Label) // 出口脱敏；ID 不动
		safeOptions[i] = o
	}
	rec := dshAskRecord{WaitID: waitID, ToolCallID: toolCallID, Title: secretText(s.id, title), Options: safeOptions, Multi: multi, OpenedAt: s.clock.Now()}
	s.asks = append(s.asks, rec)
	s.attachAskLocked(rec)
	s.saveStateLocked()
	return nil
}

func (s *acpSession) attachAskLocked(rec dshAskRecord) {
	w := &dshWait{id: rec.WaitID, kind: dshWaitAsk, title: rec.Title, multi: rec.Multi, queued: true}
	for _, o := range rec.Options {
		w.options = append(w.options, acpPermissionOption{OptionID: o.ID, Name: o.Label})
	}
	s.waits[w.id] = w
	s.openWaitLocked(w)
	s.rec.add(s.clock.Now(), "ask_open", map[string]any{"waitId": w.id, "options": len(rec.Options)})
}

// 进程内的已关闭与未关闭提问都有限额，避免长会话内存无界增长。
const (
	dshAskClosedMax = 32
	dshAskOpenMax   = 64
)

// pruneAsksLocked 丢掉过期的已关闭项；剩下的已关闭项超过上限时丢最早关闭的。
func (s *acpSession) pruneAsksLocked() {
	now := s.clock.Now()
	kept := s.asks[:0]
	closed := 0
	for _, a := range s.asks {
		if !a.ClosedAt.IsZero() {
			if now.Sub(a.ClosedAt) > dshAskKeepAfter {
				continue
			}
			closed++
		}
		kept = append(kept, a)
	}
	for closed > dshAskClosedMax { // kept 里已关闭项按关闭先后混在其中，丢最早关闭的
		oldest := -1
		for i, a := range kept {
			if !a.ClosedAt.IsZero() && (oldest < 0 || a.ClosedAt.Before(kept[oldest].ClosedAt)) {
				oldest = i
			}
		}
		kept = append(kept[:oldest], kept[oldest+1:]...)
		closed--
	}
	s.asks = kept
}

func (s *acpSession) restoreAsksLocked() {
	s.asks = nil
}

func (s *acpSession) saveStateLocked() {
	if s.ledgerDir == "" || s.upgradeStopped || s.recordReleased {
		return
	}
	doc := dshStateDoc{SessionID: s.id, Identity: s.identity, RunID: s.runID, NativeID: s.agentID, ResumeMethod: s.resumeMethod, NativeIDs: s.nativeIDs, Agent: s.agent, Workspace: s.workspace, InitialPromptClass: s.initialClass}
	doc.SelectedModel = s.selectedModel
	doc.SelectedEffort = s.selectedEffort
	doc.IgnoredUpdates = s.ignored
	if s.isDSH() {
		doc.Model = s.modelNativeLocked()
	}
	if s.state == dshClosed {
		doc.ClosedAt = s.clock.Now()
		doc.CloseCode = s.closeCode
	}
	if err := saveDurableJSON(s.ledgerDir, dshStateFile, doc); err != nil {
		s.log.Warn("DSH 状态落盘失败", zap.String("session", s.id), zap.Error(err))
		return
	}
	s.lastSavedModel = doc.Model
	s.ignoredDirty = false
}

func (s *acpSession) flushOutputPumps() {
	if s.textPump != nil {
		s.textPump.Flush()
	}
	if s.thoughtPump != nil {
		s.thoughtPump.Flush()
	}
}

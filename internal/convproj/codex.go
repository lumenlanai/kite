package convproj

import (
	"encoding/json"
	"math"
	"net/url"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── Codex rollout → 统一条目 ─────────────────────────────────────────────────
//
// 每行 {timestamp, ordinal, type, payload}。记录形态表：
//
//	event_msg / task_started    payload.turn_id
//	event_msg / task_complete   payload.turn_id；duration_ms
//	event_msg / turn_aborted    payload.turn_id；duration_ms
//	event_msg / item_completed  payload.item.type 与 item.id；UserMessage.content 是数组、client_id 是送达编号，
//	                            AgentMessage.content 是数组
//	turn_context                model / effort
//
// 动作只从 item_completed 里出：function_call 的名字是泛化的，CommandExecution / McpToolCall /
// FileChange 才带完整的类型、状态与结果，所以 Codex 的动作没有「运行中」这一态——它完成时才
// 进记录。其余记录（response_item / world_state / token_usage_record 等）不进对话。
//
// 回滚（Esc Esc → 回退）不是在原文件里改，而是写一个同 session 的新文件，session_meta.history_base
// 指明「前面沿用哪个线程的前多少字节」；怎么接这两份文件是读取器的事（CodexMeta 取这个字段），
// 这里只管一份文件里的行。

// CodexMeta 是 session_meta 里读取器要用的字段。ok=false 表示这一行不是 session_meta。
type CodexMeta struct {
	ThreadID            string
	ParentThreadID      string // 非空 = 子线程（守卫 / 子智能体），不是用户的主对话
	CLIVersion          string
	AgentPath           string
	Role                string
	HistoryStartOrdinal int64
	Base                *CodexHistoryBase
}

// CodexHistoryBase 是「前面沿用哪个线程的前多少字节」。
type CodexHistoryBase struct {
	ThreadID       string `json:"thread_id"`
	EndOrdinalExcl int64  `json:"end_ordinal_exclusive"`
	EndByteOffset  int64  `json:"end_byte_offset"`
}

func ParseCodexMeta(line []byte) (CodexMeta, bool) {
	var r struct {
		Type    string `json:"type"`
		Payload struct {
			ID                  string            `json:"id"`
			SessionID           string            `json:"session_id"`
			ParentThreadID      string            `json:"parent_thread_id"`
			CLIVersion          string            `json:"cli_version"`
			HistoryBase         *CodexHistoryBase `json:"history_base"`
			AgentPath           string            `json:"agent_path"`
			Role                string            `json:"agent_role"`
			HistoryStartOrdinal int64             `json:"subagent_history_start_ordinal"`
			Source              json.RawMessage   `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &r) != nil || r.Type != "session_meta" {
		return CodexMeta{}, false
	}
	id := r.Payload.ID
	if id == "" {
		id = r.Payload.SessionID
	}
	var source struct {
		Subagent struct {
			ThreadSpawn struct {
				Parent string `json:"parent_thread_id"`
				Path   string `json:"agent_path"`
				Role   string `json:"agent_role"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	_ = json.Unmarshal(r.Payload.Source, &source)
	parent, path := r.Payload.ParentThreadID, r.Payload.AgentPath
	if parent == "" {
		parent = source.Subagent.ThreadSpawn.Parent
	}
	if path == "" {
		path = source.Subagent.ThreadSpawn.Path
	}
	role := r.Payload.Role
	if role == "" {
		role = source.Subagent.ThreadSpawn.Role
	}
	return CodexMeta{ThreadID: id, ParentThreadID: parent, AgentPath: path, Role: role, HistoryStartOrdinal: r.Payload.HistoryStartOrdinal, CLIVersion: r.Payload.CLIVersion, Base: r.Payload.HistoryBase}, true
}

type codexRecord struct {
	Ordinal   *int64          `json:"ordinal"`
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexEvent struct {
	Type       string          `json:"type"`
	TurnID     string          `json:"turn_id"`
	DurationMs int64           `json:"duration_ms"`
	Error      json.RawMessage `json:"error"`
	Item       *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"item"`
	StartedAtMs   int64 `json:"started_at_ms"`
	CompletedAtMs int64 `json:"completed_at_ms"`
}

// codexImpl 记下读到的最大 ordinal：同一条记录（ordinal 不超过已读到的）再读一遍不产生任何变化。
type codexImpl struct {
	last         int64
	closedTurn   string
	asks         map[string]*codexAsk // 提问调用 call_id → 它在投影里的对应
	threadID     string
	children     map[string]string // parent native ID + agent path → original action ID
	childStreams map[string]*codexChildStream
}

func newCodexImpl() *codexImpl {
	return &codexImpl{last: -1, asks: map[string]*codexAsk{}, children: map[string]string{}, childStreams: map[string]*codexChildStream{}}
}

// 已知但不进对话的记录与事件类型。
var (
	codexIgnoredRecords = map[string]bool{
		"world_state": true, "token_usage_record": true,
	}
	codexIgnoredEvents = map[string]bool{
		"token_count": true, "thread_settings_applied": true,
		"raw_response_completed": true, // 一次模型回应的用量
	}
)

func (c *codexImpl) feed(p *Projection, line []byte, off, end int64) {
	var r codexRecord
	if json.Unmarshal(line, &r) != nil {
		return
	}
	if r.Ordinal != nil {
		if *r.Ordinal <= c.last {
			return
		}
		c.last = *r.Ordinal
	}
	at := parseMS(r.Timestamp)
	if p.turnOpen && at > 0 {
		p.live.outputSince, p.live.outputSrc = at, wire.ConvOutputLastRecord
	}
	switch r.Type {
	case "event_msg":
	case "compacted":
		p.clearCompactingLocked()
		return
	case "response_item":
		c.subtaskResponse(p, &r, at)
		// 调用行与调用输出：只喂进行中层，不进正式层（正式动作只来自 item_completed）。
		c.responseItem(p, &r, at)
		c.questionItem(p, r.Payload, at) // 提问的调用与输出另走提问卡
		return
	case "session_meta":
		if m, ok := ParseCodexMeta(line); ok {
			c.threadID = m.ThreadID
			if m.CLIVersion != "" {
				p.setVersion(m.CLIVersion)
			}
		}
		return
	case "turn_context":
		var tc struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
		}
		if json.Unmarshal(r.Payload, &tc) == nil {
			p.markModel(tc.Model, tc.Effort)
		}
		return
	default:
		if !codexIgnoredRecords[r.Type] {
			p.unknown(r.Type)
		}
		return
	}
	var ev codexEvent
	if len(r.Payload) == 0 || json.Unmarshal(r.Payload, &ev) != nil || ev.Type == "" {
		p.mismatch("event_msg", "payload.type")
		return
	}
	switch ev.Type {
	case "compacted":
		p.clearCompactingLocked()
	case "task_started":
		if ev.TurnID == "" {
			p.mismatch("task_started", "turn_id")
			return
		}
		c.closedTurn = ""
		if p.turnOpen && ev.TurnID != p.turnKey {
			p.endTurnLocked(wire.ConvTurnEnded, p.turnKey, at, 0)
		}
		p.beginTurn(ev.TurnID, at)
		if !p.replaying && !p.st.muted && !p.opt.Child && at >= p.opt.ReportFrom && p.opt.PromptSink != nil {
			p.opt.PromptSink(ev.TurnID, at)
		}
	case "task_complete":
		if ev.TurnID == "" {
			p.mismatch("task_complete", "turn_id")
			return
		}
		if p.turnOpen && len(ev.Error) > 0 && string(ev.Error) != "null" {
			if cur := p.st.get(p.turnID); cur != nil {
				it := *cur
				it.EndReason = "model_error"
				p.st.put(it)
			}
		}
		c.closedTurn = ev.TurnID
		p.endTurnLocked(wire.ConvTurnDone, ev.TurnID, at, ev.DurationMs)
	case "turn_aborted":
		if ev.TurnID == "" {
			p.mismatch("turn_aborted", "turn_id")
			return
		}
		p.endTurnLocked(wire.ConvTurnInterrupted, ev.TurnID, at, ev.DurationMs)
	case "item_completed":
		if ev.Item != nil && ev.Item.Type == "ContextCompaction" {
			p.clearCompactingLocked()
			return
		}
		if ev.Item == nil || ev.Item.Type == "" || ev.Item.ID == "" {
			p.mismatch("item_completed", "item")
			return
		}
		if !p.turnOpen && !(c.closedTurn != "" && (ev.TurnID == "" || ev.TurnID == c.closedTurn)) {
			p.beginTurn(ev.TurnID, at)
		}
		if ev.CompletedAtMs > 0 {
			at = ev.CompletedAtMs
		}
		codexItem(p, ev, r.Payload, at)
	default:
		if !codexIgnoredEvents[ev.Type] {
			p.unknown("event_msg:" + ev.Type)
		}
	}
}

func codexItem(p *Projection, ev codexEvent, payload json.RawMessage, at int64) {
	var wrap struct {
		Item json.RawMessage `json:"item"`
	}
	if json.Unmarshal(payload, &wrap) != nil {
		p.mismatch("item_completed", "item")
		return
	}
	id := p.id(ev.Item.ID)
	switch ev.Item.Type {
	case "UserMessage":
		var it struct {
			// ClientID 是送达时交给 codex 的 clientUserMessageId（0.161.0 起写进记录）。
			ClientID string `json:"client_id"`
			Content  []struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(wrap.Item, &it) != nil || it.Content == nil {
			p.mismatch("item_completed.UserMessage", "content")
			return
		}
		var parts []string
		images := 0
		for _, b := range it.Content {
			switch b.Type {
			case "text":
				if b.Text != nil {
					parts = append(parts, *b.Text)
				}
			case "local_image", "image":
				images++
			}
		}
		p.emitUserClient(id, it.ClientID, strings.Join(parts, "\n"), images, at)
	case "AgentMessage":
		var it struct {
			Content []struct {
				Text *string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(wrap.Item, &it) != nil || it.Content == nil {
			p.mismatch("item_completed.AgentMessage", "content")
			return
		}
		var parts []string
		for _, b := range it.Content {
			if b.Text != nil {
				parts = append(parts, *b.Text)
			}
		}
		text := strings.Join(parts, "\n")
		if strings.TrimSpace(text) == "" {
			return
		}
		text, embeds := parseCodexDirectives(text, p.opt.Cwd)
		text, embeds = pruneEmbeds(p.cut(text, maxItemText), embeds)
		p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindText, At: at, Text: text, Embeds: embeds})
	case "Reasoning":
		var it struct {
			Summary []json.RawMessage `json:"summary_text"`
		}
		_ = json.Unmarshal(wrap.Item, &it)
		var parts []string
		for _, raw := range it.Summary {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				parts = append(parts, s)
				continue
			}
			var o struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(raw, &o) == nil {
				parts = append(parts, o.Text)
			}
		}
		text := strings.Join(parts, "\n")
		p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindThinking, At: at, Text: p.cut(text, maxItemText), Hidden: text == ""})
	case "CommandExecution":
		codexCommand(p, id, wrap.Item, at)
	case "McpToolCall":
		codexMCP(p, id, wrap.Item, at)
	case "FileChange":
		codexFileChange(p, id, wrap.Item, at)
	case "ImageView":
		var it struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(wrap.Item, &it)
		p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindAction, At: at, StartedAt: at, EndedAt: at, State: wire.ConvActionDone,
			ActionKind: wire.ConvActionImage, Tool: "ImageView", Summary: &wire.ConvActionSummary{Path: filePath(it.Path)}, Image: &wire.ConvImage{Path: filePath(it.Path)}})
	case "Extension":
		codexExtension(p, id, wrap.Item, at)
	case "ContextCompaction":
		p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindNote, At: at, NoteKind: wire.ConvNoteCompacted})
	default:
		p.unknown("item:" + ev.Item.Type)
	}
}

// filePath 把 file:// 地址还原成本地路径（记录里图片路径两种写法都有）。
func filePath(s string) string {
	rest, ok := strings.CutPrefix(s, "file://")
	if !ok {
		return s
	}
	if u, err := url.PathUnescape(rest); err == nil {
		return u
	}
	return rest
}

type codexDuration struct {
	Secs  int64 `json:"secs"`
	Nanos int64 `json:"nanos"`
}

func (d codexDuration) ms() int64 { return d.Secs*1000 + d.Nanos/1_000_000 }

func codexState(status string) string {
	switch status {
	case "completed":
		return wire.ConvActionDone
	case "declined", "rejected":
		return wire.ConvActionRejected
	}
	return wire.ConvActionFailed
}

func codexAction(id string, at int64, kind, tool, status string, d codexDuration) wire.ConvItem {
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindAction, At: at, EndedAt: at, ActionKind: kind, Tool: tool, State: codexState(status)}
	it.StartedAt = at
	if ms := d.ms(); ms > 0 && at >= ms {
		it.StartedAt = at - ms
	}
	return it
}

// shellCommand 把 argv 还原成人读的命令：bash -lc "xxx" 取 xxx，其余用空格连起来。
func shellCommand(argv []string) string {
	if len(argv) == 3 && (argv[1] == "-lc" || argv[1] == "-c") {
		return argv[2]
	}
	return strings.Join(argv, " ")
}

func codexCommand(p *Projection, id string, raw json.RawMessage, at int64) {
	var it struct {
		Command  []string `json:"command"`
		Status   string   `json:"status"`
		ExitCode *int     `json:"exit_code"`
		Output   string   `json:"aggregated_output"`
		Parsed   []struct {
			Type string `json:"type"`
			Path string `json:"path"`
		} `json:"parsed_cmd"`
		ProcessID json.RawMessage `json:"process_id"`
		Source    string          `json:"source"`
	}
	var dur struct {
		Duration codexDuration `json:"duration"`
	}
	if json.Unmarshal(raw, &it) != nil {
		p.mismatch("item_completed.CommandExecution", "command")
		return
	}
	_ = json.Unmarshal(raw, &dur)
	cmd := shellCommand(it.Command)
	if it.Source == "user_shell" {
		// 用户在终端里敲的 `!命令`：是用户说的一句话，不是智能体的动作。记录完成时才出现，没有运行中一态。
		sh := wire.ConvShell{Command: cmd, State: wire.ConvActionDone, ExitCode: it.ExitCode, DurationMs: dur.Duration.ms()}
		if (it.ExitCode != nil && *it.ExitCode != 0) || (it.Status != "" && codexState(it.Status) != wire.ConvActionDone) {
			sh.State = wire.ConvActionFailed
		}
		p.fillShellOutput(&sh, it.Output, "")
		p.emitShell(id, at, math.MaxInt64, sh)
		return
	}
	kind, sum := wire.ConvActionCommand, &wire.ConvActionSummary{Command: p.cut(cmd, maxCommand)}
	if len(it.Parsed) > 0 {
		allRead := true
		for _, c := range it.Parsed {
			if c.Type != "read" || c.Path == "" {
				allRead = false
			}
		}
		if allRead {
			kind, sum = wire.ConvActionRead, &wire.ConvActionSummary{Path: it.Parsed[0].Path}
		}
	}
	a := codexAction(id, at, kind, "shell", it.Status, dur.Duration)
	if it.ExitCode != nil && *it.ExitCode != 0 {
		a.State = wire.ConvActionFailed
	}
	a.Summary = sum
	a.Result = &wire.ConvActionResult{ExitCode: it.ExitCode, Ref: p.bodyRef(it.Output, maxPreview), Preview: p.resultPreview(it.Output), Bytes: int64(len(it.Output)), IsError: a.State == wire.ConvActionFailed}
	if p.lineTextCut() {
		a.Result.Bytes = 0 // 输出被截过：字节数不可信，不报
	}
	p.addItem(a)
	p.codexProcDone(it.ProcessID, id)
	p.resolveWaitsFor(id)
}

func codexMCP(p *Projection, id string, raw json.RawMessage, at int64) {
	var it struct {
		Server   string          `json:"server"`
		Tool     string          `json:"tool"`
		Status   string          `json:"status"`
		Duration codexDuration   `json:"duration"`
		Result   json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &it) != nil || it.Tool == "" {
		p.mismatch("item_completed.McpToolCall", "tool")
		return
	}
	a := codexAction(id, at, wire.ConvActionMCP, it.Server+"."+it.Tool, it.Status, it.Duration)
	a.Summary = &wire.ConvActionSummary{Server: it.Server, Tool: it.Tool}
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var text string
	if len(it.Result) > 0 && it.Result[0] == '{' && json.Unmarshal(it.Result, &res) == nil {
		var parts []string
		for _, c := range res.Content {
			parts = append(parts, c.Text)
		}
		text = strings.Join(parts, "\n")
		if res.IsError {
			a.State = wire.ConvActionFailed
		}
	}
	a.Result = &wire.ConvActionResult{Ref: p.bodyRef(text, maxPreview), Preview: p.resultPreview(text), Bytes: int64(len(text)), IsError: a.State == wire.ConvActionFailed}
	if p.lineTextCut() {
		a.Result.Bytes = 0
	}
	p.addItem(a)
	p.resolveWaitsFor(id)
}

func codexFileChange(p *Projection, id string, raw json.RawMessage, at int64) {
	var it struct {
		Status  string          `json:"status"`
		Changes json.RawMessage `json:"changes"`
	}
	if json.Unmarshal(raw, &it) != nil {
		p.mismatch("item_completed.FileChange", "changes")
		return
	}
	ecs := codexPatches(parseCodexChanges(it.Changes))
	a := codexAction(id, at, wire.ConvActionEdit, "apply_patch", it.Status, codexDuration{})
	a.Changes = make([]wire.ConvChange, len(ecs))
	for i, ec := range ecs {
		a.Changes[i] = ec.Change
	}
	if len(ecs) > 0 {
		a.Summary = &wire.ConvActionSummary{Path: ecs[0].Change.Path}
		if len(ecs) == 1 && ecs[0].Change.Op == wire.ConvChangeCreate {
			a.ActionKind = wire.ConvActionWrite
		}
	}
	// 没真正落下的改动（被拒 / 失败）不给差异。
	if a.State != wire.ConvActionDone {
		for i := range a.Changes {
			a.Changes[i].Diffable = false
		}
		ecs = nil
	}
	// 内容被截过：只报路径与方式，不给差异与增删行数。
	if p.lineTextCut() {
		for i := range a.Changes {
			a.Changes[i].Diffable, a.Changes[i].Added, a.Changes[i].Removed = false, nil, nil
		}
		ecs = nil
	}
	p.setPatches(id, ecs, a.Changes)
	p.addItem(a)
	p.resolveWaitsFor(id)
}

func codexExtension(p *Projection, id string, raw json.RawMessage, at int64) {
	// result 里是整张图的编码（可达数 MB），这里不取。
	var it struct {
		Kind      string          `json:"kind"`
		Status    string          `json:"status"`
		SavedPath string          `json:"savedPath"`
		Failure   json.RawMessage `json:"failure"`
	}
	if json.Unmarshal(raw, &it) != nil {
		p.mismatch("item_completed.Extension", "kind")
		return
	}
	a := codexAction(id, at, wire.ConvActionOther, it.Kind, it.Status, codexDuration{})
	if strings.HasPrefix(it.Kind, "image_gen") {
		a.ActionKind = wire.ConvActionImage
		if it.SavedPath != "" {
			a.Image = &wire.ConvImage{Path: filePath(it.SavedPath)}
		}
	}
	if len(it.Failure) > 0 && string(it.Failure) != "null" {
		a.State = wire.ConvActionFailed
	}
	a.Summary = &wire.ConvActionSummary{}
	p.addItem(a)
}

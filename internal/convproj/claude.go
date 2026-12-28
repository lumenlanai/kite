package convproj

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── Claude Code transcript → 统一条目 ────────────────────────────────────────
//
// 记录形态表。表内的记录类型缺必需字段 / 字段类型不对 → 这一个会话「形态不符」降级；
// 表外的记录类型与块类型一律忽略并计数，不影响其余。
//
//	user        uuid；message.content 是字符串或块数组
//	assistant   uuid；message.content 是块数组（text.text / thinking.thinking 字符串，tool_use.id / name）
//	system      uuid；subtype=turn_duration 取 durationMs
//	attachment  uuid；attachment.type=queued_command 取 prompt
//
// 当前对话 = 从最新叶子沿 parentUuid 回到根的那条链，不是文件顺序：回退（Esc Esc）会从早先节点分叉，
// 分叉后旁支的条目发 retract。

type claudeRecord struct {
	Type              string  `json:"type"`
	Subtype           string  `json:"subtype"`
	UUID              string  `json:"uuid"`
	PromptID          string  `json:"promptId"`
	ParentUUID        *string `json:"parentUuid"`
	IsSidechain       bool    `json:"isSidechain"`
	IsAPIErrorMessage bool    `json:"isApiErrorMessage"`
	Error             string  `json:"error"`
	IsMeta            bool    `json:"isMeta"`
	IsCompactSummary  bool    `json:"isCompactSummary"`
	// QueueTranscriptOnly 为真：这条记录只记进转录，终端没有因此开新一轮（Claude Code 续接时
	// 补写的上次未完成的后台任务汇总等）。判断只看这个字段，不看正文写了什么。
	QueueTranscriptOnly bool   `json:"queueTranscriptOnly"`
	Timestamp           string `json:"timestamp"`
	Version             string `json:"version"`
	Effort              string `json:"effort"`
	PermissionMode      string `json:"permissionMode"`
	DurationMs          int64  `json:"durationMs"`
	Operation           string `json:"operation"`
	Content             string `json:"content"`
	Origin              *struct {
		Kind         string `json:"kind"`
		From         string `json:"from"`
		SenderTaskID string `json:"senderTaskId"`
		Handback     bool   `json:"handback"`
		Report       string `json:"handbackReportText"`
	} `json:"origin"`
	Message *struct {
		Model      string          `json:"model"`
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
	} `json:"message"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Attachment    *struct {
		Type      string          `json:"type"`
		Prompt    json.RawMessage `json:"prompt"`
		Content   json.RawMessage `json:"content"`
		HookEvent string          `json:"hookEvent"`
		HumanTurn bool            `json:"humanTurn"`
		Origin    *struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	} `json:"attachment"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Thinking  *string         `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
	Source    *struct {
		Type string `json:"type"`
	} `json:"source"`
}

type claudeImpl struct {
	subtasks  map[string]string // agentId → original action ID
	handbacks map[string]string // original action ID → pending authoritative report
	chain     []string
	chainPos  map[string]int
	tip       string
	// recItems：这条记录派生出的条目编号，分叉时据此撤回。
	recItems map[string][]string
	// 工具调用：tool_use id → 名字与摘要里的路径（结果回来时取补丁、判图片要用）
	toolName map[string]string
	toolPath map[string]string
	// 最近一条用户条目，终端里贴的图的来源记录（isMeta）补在它上面。
	lastUser string
	// seen：读过的记录 uuid（含被回退撤掉的）。同一条记录再读一遍不产生任何变化，也不把撤掉的旁支复活。
	seen map[string]struct{}
	// current：已经读到这次启动之后写的记录。permission-mode 行不带时间，靠它与上一次启动留下的旧行分开。
	current bool
}

func newClaudeImpl() *claudeImpl {
	return &claudeImpl{subtasks: map[string]string{}, seen: map[string]struct{}{}, chainPos: map[string]int{}, recItems: map[string][]string{}, toolName: map[string]string{}, toolPath: map[string]string{}}
}

// 已知但不进对话的记录类型：静默忽略，不计入「未知」。
var claudeIgnoredTypes = map[string]bool{
	"last-prompt": true, "mode": true, "atis-latch": true, "ai-title": true,
	"file-history-snapshot": true, "cost-state": true, "api-request-blob": true,
	"api-request-shape": true,
	// 只记会话元数据：出网清单、请求路由、归属账号、工具清单、派生来源、关联 PR、文件备份增量；
	// call-started 是工具调用的开始标记，调用本身在 assistant 记录的 tool_use 里。
	"data-flow-records": true, "api-request-route": true, "session-owner": true, "call-started": true,
	"pr-link": true, "tools-used": true, "derived-from": true, "file-history-delta": true,
}

func (c *claudeImpl) feed(p *Projection, line []byte, off, end int64) {
	var r claudeRecord
	if json.Unmarshal(line, &r) != nil {
		return // 半截或损坏的行：不是形态问题，下一行照常
	}
	switch r.Type {
	case "user", "assistant", "system", "attachment":
	case "queue-operation":
		switch r.Operation {
		case "enqueue":
			p.nativeQueued++
		case "dequeue", "remove", "popAll":
			if p.nativeQueued > 0 {
				p.nativeQueued--
			}
			if r.Operation == "popAll" && !p.replaying {
				p.popped = append(p.popped, r.Content)
			}
		}
		if r.Operation == "enqueue" {
			if id := p.opt.Pairing.queued(p.srcPath, off, parseMS(r.Timestamp), r.Content); id != "" {
				if !p.replaying {
					p.pairs = append(p.pairs, PairEvent{DeliveryID: id, Kind: PairQueued})
				}
			}
		}
		return
	case "api-request":
		// 主线程发出的一次模型请求：智能体在输出的最近时刻（只供读会话的 MCP 用）。
		if !r.IsSidechain && p.turnOpen {
			if at := parseMS(r.Timestamp); at > 0 && at >= p.live.outputSince {
				p.live.outputSince, p.live.outputSrc = at, wire.ConvOutputRequest
			}
		}
		return
	case "permission-mode":
		c.permission(p, r.PermissionMode)
		return
	default:
		if !claudeIgnoredTypes[r.Type] {
			p.unknown(r.Type)
		}
		return
	}
	if r.UUID == "" {
		p.mismatch(r.Type, "uuid")
		return
	}
	if r.IsSidechain && !p.opt.Child {
		return // 子智能体的记录不进主对话；只有子任务自己的投影（Options.Child）收它们
	}
	if _, dup := c.seen[r.UUID]; dup {
		return
	}
	c.seen[r.UUID] = struct{}{}
	if r.Version != "" {
		p.setVersion(r.Version)
	}
	c.link(p, &r)
	at := parseMS(r.Timestamp)
	if at > 0 && at >= p.opt.ReportFrom {
		c.current = true
	}
	if r.Type == "user" {
		c.permission(p, r.PermissionMode)
	}
	c.subtaskHandback(p, &r)
	c.taskNotifications(p, &r, at)
	switch r.Type {
	case "user":
		c.user(p, &r, at, off)
	case "assistant":
		p.clearCompactingOnActivityLocked(at)
		c.assistant(p, &r, at)
	case "system":
		switch r.Subtype {
		case "compact_boundary":
			p.clearCompactingLocked()
		case "local_command":
			// 本地命令的输出也会写成这种记录：与用户记录同一口径产出本地命令事实，不看配对结果。
			echo := strings.TrimSpace(r.Content)
			live := !p.replaying && !p.st.muted && !p.opt.Child && at >= p.opt.ReportFrom
			if live && p.opt.UserFactSink != nil &&
				(strings.HasPrefix(echo, "<local-command-stdout>") || strings.HasPrefix(echo, "<local-command-stderr>")) {
				p.userFacts = append(p.userFacts, UserFact{Kind: UserFactLocalCommand, AtMs: at})
			}
			c.pairLocalCommand(p, r.UUID, r.Content, at, off)
			if !isClaudeLocalCommand(r.Content) {
				p.unknown("system:" + r.Subtype)
			}
		case "turn_duration":
			if !p.turnOpen && p.stopClosed != "" && p.stopClosed == p.turnID {
				p.shapes = append(p.shapes, wire.ConvShape{
					SessionID: p.opt.SessionID, Vendor: p.opt.Vendor, Version: p.opt.Version,
					RecordType: "turn_duration", Field: "after_stop_settle",
				})
				return
			}
			p.endTurnLocked(wire.ConvTurnDone, r.UUID, at, r.DurationMs)
		case "stop_hook_summary":
		default:
			p.unknown("system:" + r.Subtype)
		}
	case "attachment":
		if r.Attachment == nil {
			p.mismatch("attachment", "attachment")
			return
		}
		switch r.Attachment.Type {
		case "queued_command":
			c.queued(p, &r, at, off)
		case "hook_additional_context":
			c.interjected(p, &r, at)
		}
	}
}

// permission 记下这次启动里终端当前的权限档（Claude Code 自己的叫法）。它写在单独的 permission-mode 行里，
// 也随每条用户输入带一份。补读历史时同样要记：那几行可能就是这次启动刚写的。
func (c *claudeImpl) permission(p *Projection, mode string) {
	if mode != "" && c.current && !p.replaying && !p.opt.Child && p.opt.PermissionSink != nil {
		p.permission = mode
	}
}

func (c *claudeImpl) interjected(p *Projection, r *claudeRecord, at int64) {
	const marker = "[kite-interject:"
	var blocks []string
	if r.Attachment.HookEvent != "PostToolUse" || json.Unmarshal(r.Attachment.Content, &blocks) != nil {
		return
	}
	for _, block := range blocks {
		if !strings.HasPrefix(block, marker) {
			continue
		}
		for rest := strings.TrimPrefix(block, marker); rest != ""; {
			deliveryID, text, ok := strings.Cut(rest, "]\n")
			if !ok || deliveryID == "" || len(deliveryID) > 160 || strings.ContainsAny(deliveryID, "[]\r\n") {
				break
			}
			body, next, _ := strings.Cut(text, "\n"+marker)
			id := p.id(r.UUID + ":" + deliveryID)
			item := wire.ConvItem{ID: id, Kind: wire.ConvKindUser, Source: wire.ConvSourceKite, DeliveryID: deliveryID, Text: p.cut(body, maxItemText), At: at}
			if d := p.opt.Pairing.claimInterject(deliveryID); d != nil {
				item.Sender = &d.Sender
				if p.opt.Ledger != nil {
					rec := PairRecord{ItemID: id, DeliveryID: deliveryID, Text: body, Norm: NormalizeUserText(body), Sender: d.Sender}
					p.restored[id] = rec
					p.opt.Ledger.Save(rec)
				}
			} else if rec, ok := p.restored[id]; ok && rec.DeliveryID == deliveryID {
				item.Sender = &rec.Sender
			}
			p.addItem(item)
			c.own(r.UUID, id)
			rest = next
		}
	}
}

// link 把这条记录接到当前链上：接在链尾就是追加；接在链中间就是回退分叉，旁支撤回。
func (c *claudeImpl) link(p *Projection, r *claudeRecord) {
	if _, dup := c.chainPos[r.UUID]; dup {
		return
	}
	parent := ""
	if r.ParentUUID != nil {
		parent = *r.ParentUUID
	}
	if parent != "" && parent != c.tip {
		if pos, ok := c.chainPos[parent]; ok && !c.parallelResult(p, r) {
			c.truncateAfter(p, pos)
		} else if !ok && p.st.ingest != nil {
			p.st.ingest.parent = parent
		}
		// 认不得的父节点（来自没读到的旁枝）：接在链尾，不撤任何东西。
	}
	c.chain = append(c.chain, r.UUID)
	c.chainPos[r.UUID] = len(c.chain) - 1
	c.tip = r.UUID
}

// parallelResult：并行工具调用的结果记录，父节点是它自己那条 tool_use，而不是链尾。
// 链尾此时多半是兄弟调用的 tool_use 或结果；把它当回退分叉会撤掉兄弟条目（落盘样本里并行两次 close_session，后一条整条消失）。
// 只有每个 tool_result 都对得上一条仍在跑的动作才算；真回退时那些动作已被撤掉，对不上，照常截断。
func (c *claudeImpl) parallelResult(p *Projection, r *claudeRecord) bool {
	if r.Type != "user" || r.Message == nil {
		return false
	}
	blocks, ok := claudeBlocks(r.Message.Content)
	if !ok {
		return false
	}
	n := 0
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		cur := p.st.get(p.id(b.ToolUseID))
		if cur == nil || cur.State != wire.ConvActionRunning {
			return false
		}
		n++
	}
	return n > 0
}

func (c *claudeImpl) truncateAfter(p *Projection, pos int) {
	for _, uuid := range c.chain[pos+1:] {
		delete(c.chainPos, uuid)
		for _, id := range c.recItems[uuid] {
			if i := p.st.ingest; i != nil {
				if item := p.st.get(id); item != nil {
					i.hides = append(i.hides, wire.ConvSeqRange{From: item.Seq, To: item.Seq})
				}
			}
			p.retractItem(id)
		}
		delete(c.recItems, uuid)
	}
	c.chain = c.chain[:pos+1]
	c.tip = c.chain[pos]
	p.recomputeTurn()
}

type ClaudeChainRecord struct {
	UUID      string `json:"uuid"`
	Parent    string `json:"parentUuid"`
	Sidechain bool   `json:"isSidechain"`
	End       int64  `json:"-"`
}

// RememberClaudePrefix restores ancestry only. Items are rebuilt by the
// regular feed from the confirmed cursor.
func (p *Projection) RememberClaudePrefix(parent string, records []ClaudeChainRecord) (*wire.ConvSrc, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.impl.(*claudeImpl)
	if !ok || p.st.ingest == nil || len(records) == 0 {
		return nil, false
	}
	byID := make(map[string]ClaudeChainRecord, len(records))
	for _, record := range records {
		byID[record.UUID] = record
	}
	start, found := byID[parent]
	if !found {
		return nil, false
	}
	var ancestors []string
	for record := start; record.UUID != "" && len(ancestors) < len(records); record = byID[record.Parent] {
		ancestors = append(ancestors, record.UUID)
	}
	slices.Reverse(ancestors)
	for _, id := range c.chain {
		if _, wasPrefix := byID[id]; !wasPrefix {
			ancestors = append(ancestors, id)
		}
	}
	c.chain = ancestors
	clear(c.chainPos)
	for i, id := range c.chain {
		c.chainPos[id] = i
	}
	if parent == records[len(records)-1].UUID {
		return nil, true
	}
	return &wire.ConvSrc{File: p.st.ingest.cursor.File, Pos: start.End}, true
}

// beginTurn 开一轮并记在开轮的那条记录名下：回退分叉撤掉这条记录时，这一轮的标记一并撤掉。
func (c *claudeImpl) beginTurn(p *Projection, uuid string, at int64) bool {
	if p.beginTurn(uuid, at) {
		c.own(uuid, p.turnID)
		return true
	}
	return false
}

func (c *claudeImpl) own(uuid, itemID string) { c.recItems[uuid] = append(c.recItems[uuid], itemID) }

// blocks 解出 content：字符串当作一个文本块。
func claudeBlocks(raw json.RawMessage) (blocks []claudeBlock, ok bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil, false
		}
		return []claudeBlock{{Type: "text", Text: &s}}, true
	}
	if raw[0] != '[' || json.Unmarshal(raw, &blocks) != nil {
		return nil, false
	}
	return blocks, true
}

func (b claudeBlock) text() string {
	if b.Text == nil {
		return ""
	}
	return *b.Text
}

// toolResultText 取 tool_result.content 里的文字（字符串或文本块数组）。
func toolResultText(raw json.RawMessage) string {
	bl, ok := claudeBlocks(raw)
	if !ok {
		return ""
	}
	var parts []string
	for _, b := range bl {
		if b.Type == "text" {
			parts = append(parts, b.text())
		}
	}
	return strings.Join(parts, "\n")
}

func (c *claudeImpl) user(p *Projection, r *claudeRecord, at, off int64) {
	if r.QueueTranscriptOnly {
		// 只记进记录、不开新一轮的通知（续接时补写的上次未完成后台任务汇总等）：终端没有因此
		// 进入「正在工作」，投影也必须与终端一致——不开轮、不改轮次状态；它也不是用户发言，不显示。
		// 判断只看这个结构化字段，不看正文是否以 <task-notification> 开头或写了什么。
		return
	}
	if r.Message == nil {
		p.mismatch("user", "message")
		return
	}
	blocks, ok := claudeBlocks(r.Message.Content)
	if !ok {
		p.mismatch("user", "message.content")
		return
	}
	var results, texts []claudeBlock
	images := 0
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			results = append(results, b)
		case "text":
			texts = append(texts, b)
		case "image":
			images++
		}
	}
	if len(results) > 0 {
		if !r.IsCompactSummary {
			p.clearCompactingOnActivityLocked(at)
		}
		for _, b := range results {
			c.toolResult(p, r, b, at)
		}
		return
	}
	var parts []string
	for _, b := range texts {
		parts = append(parts, b.text())
	}
	text := strings.Join(parts, "\n")
	live := !p.replaying && !p.st.muted && !p.opt.Child && at >= p.opt.ReportFrom

	switch {
	case strings.HasPrefix(text, "[Request interrupted by user"):
		if !p.turnOpen && p.stopClosed != "" && p.stopClosed == p.turnID {
			p.settleOpenLocked(wire.ConvTurnInterrupted, at)
			return
		}
		p.endTurnLocked(wire.ConvTurnInterrupted, r.UUID, at, 0)
		return
	case r.IsCompactSummary:
		if live && p.opt.UserFactSink != nil {
			p.userFacts = append(p.userFacts, UserFact{Kind: UserFactCompact, AtMs: at})
		}
		id := p.id(r.UUID)
		p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindNote, At: at, NoteKind: wire.ConvNoteCompacted})
		c.own(r.UUID, id)
		return
	case claudeIsBashInput(text):
		// 用户在终端里敲的 `!命令`：命令与输出是紧挨着的两条普通用户记录，合成一条用户命令条目。命令这一条照常开轮
		// （随后智能体会自动回一轮，以 turn_duration 收尾）；输出那一条更新同一条目，不开轮、不出气泡。
		cmd, _ := parseClaudeBashInput(text)
		c.beginTurn(p, r.UUID, at)
		id := p.id(r.UUID)
		p.emitShell(id, at, off, wire.ConvShell{Command: cmd, State: wire.ConvActionRunning})
		c.own(r.UUID, id)
		return
	case claudeIsBashOutput(text):
		c.shellOutput(p, r, text, at)
		return
	case isClaudeLocalCommand(text):
		// 本地命令没有相应的助手轮次。只投影能配对到云鸢送达的命令回显。
		echo := strings.TrimSpace(text)
		if live && p.opt.UserFactSink != nil &&
			(strings.HasPrefix(echo, "<local-command-stdout>") || strings.HasPrefix(echo, "<local-command-stderr>")) {
			p.userFacts = append(p.userFacts, UserFact{Kind: UserFactLocalCommand, AtMs: at})
		}
		c.pairLocalCommand(p, r.UUID, text, at, off)
		return
	case r.IsMeta:
		// 终端里贴的图：来源路径记在紧跟着的 isMeta 记录里，补到那条用户条目上。
		if src, ok := strings.CutPrefix(text, "[Image: source: "); ok && c.lastUser != "" {
			c.attachImageSource(p, strings.TrimSuffix(strings.TrimSpace(src), "]"))
		}
		return
	}
	if live {
		if p.opt.UserFactSink != nil {
			p.userFacts = append(p.userFacts, UserFact{Kind: UserFactPrompt, AtMs: at})
		}
		if p.opt.PromptSink != nil {
			p.opt.PromptSink(r.PromptID, at)
		}
	}
	if c.beginTurn(p, r.UUID, at) {
		p.turnPrompt = r.PromptID
	}
	if r.Origin != nil && r.Origin.Kind != "" && r.Origin.Kind != "human" {
		// 任务通知等系统来源：不是用户说的话，但会让智能体开一轮新的。
		c.lastUser = ""
		return
	}
	if strings.HasPrefix(text, "<task-notification>") {
		return
	}
	c.emitUser(p, r.UUID, text, images, at, off, false)
}

// Claude 的 `!命令` 在记录里是两条用户记录：
//
//	<bash-input> 命令</bash-input>                              （命令前可能带一个空格）
//	<bash-stdout>…</bash-stdout><bash-stderr>…</bash-stderr>    （没有输出时 stdout 是 Claude 自己写的占位）
//
// 正文不转义；记录里没有退出码。
const claudeBashNoOutput = "(Bash completed with no output)"

func claudeIsBashInput(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<bash-input>")
}

func claudeIsBashOutput(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "<bash-stdout>")
}

// parseClaudeBashInput 取命令（去首尾空白）。
func parseClaudeBashInput(text string) (string, bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<bash-input>")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(strings.TrimSuffix(body, "</bash-input>")), true
}

// parseClaudeBashOutput 取标准输出与错误输出：以最后一个 `</bash-stdout><bash-stderr>` 切开（输出正文里可能有同样的字样），
// 无输出的占位记空。
func parseClaudeBashOutput(text string) (stdout, stderr string, ok bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<bash-stdout>")
	if !ok {
		return "", "", false
	}
	const sep = "</bash-stdout><bash-stderr>"
	body = strings.TrimSuffix(body, "</bash-stderr>")
	if i := strings.LastIndex(body, sep); i >= 0 {
		stdout, stderr = body[:i], body[i+len(sep):]
	} else {
		stdout = strings.TrimSuffix(body, "</bash-stdout>")
	}
	if stdout == claudeBashNoOutput {
		stdout = ""
	}
	return stdout, stderr, true
}

// shellOutput：命令的输出记录。它的父记录就是命令那一条，更新同一个条目；找不到还在跑的父命令
// （回看窗从中间开始）就建一条没有命令原文的条目，不丢输出。
func (c *claudeImpl) shellOutput(p *Projection, r *claudeRecord, text string, at int64) {
	stdout, stderr, _ := parseClaudeBashOutput(text)
	if r.ParentUUID != nil {
		id := p.id(*r.ParentUUID)
		if cur := p.st.get(id); cur != nil && cur.Shell != nil && cur.Shell.State == wire.ConvActionRunning {
			p.finishShell(id, wire.ConvActionDone, at, func(sh *wire.ConvShell) { p.fillShellOutput(sh, stdout, stderr) })
			return
		}
	}
	c.beginTurn(p, r.UUID, at)
	id := p.id(r.UUID)
	sh := wire.ConvShell{State: wire.ConvActionDone}
	p.fillShellOutput(&sh, stdout, stderr)
	p.emitShell(id, at, 0, sh)
	c.own(r.UUID, id)
}

// isClaudeLocalCommand：Claude 记录里本地命令的两种回显——命令本身与它的输出。
// 带参数展开成提示词的自定义命令，展开后的正文是另一条普通用户记录，照常开轮。
func isClaudeLocalCommand(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<local-command-stdout>") || strings.HasPrefix(text, "<local-command-stderr>")
}

func claudeCommandEchoText(text string) (string, bool) {
	nameAndRest, ok := strings.CutPrefix(strings.TrimSpace(text), "<command-name>")
	if !ok {
		return "", false
	}
	name, rest, ok := strings.Cut(nameAndRest, "</command-name>")
	name = strings.TrimSpace(name)
	if !ok || len(name) < 2 || name[0] != '/' {
		return "", false
	}
	_, argsAndRest, ok := strings.Cut(rest, "<command-args>")
	if !ok {
		return "", false
	}
	args, _, ok := strings.Cut(argsAndRest, "</command-args>")
	if !ok {
		return "", false
	}
	if args = strings.TrimSpace(args); args != "" {
		name += " " + args
	}
	return name, true
}

func (c *claudeImpl) pairLocalCommand(p *Projection, uuid, text string, at, off int64) bool {
	cmd, ok := claudeCommandEchoText(text)
	if !ok {
		return false
	}
	id := p.id(uuid)
	p.pairCommandEcho(id, cmd, at, off)
	if p.st.get(id) != nil {
		c.own(uuid, id)
	}
	return true
}

func (c *claudeImpl) attachImageSource(p *Projection, path string) {
	cur := p.st.get(c.lastUser)
	if cur == nil || cur.Source != wire.ConvSourceTerminal || path == "" {
		return
	}
	for _, att := range cur.Attachments {
		if att.Path == path {
			return
		}
	}
	it := *cur
	it.Attachments = append(append([]wire.ConvAttachment(nil), it.Attachments...), wire.ConvAttachment{Kind: "image", Path: path, Name: baseName(path), Format: wire.FileFormatOf(baseName(path))})
	p.st.put(it)
}

func baseName(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

// emitUser 放一条用户条目并记下它的来源记录。
func (c *claudeImpl) emitUser(p *Projection, uuid, text string, images int, at, off int64, queued bool) {
	id := p.id(uuid)
	p.emitUser(id, text, images, at, off, queued)
	c.own(uuid, id)
	c.lastUser = id
}

func (c *claudeImpl) queued(p *Projection, r *claudeRecord, at, off int64) {
	if r.Attachment.Origin != nil && r.Attachment.Origin.Kind != "" && r.Attachment.Origin.Kind != "human" {
		return
	}
	blocks, ok := claudeBlocks(r.Attachment.Prompt)
	if !ok {
		return // 排队记录里的 prompt 形态不是我们要的：忽略这一条，不降级
	}
	var parts []string
	images := 0
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.text())
		case "image":
			images++
		}
	}
	text := strings.Join(parts, "\n")
	if strings.HasPrefix(text, "<task-notification>") || strings.TrimSpace(text) == "" {
		return
	}
	c.beginTurn(p, r.UUID, at)
	c.emitUser(p, r.UUID, text, images, at, off, true)
}

func (c *claudeImpl) assistant(p *Projection, r *claudeRecord, at int64) {
	if r.Message == nil {
		p.mismatch("assistant", "message")
		return
	}
	blocks, ok := claudeBlocks(r.Message.Content)
	if !ok || (len(r.Message.Content) > 0 && r.Message.Content[0] == '"') {
		p.mismatch("assistant", "message.content")
		return
	}
	if r.IsAPIErrorMessage && !r.IsSidechain && r.Message.StopReason != "tool_use" && p.turnOpen {
		if cur := p.st.get(p.turnID); cur != nil {
			it := *cur
			it.EndReason = "model_error"
			p.st.put(it)
		}
		if !p.replaying && !p.st.muted && !p.opt.Child && at >= p.opt.ReportFrom && p.opt.ModelErrorSink != nil {
			message := ""
			for _, block := range blocks {
				if block.Type == "text" && block.Text != nil {
					message = *block.Text
					break
				}
			}
			p.modelErrors = append(p.modelErrors, ModelError{TurnKey: r.UUID, PromptID: p.turnPrompt, Native: r.Error, Message: message, At: at})
		}
		p.endTurnLocked(wire.ConvTurnDone, r.UUID, at, 0)
		return
	}
	if r.Message.Model == "<synthetic>" {
		return // 续接补写的占位助手消息，不显示
	}
	if p.turnID == "" {
		c.beginTurn(p, r.UUID, at)
	}
	p.markModel(r.Message.Model, r.Effort)
	for k, b := range blocks {
		bid := r.UUID + "#" + strconv.Itoa(k)
		switch b.Type {
		case "thinking":
			if b.Thinking == nil {
				p.mismatch("assistant", "thinking.thinking")
				return
			}
			id := p.id(bid)
			p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindThinking, At: at, Text: p.cut(*b.Thinking, maxItemText), Hidden: *b.Thinking == ""})
			c.own(r.UUID, id)
		case "text":
			if b.Text == nil {
				p.mismatch("assistant", "text.text")
				return
			}
			if strings.TrimSpace(*b.Text) == "" {
				continue
			}
			id := p.id(bid)
			p.addItem(wire.ConvItem{ID: id, Kind: wire.ConvKindText, At: at, Text: p.cut(*b.Text, maxItemText)})
			c.own(r.UUID, id)
		case "tool_use":
			if b.ID == "" || b.Name == "" {
				p.mismatch("assistant", "tool_use.id")
				return
			}
			c.toolUse(p, r.UUID, b, at)
		default:
			p.unknown("assistant.block:" + b.Type)
		}
	}
}

func claudeActionKind(name string) string {
	switch {
	case name == "Bash":
		return wire.ConvActionCommand
	case name == "Read":
		return wire.ConvActionRead
	case name == "Edit" || name == "MultiEdit" || name == "NotebookEdit":
		return wire.ConvActionEdit
	case name == "Write":
		return wire.ConvActionWrite
	case name == "Grep" || name == "Glob":
		return wire.ConvActionSearch
	case strings.HasPrefix(name, "mcp__"):
		return wire.ConvActionMCP
	case name == "Agent" || name == "Task":
		return wire.ConvActionAgent
	case name == "TodoWrite":
		return wire.ConvActionTodo
	case name == "WebFetch" || name == "WebSearch":
		return wire.ConvActionWeb
	}
	return wire.ConvActionOther
}

// claudeSummaryInput 是工具入参里摘要用得到的字段（记录里的 input 与执行钩子的 tool_input 同一份形状）。
type claudeSummaryInput struct {
	Command      string `json:"command"`
	Description  string `json:"description"`
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Pattern      string `json:"pattern"`
	Path         string `json:"path"`
	URL          string `json:"url"`
	Query        string `json:"query"`
}

func claudeSummary(p *Projection, name string, raw json.RawMessage) *wire.ConvActionSummary {
	var in claudeSummaryInput
	_ = json.Unmarshal(raw, &in)
	return claudeSummaryFrom(p, name, in)
}

func claudeSummaryFrom(p *Projection, name string, in claudeSummaryInput) *wire.ConvActionSummary {
	switch claudeActionKind(name) {
	case wire.ConvActionCommand:
		return &wire.ConvActionSummary{Command: p.cut(in.Command, maxCommand), Desc: p.cut(in.Description, maxCommand)}
	case wire.ConvActionRead, wire.ConvActionEdit, wire.ConvActionWrite:
		path := in.FilePath
		if path == "" {
			path = in.NotebookPath
		}
		return &wire.ConvActionSummary{Path: path}
	case wire.ConvActionSearch:
		return &wire.ConvActionSummary{Pattern: in.Pattern, Path: in.Path}
	case wire.ConvActionMCP:
		parts := strings.Split(name, "__")
		s := &wire.ConvActionSummary{Tool: parts[len(parts)-1]}
		if len(parts) > 1 {
			s.Server = parts[1]
		}
		return s
	case wire.ConvActionWeb:
		u := in.URL
		if u == "" {
			u = in.Query
		}
		return &wire.ConvActionSummary{URL: u}
	}
	return &wire.ConvActionSummary{}
}

func (c *claudeImpl) toolUse(p *Projection, uuid string, b claudeBlock, at int64) {
	if b.Name == claudeAskTool {
		c.askUse(p, uuid, b, at) // 提问不是动作行，是一张提问卡
		return
	}
	id := p.id(b.ID)
	sum := claudeSummary(p, b.Name, b.Input)
	c.toolName[b.ID] = b.Name
	c.toolPath[b.ID] = sum.Path
	awaiting := p.liveFormalAppeared(id)
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindAction, At: at, StartedAt: at, ActionKind: claudeActionKind(b.Name), Tool: b.Name, Summary: sum, State: wire.ConvActionRunning, AwaitingApproval: awaiting}
	it.Subtask = c.subtaskUse(p, b, at)
	p.addItem(it)
	p.livePermForFormal(it)
	p.trackAction(id, true)
	c.own(uuid, id)
}

// claudeAutoDenied：无人应答的危险操作确认到点后，Claude Code 自己拒绝并写进记录的结果（不是用户拒绝的）。
func claudeAutoDenied(text string) bool {
	return strings.HasPrefix(text, "Permission for this command was denied by a built-in Claude Code safety check, not by the user")
}

var claudeExitCode = regexp.MustCompile(`^Exit code (\d+)`)

func (c *claudeImpl) toolResult(p *Projection, r *claudeRecord, b claudeBlock, at int64) {
	if c.toolName[b.ToolUseID] == claudeAskTool {
		c.askResult(p, r, b, at)
		return
	}
	id := p.id(b.ToolUseID)
	cur := p.st.get(id)
	if cur == nil {
		return
	}
	it := *cur
	text := toolResultText(b.Content)
	it.EndedAt = at
	it.AwaitingApproval = false
	it.State = wire.ConvActionDone
	res := &wire.ConvActionResult{Preview: p.resultPreview(text), Bytes: int64(len(text)), IsError: b.IsError}
	cut := p.lineTextCut() // 这一行有文字被截：字节数不报、改动只标路径不给差异
	if cut {
		res.Bytes = 0
	}
	switch {
	case strings.HasPrefix(text, "The user doesn't want to proceed") || strings.HasPrefix(text, "The user doesn't want to take this action"), claudeAutoDenied(text):
		it.State = wire.ConvActionRejected
	case strings.HasPrefix(text, "[Tool call interrupted"):
		it.State = wire.ConvActionUnknown
	case b.IsError:
		it.State = wire.ConvActionFailed
		if m := claudeExitCode.FindStringSubmatch(text); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				res.ExitCode = &n
			}
		}
	}
	var tr struct {
		Interrupted bool   `json:"interrupted"`
		Type        string `json:"type"`
		IsImage     bool   `json:"isImage"`
	}
	if len(r.ToolUseResult) > 0 && r.ToolUseResult[0] == '{' {
		_ = json.Unmarshal(r.ToolUseResult, &tr)
	}
	if tr.Interrupted {
		it.State = wire.ConvActionInterrupted
	}
	it.Result = res
	c.subtaskResult(p, r, &it, at)
	if tr.Type == "image" || tr.IsImage {
		it.ActionKind = wire.ConvActionImage
		if path := c.toolPath[b.ToolUseID]; path != "" {
			it.Image = &wire.ConvImage{Path: path}
		}
	} else {
		res.Ref = p.bodyRef(text, maxPreview)
	}
	if (it.ActionKind == wire.ConvActionEdit || it.ActionKind == wire.ConvActionWrite) && it.State == wire.ConvActionDone {
		var ec editChange
		ok := false
		if !cut {
			ec, ok = claudePatch(c.toolPath[b.ToolUseID], r.ToolUseResult, b.IsError)
		}
		if ok {
			it.Changes = []wire.ConvChange{ec.Change}
			p.setPatches(id, []editChange{ec}, it.Changes)
		} else if path := c.toolPath[b.ToolUseID]; path != "" {
			// 记录里没给内容：只如实标出改了哪个文件，不给差异（diffable=false），不编造行数。
			it.Changes = []wire.ConvChange{{Path: path, Op: wire.ConvChangeModify}}
		}
	}
	if it.ActionKind == wire.ConvActionCommand && !cut {
		if changes := claudeBashChanges(r.ToolUseResult); len(changes) > 0 {
			it.Changes = make([]wire.ConvChange, 0, len(changes))
			for _, change := range changes {
				it.Changes = append(it.Changes, change.Change)
			}
			p.setPatches(id, changes, it.Changes)
		}
	}
	p.st.put(it)
	p.trackAction(id, false)
	p.resolveWaitsFor(id)
	p.liveActionDone(id)
}

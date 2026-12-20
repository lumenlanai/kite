package convproj

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"github.com/lumenlanai/kite/wire"
)

// ── 提问卡（waitKind=question）────────────────────────────────────────────────────
//
// 题面只来自智能体自己的结构化数据：Claude 的 PreToolUse(AskUserQuestion) 钩子负载或会话记录里的
// tool_use(AskUserQuestion).input，Codex 会话记录里的 request_user_input 调用。屏幕上的画面只在作答时
// 做送达校验（daemon 侧），从不给卡提供内容。
//
// 卡的终态只认记录或会话结束（I4）：记录里有结果就是已回答 / 已取消；本轮或会话结束时还没有结果是
// 「已结束」（ended）——它是推断出来的，之后记录里出现结果可以改判一次。面板从屏幕上消失、按键发完、
// 过了多少秒都不给终态。

// 题面各字段的上限（字节）。超过任何一个计数上限的整组题没法忠实地替用户填，卡留给极客模式（TerminalOnly）。
const (
	maxQuestions     = 8
	maxQOptions      = 16
	maxQHeader       = 256
	maxQText         = 6000
	maxQLabel        = 600
	maxQHint         = 1500
	maxQPreview      = 4096
	maxQPreviewLines = 40
	maxQAnswerRaw    = 6000
)

// QuestionMenuID 是提问卡的编号：q:<tool_use_id>。
func QuestionMenuID(toolUseID string) string { return "q:" + toolUseID }

// QuestionSpec 是 daemon 在钩子证明「此刻真在等人」时开卡用的内容。ToolUseID 缺省（PermissionRequest
// 不带它）时用 PendingKey 做临时编号，等记录里的 tool_use 到了再换成真编号。Questions 为空 = 正在读取题目。
type QuestionSpec struct {
	ToolUseID  string
	PendingKey string
	Questions  []wire.ConvQuestion
}

// qState 是一张提问卡在投影里记下的私有信息（不上线）。
type qState struct {
	ids       []string // Codex：每道题的 id，答案按它对
	fixed     bool     // 投影自己判定「这里答不了」（超上限 / 异步 / 解不出题面），daemon 的显示状态不能改回去
	submitted []wire.ConvAnswerPick
	via       string // 提交那一次的来源
	lastInput string // 这张卡最后一次作答输入的来源（兜底卡上智能体逐键作答的）
}

func (p *Projection) qstate(menuID string) *qState {
	if p.qs == nil {
		p.qs = map[string]*qState{}
	}
	q := p.qs[menuID]
	if q == nil {
		q = &qState{}
		p.qs[menuID] = q
	}
	return q
}

// OpenQuestion 放一张提问卡（同一个编号重复调用只补全题面）。返回有没有真的放出来：记录里还没有开着的一轮时放不出来，
// 调用方要等记录到了再来一次。
func (p *Projection) OpenQuestion(spec QuestionSpec) bool {
	p.mu.Lock()
	opened := false
	if p.impl != nil && p.degraded == nil {
		opened = p.openQuestionLocked(spec, nowMS())
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return opened
}

func questionKey(spec QuestionSpec) string {
	if spec.ToolUseID != "" {
		return spec.ToolUseID
	}
	return "pending:" + spec.PendingKey
}

func (p *Projection) openQuestionLocked(spec QuestionSpec, at int64) bool {
	if !p.turnOpen {
		return false // 没有开着的轮，就没有可等的东西
	}
	menuID := QuestionMenuID(questionKey(spec))
	if spec.ToolUseID != "" {
		p.dropPendingQuestionsLocked()
	}
	id := p.waitingID(menuID)
	qs, tooBig := p.clampQuestions(spec.Questions)
	cur := p.st.get(id)
	if cur != nil {
		if cur.State != wire.ConvWaitOpen {
			return true
		}
		it := *cur
		if len(it.Questions) == 0 && len(qs) > 0 {
			it.Questions = qs
			it.Phase = ""
			it.TerminalOnly = it.TerminalOnly || tooBig
			if tooBig {
				p.qstate(menuID).fixed = true
			}
			p.st.put(it)
		}
		return true
	}
	it := wire.ConvItem{ID: id, Kind: wire.ConvKindWaiting, State: wire.ConvWaitOpen, WaitKind: wire.ConvWaitQuestion, MenuID: menuID, At: at, Questions: qs, TerminalOnly: tooBig, Dismissible: p.opt.Vendor == VendorClaude}
	if len(qs) == 0 {
		it.Phase = wire.ConvPhaseLoading
	}
	p.addItem(it)
	p.openWaits[id] = struct{}{}
	p.qstate(menuID).fixed = tooBig
	return true
}

// dropPendingQuestionsLocked：真编号的提问到了，还没认到真编号的临时卡撤掉（题面与状态由真编号的卡接手）。
func (p *Projection) dropPendingQuestionsLocked() {
	for wid := range p.openWaits {
		cur := p.st.get(wid)
		if cur == nil || cur.WaitKind != wire.ConvWaitQuestion || !strings.HasPrefix(cur.MenuID, "q:pending:") {
			continue
		}
		delete(p.qs, cur.MenuID)
		delete(p.openWaits, wid)
		p.st.retract(wid)
	}
}

// clampQuestions 把题面收进上限；返回的第二项为真表示超了计数上限（整组题没法忠实地替用户填）。
func (p *Projection) clampQuestions(in []wire.ConvQuestion) ([]wire.ConvQuestion, bool) {
	if len(in) == 0 {
		return nil, false
	}
	tooBig := len(in) > maxQuestions
	if tooBig {
		in = in[:maxQuestions]
	}
	out := make([]wire.ConvQuestion, len(in))
	for i, q := range in {
		if len(q.Header) > maxQHeader || len(q.Text) > maxQText {
			tooBig = true
		}
		if len(q.Options) > maxQOptions {
			tooBig = true
			q.Options = q.Options[:maxQOptions]
		}
		nq := wire.ConvQuestion{Header: p.cut(q.Header, maxQHeader), Text: p.cut(q.Text, maxQText), Multi: q.Multi, Free: q.Free, Options: make([]wire.ConvQuestionOption, len(q.Options))}
		for j, o := range q.Options {
			if len(o.Label) > maxQLabel || len(o.Hint) > maxQHint {
				tooBig = true
			}
			nq.Options[j] = wire.ConvQuestionOption{Index: j, Label: p.cut(o.Label, maxQLabel), Hint: p.cut(o.Hint, maxQHint), Preview: p.cut(o.Preview, maxQPreview)}
		}
		out[i] = nq
	}
	return out, tooBig
}

// QuestionItem 取一张提问卡的当前内容（编号是 q:<tool_use_id>）。
func (p *Projection) QuestionItem(menuID string) (wire.ConvItem, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.st.get(p.waitingID(menuID))
	if cur == nil || cur.WaitKind != wire.ConvWaitQuestion {
		return wire.ConvItem{}, false
	}
	return *cur, true
}

// OpenQuestionItem prioritizes an open blocking question. Otherwise the
// oldest queued question is presented first, matching the native queue order.
func (p *Projection) OpenQuestionItem() (wire.ConvItem, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var queued *wire.ConvItem
	for _, it := range p.st.order {
		if it.Kind != wire.ConvKindWaiting || it.WaitKind != wire.ConvWaitQuestion || it.State != wire.ConvWaitOpen {
			continue
		}
		if !it.WaitQueued {
			return *it, true
		}
		if queued == nil {
			queued = it
		}
	}
	if queued != nil {
		return *queued, true
	}
	return wire.ConvItem{}, false
}

// SetQuestionView 改一张还开着的提问卡的显示状态（phase / drive / terminalOnly）。状态本身（open / answered …）
// 只有记录和轮次结束能改，这里碰不到。返回有没有改到（卡不在或已收就是没有）。
func (p *Projection) SetQuestionView(menuID, phase string, drive *wire.ConvDrive, terminalOnly bool) bool {
	p.mu.Lock()
	changed := false
	if cur := p.st.get(p.waitingID(menuID)); cur != nil && cur.WaitKind == wire.ConvWaitQuestion && cur.State == wire.ConvWaitOpen {
		it := *cur
		it.Phase, it.Drive = phase, drive
		it.TerminalOnly = terminalOnly || p.qstate(menuID).fixed
		if len(it.Questions) == 0 && it.Phase == "" {
			it.Phase = wire.ConvPhaseLoading
		}
		changed = p.st.put(it)
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return changed
}

// SetQuestionDismissible 改一张还开着的提问卡是否声明可讨论（仅在当前面板确实有 Chat 行时打开）。
func (p *Projection) SetQuestionDismissible(menuID string, dismissible bool) bool {
	p.mu.Lock()
	changed := false
	if p.opt.Vendor != VendorClaude {
		dismissible = false
	}
	if cur := p.st.get(p.waitingID(menuID)); cur != nil && cur.WaitKind == wire.ConvWaitQuestion && cur.State == wire.ConvWaitOpen {
		it := *cur
		it.Dismissible = dismissible
		changed = p.st.put(it)
	}
	out := p.takeOutLocked()
	p.mu.Unlock()
	p.deliver(out)
	return changed
}

// NoteQuestionSubmitted 记下一次被受理的提交（来源与答案）：记录到达时据此写 answeredVia，并做一致性核对。
func (p *Projection) NoteQuestionSubmitted(menuID, via string, answers []wire.ConvAnswerPick) {
	p.mu.Lock()
	q := p.qstate(menuID)
	q.via = via
	q.submitted = append([]wire.ConvAnswerPick(nil), answers...)
	p.mu.Unlock()
}

// NoteQuestionInput 记下这张卡最后一次作答输入的来源（兜底卡上智能体逐键作答是 agent，极客模式里敲的是 terminal）。
func (p *Projection) NoteQuestionInput(menuID, via string) {
	p.mu.Lock()
	p.qstate(menuID).lastInput = via
	p.mu.Unlock()
}

// resolveQuestionLocked 用记录里的结果收一张提问卡。已经是记录给的终态（answered / withdrawn）不再改；
// 推断出来的 ended 可以被改判。
func (p *Projection) resolveQuestionLocked(menuID, state, code string, answers map[string]string, order []string, at int64) {
	id := p.waitingID(menuID)
	cur := p.st.get(id)
	if cur == nil || cur.WaitKind != wire.ConvWaitQuestion {
		return
	}
	if cur.State == wire.ConvWaitAnswered || cur.State == wire.ConvWaitWithdrawn {
		return
	}
	it := *cur
	it.State, it.Answer, it.EndedAt = state, code, at
	it.Dismissible = false
	it.Phase, it.Drive = "", nil
	q := p.qs[menuID]
	if state == wire.ConvWaitAnswered {
		it.Questions = decodeAnswers(it.Questions, answers, order)
		it.AnsweredVia = p.answeredViaLocked(q, it.Questions)
	}
	p.st.put(it)
	delete(p.openWaits, id)
	delete(p.qs, menuID)
}

// answeredViaLocked 判这张卡是谁答的：有被受理的提交且记录里的答案与提交一致就是提交的来源；
// 不一致说明中途有人在终端里改过，按终端算；没有提交就看最后一次作答输入的来源。
func (p *Projection) answeredViaLocked(q *qState, qs []wire.ConvQuestion) string {
	if q == nil {
		return wire.ConvViaTerminal
	}
	if q.via != "" && q.submitted != nil {
		if submittedMatches(q.submitted, qs) {
			return q.via
		}
		return wire.ConvViaTerminal
	}
	if q.lastInput == wire.ConvViaAgent {
		return wire.ConvViaAgent
	}
	return wire.ConvViaTerminal
}

// submittedMatches：反解出来的答案与提交的一致。只有原文（Raw）的题无从比对，不算不一致。
func submittedMatches(sub []wire.ConvAnswerPick, qs []wire.ConvQuestion) bool {
	if len(sub) != len(qs) {
		return false
	}
	for i, q := range qs {
		a := q.Answer
		if a == nil || a.Raw != "" && len(a.Picks) == 0 && a.Text == "" {
			continue
		}
		if strings.TrimSpace(a.Text) != strings.TrimSpace(sub[i].Text) || !sameInts(a.Picks, sub[i].Picks) {
			return false
		}
	}
	return true
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[int]int{}
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// endQuestionLocked：本轮或会话结束时还开着的提问卡记为已结束（不是取消）。
func (p *Projection) endQuestionLocked(cur *wire.ConvItem) {
	w := *cur
	w.State, w.Dismissible = wire.ConvWaitEnded, false
	w.Phase, w.Drive = "", nil
	p.st.put(w)
}

// endQuestionByMessageLocked：这一轮结束了，但问题还可以用一条消息回答。卡保持 open，
// 标 answerBy=message；之后用户真正发消息作答时，卡按「用户自己往下说了」结案。
func (p *Projection) endQuestionByMessageLocked(cur *wire.ConvItem) {
	w := *cur
	w.AnswerBy = wire.ConvAnswerByMessage
	w.Dismissible = false
	w.Phase, w.Drive = "", nil
	p.st.put(w)
}

// ── 答案反解──────────────────────────────────────────────────────────────

// decodeAnswers 把记录里的 {题干: 答案} 反解成每题的 {picks, text}。order 是答案键在记录里的顺序（JSON 对象本身无序）。
//   - 两道题题干相同、键冲突：键数少于题数时，题干重复的那几题只给原文；
//   - 多选用 ", " 连接而选项名自己带逗号：不按逗号切，拿全部选项名做精确拼接匹配，唯一解才用，否则只给原文；
//   - 自己填的内容恰好等于某个选项名：分不清也不需要分，按选项显示。
func decodeAnswers(qs []wire.ConvQuestion, answers map[string]string, order []string) []wire.ConvQuestion {
	out := make([]wire.ConvQuestion, len(qs))
	copy(out, qs)
	if len(answers) == 0 {
		return out
	}
	count := map[string]int{}
	for _, q := range qs {
		count[q.Text]++
	}
	for i, q := range out {
		raw, ok := answers[q.Text]
		if !ok {
			continue
		}
		a := &wire.ConvQuestionAnswer{}
		if count[q.Text] > 1 && len(order) < len(qs) {
			// 键被覆盖了：不猜是哪一题的
			a.Raw = limitRaw(raw)
		} else if picks, text, ok := matchAnswer(q, raw); ok {
			a.Picks, a.Text = picks, text
		} else {
			a.Raw = limitRaw(raw)
		}
		out[i].Answer = a
	}
	return out
}

func limitRaw(s string) string {
	if len(s) > maxQAnswerRaw {
		s = s[:maxQAnswerRaw]
		for len(s) > 0 && s[len(s)-1]&0xC0 == 0x80 {
			s = s[:len(s)-1]
		}
	}
	return s
}

// matchAnswer 把一题的答案字符串对回选项。单选：等于某个选项名就是它，否则（允许自己填写时）整串是填写的内容。
// 多选：找按选项顺序排的一组选项用 ", " 连起来恰好等于答案（可再带一段自己填写的内容），唯一解才算。
func matchAnswer(q wire.ConvQuestion, raw string) (picks []int, text string, ok bool) {
	if !q.Multi {
		for _, o := range q.Options {
			if raw == o.Label {
				return []int{o.Index}, "", true
			}
		}
		// Codex 的备注记成「所选项, user_note: 文字」：所选项对得上就是选项加备注，对不上（None of the above）只取备注。
		if head, note, found := strings.Cut(raw, ", user_note: "); found && q.Free && note != "" {
			for _, o := range q.Options {
				if head == o.Label {
					return []int{o.Index}, note, true
				}
			}
			return nil, note, true
		}
		if q.Free {
			return nil, raw, true
		}
		return nil, "", false
	}
	if raw == "" {
		return nil, "", true
	}
	type sol struct {
		picks []int
		text  string
	}
	var sols []sol
	n := len(q.Options)
	if n > 16 {
		return nil, "", false
	}
	for mask := 0; mask < 1<<n && len(sols) < 2; mask++ {
		var labels []string
		var ps []int
		for j := 0; j < n; j++ {
			if mask&(1<<j) != 0 {
				labels = append(labels, q.Options[j].Label)
				ps = append(ps, j)
			}
		}
		joined := strings.Join(labels, ", ")
		switch {
		case joined == raw:
			sols = append(sols, sol{ps, ""})
		case q.Free && len(labels) > 0 && strings.HasPrefix(raw, joined+", ") && len(raw) > len(joined)+2:
			sols = append(sols, sol{ps, raw[len(joined)+2:]})
		}
	}
	if len(sols) == 1 {
		return sols[0].picks, sols[0].text, true
	}
	if len(sols) == 0 && q.Free {
		return nil, raw, true // 一个选项都没勾，只填了自己的内容
	}
	return nil, "", false
}

// orderedAnswers 读 toolUseResult.answers：{题干: 答案}，并给出键在记录里的出现顺序。
func orderedAnswers(raw json.RawMessage) (map[string]string, []string) {
	var holder struct {
		Answers json.RawMessage `json:"answers"`
	}
	if json.Unmarshal(raw, &holder) != nil || len(holder.Answers) == 0 || holder.Answers[0] != '{' {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(holder.Answers))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil
	}
	m := map[string]string{}
	var order []string
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, nil
		}
		key, _ := kt.(string)
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, nil
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			s = string(v)
		}
		if _, dup := m[key]; !dup {
			order = append(order, key)
		}
		m[key] = s
	}
	return m, order
}

// ── Claude Code ──────────────────────────────────────────────────────────────

const claudeAskTool = "AskUserQuestion"

var claudePreviewEscape = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\))`)

func claudePreviewText(raw string) string {
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	raw = claudePreviewEscape.ReplaceAllString(raw, "")
	raw = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, raw)
	lines := strings.Split(raw, "\n")
	for i := range lines {
		lines[i] = strings.TrimRightFunc(lines[i], unicode.IsSpace)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > maxQPreviewLines {
		lines = append(lines[:maxQPreviewLines], "…")
	}
	return strings.Join(lines, "\n")
}

// ClaudeAskQuestions 把 AskUserQuestion 的 tool_input 解成统一题面（钩子负载与会话记录是同一份形状）。
// 形状不对（没有 questions、缺题干或选项）返回 ok=false。
func ClaudeAskQuestions(input json.RawMessage) ([]wire.ConvQuestion, bool) {
	var in struct {
		Questions []struct {
			Question    string `json:"question"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
				Preview     string `json:"preview"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(input, &in) != nil || len(in.Questions) == 0 {
		return nil, false
	}
	out := make([]wire.ConvQuestion, 0, len(in.Questions))
	for _, q := range in.Questions {
		if strings.TrimSpace(q.Question) == "" || len(q.Options) == 0 {
			return nil, false
		}
		cq := wire.ConvQuestion{Header: q.Header, Text: q.Question, Multi: q.MultiSelect, Free: true, Options: make([]wire.ConvQuestionOption, len(q.Options))}
		for j, o := range q.Options {
			if o.Label == "" {
				return nil, false
			}
			cq.Options[j] = wire.ConvQuestionOption{Index: j, Label: o.Label, Hint: o.Description}
			if !q.MultiSelect && o.Preview != "" {
				cq.Free = false
				cq.Options[j].Preview = claudePreviewText(o.Preview)
			}
		}
		out = append(out, cq)
	}
	return out, true
}

// askUse：记录里出现 AskUserQuestion 的 tool_use。它不画成动作行，而是一张提问卡（题面以记录为准）。
func (c *claudeImpl) askUse(p *Projection, uuid string, b claudeBlock, at int64) {
	qs, ok := ClaudeAskQuestions(b.Input)
	spec := QuestionSpec{ToolUseID: b.ID, Questions: qs}
	c.toolName[b.ID] = claudeAskTool
	if !p.openQuestionLocked(spec, at) {
		return
	}
	id := p.id("wait:" + QuestionMenuID(b.ID))
	if !ok {
		// 形态认不得：卡照样放出来，只是没有题面，去极客模式里答。
		if cur := p.st.get(id); cur != nil && len(cur.Questions) == 0 && cur.State == wire.ConvWaitOpen {
			it := *cur
			it.Phase = wire.ConvPhaseLoading
			p.st.put(it)
		}
	}
	c.own(uuid, id)
}

// askResult：记录里 AskUserQuestion 的结果（只认 type=user 那一条；同一个 tool_use 的第二条结果在 resolveQuestionLocked 里被忽略）。
func (c *claudeImpl) askResult(p *Projection, r *claudeRecord, b claudeBlock, at int64) {
	menuID := QuestionMenuID(b.ToolUseID)
	text := toolResultText(b.Content)
	if strings.Contains(text, "User declined to answer questions") {
		p.resolveQuestionLocked(menuID, wire.ConvWaitWithdrawn, wire.ConvAnswerDeclined, nil, nil, at)
		return
	}
	if b.IsError {
		code := wire.ConvAnswerCancelled
		if strings.Contains(text, "wants to clarify") {
			code = wire.ConvAnswerClarify
		}
		p.resolveQuestionLocked(menuID, wire.ConvWaitWithdrawn, code, nil, nil, at)
		return
	}
	answers, order := orderedAnswers(r.ToolUseResult)
	p.resolveQuestionLocked(menuID, wire.ConvWaitAnswered, "", answers, order, at)
}

// ── Codex ────────────────────────────────────────────────────────────────────

// Codex 的提问参数形态随版本变，按版本形态解析，不写死一种：
//
//	request_user_input        {questions:[{id, header, question, options:[{label, description}]}]}   同步，Plan 模式
//	request_user_input_async  {questions:[{title, options:[string | {label, description}]}]}           异步，各题各自回复
const (
	codexAskTool      = "request_user_input"
	codexAskAsyncTool = "request_user_input_async"
)

// codexAsk 记下一次 Codex 提问调用在投影里的对应：卡编号、各题 id 与题干（答案按 id / 题序对）。
type codexAsk struct {
	menuID string
	async  bool
	ids    []string
	texts  []string
	done   map[int]string // 异步：已经回复了的题序 → 答案
}

// codexAskQuestions 解出题面。同步形态每题带 id；异步形态只有题序。解不出返回 ok=false。
func codexAskQuestions(tool, args string) (qs []wire.ConvQuestion, ids []string, ok bool) {
	var in struct {
		Questions []struct {
			ID       string          `json:"id"`
			Title    string          `json:"title"`
			Question string          `json:"question"`
			Header   string          `json:"header"`
			Options  json.RawMessage `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal([]byte(args), &in) != nil || len(in.Questions) == 0 {
		return nil, nil, false
	}
	for _, v := range in.Questions {
		text := v.Question
		if tool == codexAskAsyncTool || text == "" {
			text = v.Title
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return nil, nil, false
		}
		// 同步提问可以写文字（有选项走「备注」，无选项直接输入）。异步排队卡有选项时按选项逐题回复；
		// 没有选项的题（options 缺省、null 或空数组）只能用文字作答。
		q := wire.ConvQuestion{Header: v.Header, Text: text, Free: tool == codexAskTool}
		if len(v.Options) > 0 && string(v.Options) != "null" {
			var labels []string
			var objs []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			}
			switch {
			case json.Unmarshal(v.Options, &labels) == nil:
				for i, l := range labels {
					q.Options = append(q.Options, wire.ConvQuestionOption{Index: i, Label: l})
				}
			case json.Unmarshal(v.Options, &objs) == nil:
				for i, o := range objs {
					q.Options = append(q.Options, wire.ConvQuestionOption{Index: i, Label: o.Label, Hint: o.Description})
				}
			default:
				return nil, nil, false
			}
		}
		if len(q.Options) == 0 {
			q.Free = true
		}
		qs = append(qs, q)
		ids = append(ids, v.ID)
	}
	return qs, ids, true
}

// questionItem：Codex 的提问调用与它的输出在 response_item 里（动作只从 item_completed 出，提问不在其中）。
func (c *codexImpl) questionItem(p *Projection, payload json.RawMessage, at int64) {
	var it struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		CallID    string `json:"call_id"`
		Output    string `json:"output"`
		Role      string `json:"role"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(payload, &it) != nil {
		return
	}
	switch {
	case it.Type == "function_call" && (it.Name == codexAskTool || it.Name == codexAskAsyncTool) && it.CallID != "":
		if _, dup := c.asks[it.CallID]; dup || !p.turnOpen {
			return
		}
		qs, ids, ok := codexAskQuestions(it.Name, it.Arguments)
		menuID := QuestionMenuID(it.CallID)
		if !p.openQuestionLocked(QuestionSpec{ToolUseID: it.CallID, Questions: qs}, at) {
			return
		}
		a := &codexAsk{menuID: menuID, async: it.Name == codexAskAsyncTool, ids: ids, done: map[int]string{}}
		for _, q := range qs {
			a.texts = append(a.texts, q.Text)
		}
		c.asks[it.CallID] = a
		p.qstate(menuID).ids = ids
		if cur := p.st.get(p.waitingID(menuID)); cur != nil && cur.State == wire.ConvWaitOpen {
			w := *cur
			w.WaitQueued = a.async
			if !ok {
				w.Phase = wire.ConvPhaseLoading
			}
			p.st.put(w)
		}
	case it.Type == "function_call_output":
		a := c.asks[it.CallID]
		if a == nil || a.async {
			return
		}
		answers, order := codexAnswers(a, it.Output)
		if answers == nil {
			code := wire.ConvAnswerCancelled
			p.resolveQuestionLocked(a.menuID, wire.ConvWaitWithdrawn, code, nil, nil, at)
		} else {
			p.resolveQuestionLocked(a.menuID, wire.ConvWaitAnswered, "", answers, order, at)
		}
		delete(c.asks, it.CallID)
	case it.Type == "message" && it.Role == "user":
		for _, part := range it.Content {
			body, ok := CodexQuestionReplyBody(part.Text)
			if part.Type != "input_text" || !ok {
				continue
			}
			c.asyncReplies(p, body, at)
		}
	}
}

// codexAnswers 读同步提问的输出：{"answers":{<题 id>:{"answers":[<选中的选项名>…]}}}。取消 / 中断时输出是一句纯文字，返回 nil。
func codexAnswers(a *codexAsk, output string) (map[string]string, []string) {
	var out struct {
		Answers map[string]struct {
			Answers []string `json:"answers"`
		} `json:"answers"`
	}
	if json.Unmarshal([]byte(output), &out) != nil || out.Answers == nil {
		return nil, nil
	}
	answers := map[string]string{}
	var order []string
	for i, id := range a.ids {
		got, ok := out.Answers[id]
		if !ok || i >= len(a.texts) {
			continue
		}
		answers[a.texts[i]] = strings.Join(got.Answers, ", ")
		order = append(order, a.texts[i])
	}
	return answers, order
}

// asyncReplies：异步提问的逐题回复。questionItemId 是 ["request_user_input_async","<call_id>",<题序>]。
func (c *codexImpl) asyncReplies(p *Projection, raw string, at int64) {
	var replies []CodexQuestionReplyItem
	if json.Unmarshal([]byte(raw), &replies) != nil {
		return
	}
	for _, r := range replies {
		var parts []json.RawMessage
		if json.Unmarshal([]byte(r.QuestionItemID), &parts) != nil || len(parts) != 3 {
			continue
		}
		var callID string
		var idx int
		if json.Unmarshal(parts[1], &callID) != nil || json.Unmarshal(parts[2], &idx) != nil {
			continue
		}
		a := c.asks[callID]
		if a == nil || !a.async || idx < 0 || idx >= len(a.texts) {
			continue
		}
		a.done[idx] = r.Answer
		if len(a.done) < len(a.texts) {
			if cur := p.st.get(p.id("wait:" + a.menuID)); cur != nil && cur.State == wire.ConvWaitOpen && idx < len(cur.Questions) {
				w := *cur
				w.Questions = append([]wire.ConvQuestion(nil), cur.Questions...)
				w.Questions[idx] = decodeAnswers(w.Questions[idx:idx+1], map[string]string{w.Questions[idx].Text: r.Answer}, nil)[0]
				p.st.put(w)
			}
			continue
		}
		answers := map[string]string{}
		for i, t := range a.texts {
			answers[t] = a.done[i]
		}
		p.resolveQuestionLocked(a.menuID, wire.ConvWaitAnswered, "", answers, a.texts, at)
		delete(c.asks, callID)
	}
}

func (p *Projection) waitingID(menuID string) string {
	if strings.HasPrefix(menuID, "oc:q:") || strings.HasPrefix(menuID, "oc:p:") {
		return p.id(menuID)
	}
	return p.id("wait:" + menuID)
}

package daemon

// codex_proto_requests.go —— codex 的授权、提问与切模型走官方协议。
//
// 授权：item/commandExecution|fileChange/requestApproval、mcpServer/elicitation/request（单选表单，即工具授权）
//       → 网页「等你确认」卡，选项取自请求本身；点选 → 回包。终端同时显示同一个请求，哪边先答算哪边，
//       另一边随 serverRequest/resolved 收起。卡的终态照旧只由原生结果（动作执行 / 被拒）落定。
// 提问：item/tool/requestUserInput（同步）→ 提问卡；作答 → 回包 {answers:{<题 id>:{answers:[…]}}}，
//       形态与终端面板交出的逐字一致：选项名，写了文字再加一项 "user_note: <文字>"，只写文字时选项名是
//       "None of the above"（0.167.0 录制）。
//       异步提问（request_user_input_async）不是服务端请求：题面从会话记录来，作答是一条
//       <send_user_message_question_reply> 用户消息，用 turn/steer 并进当前一轮，与终端面板作答一致；
//       这一轮已经结束时回 native_gone，由 relay 照旧转成消息。
// 切模型：thread/settings/update{model, effort}，以 thread/settings/updated 的读回为准；终端底栏随之更新，
//       之后无论网页还是终端发起的轮都用新设置（0.161.0、0.167.0 实测）。

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

const (
	// codexApprovalMenuPrefix 是协议授权卡的编号前缀：conv:codex:<请求序号>。
	codexApprovalMenuPrefix = "conv:codex:"
	// codexOtherOption 是同步提问「以上都不是」那一项在原生答案里的名字（终端面板交出的原文）。
	codexOtherOption = "None of the above"
	codexNotePrefix  = "user_note: "
)

var errCodexRequestGone = errors.New("codex request already resolved")

type codexThreadSettings struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// syncCards 在请求到达 / 收起时让对话页重新核对授权卡与提问卡。
func (s *codexProtoSession) syncCards() {
	s.mu.Lock()
	ps := s.ps
	s.mu.Unlock()
	if ps != nil {
		ps.syncConvWaiting()
	}
}

// ── 授权 ─────────────────────────────────────────────────────────────────────

type codexApproval struct {
	menuID  string
	method  string
	prompt  string
	detail  string
	options []wire.ConvOption
	// answers 与 options 按位对应：点第 i 项回的包。
	answers []any
}

// pendingApproval 取最早到达、网页能答的那个授权请求。
func (s *codexProtoSession) pendingApproval() (codexApproval, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *codexPendingRequest
	for k := range s.requests {
		r := s.requests[k]
		if r.tool != "approval" {
			continue
		}
		if best == nil || r.seq < best.seq {
			cp := r
			best = &cp
		}
	}
	if best == nil {
		return codexApproval{}, false
	}
	a, ok := codexApprovalCard(best.method, best.params)
	if !ok {
		return codexApproval{}, false
	}
	a.menuID = codexApprovalMenuPrefix + strconv.FormatUint(best.seq, 10)
	return a, true
}

// codexApprovalCard 把一个授权请求翻成卡：选项文字与终端里显示的一致，网页按原文补释义。
func codexApprovalCard(method string, params json.RawMessage) (codexApproval, bool) {
	var p struct {
		Command        string `json:"command"`
		Reason         string `json:"reason"`
		GrantRoot      string `json:"grantRoot"`
		CommandActions []struct {
			Command string `json:"command"`
		} `json:"commandActions"`
		Decisions       []json.RawMessage `json:"availableDecisions"`
		Mode            string            `json:"mode"`
		Message         string            `json:"message"`
		RequestedSchema json.RawMessage   `json:"requestedSchema"`
	}
	if json.Unmarshal(params, &p) != nil {
		return codexApproval{}, false
	}
	a := codexApproval{method: method}
	switch method {
	case "item/commandExecution/requestApproval":
		a.detail = p.Command
		if len(p.CommandActions) == 1 && p.CommandActions[0].Command != "" {
			a.detail = p.CommandActions[0].Command // 终端显示的就是这一行
		}
		decisions := p.Decisions
		if len(decisions) == 0 {
			decisions = codexDefaultDecisions
		}
		for _, raw := range decisions {
			label, decision, ok := codexCommandDecision(raw)
			if !ok {
				continue
			}
			a.add(label, decision, map[string]any{"decision": raw})
		}
	case "item/fileChange/requestApproval":
		a.detail = firstNonEmpty(p.Reason, p.GrantRoot)
		a.add("Yes, proceed", wire.DecisionAllowOnce, map[string]any{"decision": "accept"})
		a.add("Yes, and don't ask again for these files", wire.DecisionAllowAlways, map[string]any{"decision": "acceptForSession"})
		a.add("No, continue without applying", wire.DecisionDenyOnce, map[string]any{"decision": "decline"})
		a.add("No, and tell Codex what to do differently", wire.DecisionDenyOnce, map[string]any{"decision": "cancel"})
	case "mcpServer/elicitation/request":
		field, ok := codexSingleChoiceForm(p.Mode, p.RequestedSchema)
		if !ok {
			return codexApproval{}, false // 多字段表单、网址征询：只在终端里答
		}
		a.prompt = strings.TrimSpace(firstNonEmpty(field.title, p.Message))
		if field.description != "" {
			a.prompt += "\n\n" + field.description
		}
		for i, v := range field.values {
			decision := wire.DecisionAllowOnce
			if i > 0 {
				decision = wire.DecisionAllowAlways
			}
			a.add(field.names[i], decision, map[string]any{"action": "accept", "content": map[string]any{field.key: v}})
		}
		a.add("Cancel", wire.DecisionDenyOnce, map[string]any{"action": "cancel"})
	default:
		return codexApproval{}, false
	}
	return a, len(a.options) > 0
}

var codexDefaultDecisions = []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"acceptForSession"`), json.RawMessage(`"decline"`), json.RawMessage(`"cancel"`)}

func (a *codexApproval) add(label string, decision wire.Decision, answer any) {
	a.options = append(a.options, wire.ConvOption{Index: len(a.options), Label: label, Decision: decision})
	a.answers = append(a.answers, answer)
}

// codexCommandDecision：availableDecisions 的一项 → 终端里那一行的文字与决策种类。
func codexCommandDecision(raw json.RawMessage) (string, wire.Decision, bool) {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		switch name {
		case "accept":
			return "Yes, proceed", wire.DecisionAllowOnce, true
		case "acceptForSession":
			return "Yes, and don't ask again for this command in this session", wire.DecisionAllowAlways, true
		case "decline":
			return "No, continue without running it", wire.DecisionDenyOnce, true
		case "cancel":
			return "No, and tell Codex what to do differently", wire.DecisionDenyOnce, true
		}
		return "", "", false
	}
	var obj struct {
		Exec *struct {
			Amendment []string `json:"execpolicy_amendment"`
		} `json:"acceptWithExecpolicyAmendment"`
		Network *struct {
			Amendment struct {
				Action string `json:"action"`
				Host   string `json:"host"`
			} `json:"network_policy_amendment"`
		} `json:"applyNetworkPolicyAmendment"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return "", "", false
	}
	switch {
	case obj.Exec != nil && len(obj.Exec.Amendment) > 0:
		return "Yes, and don't ask again for commands that start with `" + strings.Join(obj.Exec.Amendment, " ") + "`", wire.DecisionAllowAlways, true
	case obj.Network != nil && obj.Network.Amendment.Host != "":
		if obj.Network.Amendment.Action == "deny" {
			return "No, and always block " + obj.Network.Amendment.Host, wire.DecisionDenyAlways, true
		}
		return "Yes, and always allow " + obj.Network.Amendment.Host, wire.DecisionAllowAlways, true
	}
	return "", "", false
}

type codexChoiceField struct {
	key, title, description string
	values, names           []string
}

// codexSingleChoiceForm 认出只有一个单选字段的表单（codex 的工具授权就是这一形态）。
func codexSingleChoiceForm(mode string, schema json.RawMessage) (codexChoiceField, bool) {
	if mode != "form" {
		return codexChoiceField{}, false
	}
	var s struct {
		Properties map[string]struct {
			Type        string   `json:"type"`
			Title       string   `json:"title"`
			Description string   `json:"description"`
			Enum        []string `json:"enum"`
			EnumNames   []string `json:"enumNames"`
			OneOf       []struct {
				Const string `json:"const"`
				Title string `json:"title"`
			} `json:"oneOf"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil || len(s.Properties) != 1 {
		return codexChoiceField{}, false
	}
	for key, p := range s.Properties {
		f := codexChoiceField{key: key, title: p.Title, description: p.Description}
		switch {
		case len(p.Enum) > 0:
			f.values = p.Enum
			f.names = p.Enum
			if len(p.EnumNames) == len(p.Enum) {
				f.names = p.EnumNames
			}
		case len(p.OneOf) > 0:
			for _, o := range p.OneOf {
				f.values = append(f.values, o.Const)
				f.names = append(f.names, firstNonEmpty(o.Title, o.Const))
			}
		}
		if p.Type != "string" || len(f.values) == 0 || len(f.values) > 8 {
			return codexChoiceField{}, false
		}
		return f, true
	}
	return codexChoiceField{}, false
}

// syncCodexApprovalLocked：codex 的授权卡只由协议请求开、收，不读屏（持 convMu）。
func (s *ptySession) syncCodexApprovalLocked() {
	cs := s.codexProto.Load()
	var (
		a  codexApproval
		ok bool
	)
	if cs != nil {
		a, ok = cs.pendingApproval()
	}
	if ok && a.menuID == s.convWaitID {
		return
	}
	if s.convWaitID != "" {
		// 请求收起了（不论在哪边答的）：卡认领的动作不再算「等批准」，终态等原生结果。
		s.convProj.MenuGone(s.convWaitID)
		s.convProj.ExpireWaitGrace(s.convWaitID)
		s.convWaitClosedLocked()
	}
	if !ok {
		return
	}
	spec := convproj.WaitingSpec{Kind: wire.ConvWaitApproval, MenuID: a.menuID, Prompt: a.prompt, Detail: a.detail, Options: a.options, Risk: wire.ApprovalRiskNormal}
	// 记录里的这一轮还没读到时卡放不出来：下一次记录到达时再来（flushConvLines 投影完会补开）。
	if s.convProj.OpenWaiting(spec) {
		s.convWaitID = a.menuID
	}
}

// answerCodexApproval 把网页上的一次点选回给 codex。
func (s *ptySession) answerCodexApproval(menuID string, a menuAnswer) error {
	cs := s.codexProto.Load()
	if cs == nil {
		return menuErr(wire.MenuReasonSessionGone, "codex protocol session gone")
	}
	if a.text != "" || len(a.picks) > 0 {
		return menuErr(wire.MenuReasonTextRejected, "approval takes a choice only")
	}
	s.convMu.Lock()
	open := s.convWaitID == menuID
	s.convMu.Unlock()
	if !open {
		return menuErr(wire.MenuReasonChanged, "approval request already resolved")
	}
	seq, err := strconv.ParseUint(strings.TrimPrefix(menuID, codexApprovalMenuPrefix), 10, 64)
	if err != nil {
		return menuErr(wire.MenuReasonChanged, "invalid approval card id")
	}
	err = cs.answerRequest(func(r codexPendingRequest) bool { return r.tool == "approval" && r.seq == seq }, func(r codexPendingRequest) (any, error) {
		card, ok := codexApprovalCard(r.method, r.params)
		if !ok || a.index < 0 || a.index >= len(card.answers) {
			return nil, menuErr(wire.MenuReasonOutOfRange, "choice out of range")
		}
		return card.answers[a.index], nil
	})
	switch {
	case errors.Is(err, errCodexRequestGone):
		return menuErr(wire.MenuReasonChanged, "approval request already resolved")
	case errors.Is(err, errCodexRequestNotSent):
		return menuErr(wire.MenuReasonWriteFailed, err.Error())
	}
	return err
}

// answerRequest 找到 match 的那个待答请求，用 build 的结果回包；同一个请求只回一次。
func (s *codexProtoSession) answerRequest(match func(codexPendingRequest) bool, build func(codexPendingRequest) (any, error)) error {
	s.mu.Lock()
	key := ""
	var req codexPendingRequest
	for k, r := range s.requests {
		if match(r) {
			key, req = k, r
			break
		}
	}
	rpc := s.rpcLocked()
	if key == "" || req.answered || rpc == nil {
		s.mu.Unlock()
		return errCodexRequestGone
	}
	result, err := build(req)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	req.answered = true
	s.requests[key] = req
	s.mu.Unlock()
	if err := rpc.respond(req.id, result); err != nil {
		s.mu.Lock()
		if cur, ok := s.requests[key]; ok {
			cur.answered = false
			s.requests[key] = cur
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

// ── 提问 ─────────────────────────────────────────────────────────────────────

// codexRequestAsk 把同步提问请求的题面交给提问卡（编号与会话记录里那次调用一致：q:<itemId>）。
func codexRequestAsk(itemID string, params json.RawMessage) *convAsk {
	var p struct {
		Questions []struct {
			Header   string `json:"header"`
			Question string `json:"question"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(params, &p) != nil || len(p.Questions) == 0 {
		return nil
	}
	ask := &convAsk{ToolUseID: convBoundID(itemID)}
	for _, q := range p.Questions {
		cq := wire.ConvQuestion{Header: q.Header, Text: strings.TrimSpace(q.Question), Free: true}
		for i, o := range q.Options {
			cq.Options = append(cq.Options, wire.ConvQuestionOption{Index: i, Label: o.Label, Hint: o.Description})
		}
		ask.Questions = append(ask.Questions, cq)
	}
	return ask
}

// codexQuestionPending：这张同步提问卡对应的服务端请求还在等（网页能答）。
func (s *codexProtoSession) codexQuestionPending(menuID string) bool {
	item := strings.TrimPrefix(menuID, "q:")
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.requests {
		if r.tool == "request_user_input" && r.itemID == item && !r.answered {
			return true
		}
	}
	return false
}

// codexSyncAnswers 拼出同步提问的回包：与终端面板交出的形态一致。
func codexSyncAnswers(params json.RawMessage, qs []wire.ConvQuestion, answers []wire.ConvAnswerPick) (map[string]any, string) {
	var p struct {
		Questions []struct {
			ID string `json:"id"`
		} `json:"questions"`
	}
	if json.Unmarshal(params, &p) != nil || len(p.Questions) != len(qs) || len(answers) != len(qs) {
		return nil, wire.ConvReasonAnswersInvalid
	}
	if r := validateCodexAnswers(qs, answers); r != "" {
		return nil, r
	}
	out := map[string]any{}
	for i, a := range answers {
		var list []string
		for _, k := range a.Picks {
			list = append(list, qs[i].Options[k].Label)
		}
		note := strings.TrimSpace(normalizeMenuText(a.Text))
		if note != "" {
			if len(list) == 0 {
				list = append(list, codexOtherOption)
			}
			list = append(list, codexNotePrefix+note)
		}
		out[p.Questions[i].ID] = map[string]any{"answers": list}
	}
	return map[string]any{"answers": out}, ""
}

// validateCodexAnswers：codex 同步提问允许「选一项 + 备注」，也允许只写文字；异步提问有选项时选一项，
// 无选项时写文字。
func validateCodexAnswers(qs []wire.ConvQuestion, answers []wire.ConvAnswerPick) string {
	if len(answers) != len(qs) {
		return wire.ConvReasonAnswersInvalid
	}
	for i, a := range answers {
		q := qs[i]
		if len(a.Picks) > 1 && !q.Multi {
			return wire.MenuReasonPicksInvalid
		}
		for _, k := range a.Picks {
			if k < 0 || k >= len(q.Options) {
				return wire.MenuReasonPicksInvalid
			}
		}
		text := strings.TrimSpace(normalizeMenuText(a.Text))
		switch {
		case utf8.RuneCountInString(strings.TrimSpace(a.Text)) > menuTextMax:
			return wire.MenuReasonTextRejected
		case a.Text != "" && text == "":
			return wire.MenuReasonTextRequired
		case text != "" && !q.Free:
			return wire.MenuReasonTextRejected
		case len(a.Picks) == 0 && text == "":
			return wire.ConvReasonAnswersInvalid
		}
	}
	return ""
}

// codexAsyncReply 拼出异步提问的作答消息（与终端面板作答一致；单一来源在 convproj）。
// order[i] 是第 i 份答案对应的原题序（已经答过的题不在 qs 里）。
func codexAsyncReply(callID string, qs []wire.ConvQuestion, order []int, answers []wire.ConvAnswerPick) string {
	items := make([]convproj.CodexQuestionReplyItem, 0, len(answers))
	for i, a := range answers {
		answer := strings.TrimSpace(normalizeMenuText(a.Text))
		if answer == "" {
			var labels []string
			for _, k := range a.Picks {
				labels = append(labels, qs[i].Options[k].Label)
			}
			answer = strings.Join(labels, ", ")
		}
		items = append(items, convproj.CodexQuestionReplyItem{Answer: answer, Question: qs[i].Text, QuestionItemID: convproj.CodexQuestionItemID(callID, order[i])})
	}
	return convproj.CodexQuestionReply(items)
}

// answerCodexQuestion 把网页上的作答交给 codex：同步提问回包，异步提问并进当前一轮。返回空串表示已交出。
// 异步提问的 qs 只含还没答的题，order 是它们的原题序。
func (s *ptySession) answerCodexQuestion(item wire.ConvItem, qs []wire.ConvQuestion, order []int, answers []wire.ConvAnswerPick) string {
	cs := s.codexProto.Load()
	if cs == nil {
		return wire.ConvReasonNativeGone
	}
	callID := strings.TrimPrefix(item.MenuID, "q:")
	if !item.WaitQueued {
		err := cs.answerRequest(func(r codexPendingRequest) bool { return r.tool == "request_user_input" && r.itemID == callID }, func(r codexPendingRequest) (any, error) {
			res, reason := codexSyncAnswers(r.params, qs, answers)
			if reason != "" {
				return nil, errors.New(reason)
			}
			return res, nil
		})
		switch {
		case err == nil:
			return ""
		case errors.Is(err, errCodexRequestGone):
			return wire.ConvReasonNativeGone
		case errors.Is(err, errCodexRequestNotSent):
			return wire.MenuReasonWriteFailed
		}
		return err.Error()
	}
	if r := validateCodexAnswers(qs, answers); r != "" {
		return r
	}
	cs.mu.Lock()
	turnID, threadID, busy := cs.turnID, cs.threadID, cs.busyLocked()
	cs.mu.Unlock()
	if !busy || turnID == "" {
		return wire.ConvReasonNativeGone // 这一轮已经结束：relay 转成消息
	}
	ctx, cancel := context.WithTimeout(context.Background(), codexAppServerCallTimeout)
	defer cancel()
	input := []map[string]any{{"type": "text", "text": codexAsyncReply(callID, qs, order, answers)}}
	err := cs.call(ctx, "turn/steer", map[string]any{"threadId": threadID, "input": input, "expectedTurnId": turnID}, nil)
	var rpcErr *codexRPCError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &rpcErr):
		return wire.ConvReasonNativeGone // codex 没收（轮刚好结束）：relay 转成消息
	}
	// 没写出去，或写出去后没等到回包：不转消息（可能已经到了 codex），由用户再试；记录到了卡照常结案。
	return wire.MenuReasonWriteFailed
}

// ── 切模型 ───────────────────────────────────────────────────────────────────

// codexSwitchWait 是等 thread/settings/updated 读回的上限（测试可缩短）。
var codexSwitchWait = 5 * time.Second

// switchCodexProtoModel 用 thread/settings/update 换模型与思考深度，结论只认读回。
func (p *ProcSupervisor) switchCodexProtoModel(cmd wire.SessionSwitchModel, cs *codexProtoSession) wire.SessionSwitchResult {
	res := wire.SessionSwitchResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Outcome: wire.SwitchOutcomeNotApplied}
	cs.mu.Lock()
	threadID, seen := cs.threadID, cs.settingsCount
	cs.mu.Unlock()
	params := map[string]any{"threadId": threadID}
	if cmd.Model != "" {
		params["model"] = cmd.Model
	}
	if cmd.Effort != "" {
		params["effort"] = cmd.Effort
	}
	ctx, cancel := context.WithTimeout(p.ctx, codexAppServerCallTimeout)
	defer cancel()
	if err := cs.call(ctx, "thread/settings/update", params, nil); err != nil {
		if !errors.Is(err, errCodexRequestNotSent) && codexRPCErrorCode(err) == 0 {
			res.Outcome = wire.SwitchOutcomeUnconfirmed // 写出去了但没等到回包
		}
		return res
	}
	waitCtx, waitCancel := context.WithTimeout(p.ctx, codexSwitchWait)
	defer waitCancel()
	if !cs.waitFor(waitCtx, func() bool { return cs.settingsCount > seen }) {
		res.Outcome = wire.SwitchOutcomeUnconfirmed
		return res
	}
	cs.mu.Lock()
	got := cs.settings
	// app-server 重起后续接线程（thread/resume）时带上读回的设置，不退回启动时的模型。
	if got.Model != "" {
		cs.params.Model = got.Model
	}
	if got.Effort != "" {
		cfg := make(map[string]any, len(cs.params.Config)+1)
		for k, v := range cs.params.Config {
			cfg[k] = v
		}
		cfg["model_reasoning_effort"] = got.Effort
		cs.params.Config = cfg
	}
	cs.mu.Unlock()
	res.Model, res.Effort = got.Model, got.Effort
	switch {
	case cmd.Model != "" && got.Model != cmd.Model:
		res.Outcome = wire.SwitchOutcomeNotApplied
	case cmd.Effort != "" && got.Effort != cmd.Effort && cmd.Model == "":
		res.Outcome = wire.SwitchOutcomeNotApplied
	case cmd.Effort != "" && got.Effort != cmd.Effort:
		res.Outcome, res.ClearEffort = wire.SwitchOutcomePartial, true
	default:
		res.Outcome = wire.SwitchOutcomeApplied
	}
	return res
}

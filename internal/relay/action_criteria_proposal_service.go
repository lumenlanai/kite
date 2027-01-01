package relay

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// action_criteria_proposal_service.go —— 申请改达成条件的业务层（W4，设计 KITE-DOSSIER-USER-TODOS /）。
//
// 谁能做什么（硬规则，用户 10-12 拍板）：
//   - 申请：本行动此刻的主持会话，或用户的远程智能体凭据。成员、别的行动的主持、交接后的旧主持、网页、relay、不存在的会话、没人主持时的任何人
//     一律 not_action_host 并落审计；成员把建议写进报告交给主持。**没有任何智能体能直接改条件本身**（远程凭据也不行）。
//     凭据按账号级处理，不受机器范围约束：每次改动都要用户本人确认。
//   - 同意 / 不同意：只有用户本人（网页 REST 答复，或网页 WS review.response）。智能体、语音、委托短票一律走不到这里。
//   - 应用：用户答复恰为「同意修改」才应用；其余自由答复都视为不同意，提出方照常收到答复原文。同意时 criteria_rev 若已变（期间用户亲手改过），
//     转 stale，一条都不应用，并告诉提出方按最新的重新申请；同意时行动若已结束，按撤下落定、不改条件。
//   - 身份与行动状态在写入事务里（任务行锁内）再核对：申请检查通过之后、写入之前行动刚好交接或结束，也写不进去。
//   - 通知：主持提的申请，结论走既有待决答复通道（decision.answered / expired / withdrawn 事件 + 送进终端的提醒），不另发 action.user_update；
//     远程凭据提的申请，生效后写入方不是主持，要告诉主持（action.user_update，标明是用户的智能体、带旧 → 新）。

const (
	decisionKindCriteria = "criteria_change"

	overviewOpCriteriaPropose = "criteria.propose"
	overviewOpCriteriaAnswer  = "criteria.answer"
)

// proposalChangeIn 是申请里一条改动的入参形状（MCP 工具与测试共用）。
type proposalChangeIn struct {
	Op        string  `json:"op"`
	ID        string  `json:"id,omitempty"`
	Title     *string `json:"title,omitempty"`
	Detail    *string `json:"detail,omitempty"`
	SortOrder *int    `json:"sortOrder,omitempty"`
}

// requireProposer：谁能提申请——本行动此刻的主持会话，或用户的远程智能体凭据（账号级，行动没结束）。
// 其余一律 not_action_host 并落审计。会话的主持身份在写入事务里还会再核对一次（TaskGuard）。
func (a *App) requireProposer(ctx context.Context, owner string, actor dossierActor, taskID string) (AgentTask, error) {
	switch actor.Kind {
	case dossierActorSession:
		return a.requireActionHost(ctx, owner, actor, taskID, overviewOpCriteriaPropose)
	case dossierActorCredential:
		return a.requireWritableTask(ctx, owner, taskID)
	}
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return AgentTask{}, err
	}
	a.auditOverview(ctx, owner, actor, t.ID, overviewOpCriteriaPropose, "denied", "not_action_host", "")
	return AgentTask{}, errNotActionHost
}

// proposeCriteriaChange：主持或用户的远程智能体申请修改达成条件。落一条 pending 申请，推到用户的「等你决定」。
func (a *App) proposeCriteriaChange(ctx context.Context, owner string, actor dossierActor, taskID string, changes []proposalChangeIn, reason, key string) (CriteriaProposalCreateResult, error) {
	t, err := a.requireProposer(ctx, owner, actor, taskID)
	if err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	reason = strings.TrimSpace(reason)
	switch {
	case len(changes) == 0 || len(changes) > actionCriteriaMax:
		return CriteriaProposalCreateResult{}, criterionRejected(rejBatchSize)
	case reason == "":
		return CriteriaProposalCreateResult{}, criterionRejected(rejReasonRequired)
	case utf8.RuneCountInString(reason) > proposalReasonMax:
		return CriteriaProposalCreateResult{}, criterionRejected(rejReasonTooLong)
	case !ids.ValidIdemKey(key):
		return CriteriaProposalCreateResult{}, errInvalidArguments
	}
	texts := []string{reason}
	in := make([]ProposalChange, 0, len(changes))
	for _, ch := range changes {
		if ch.Title != nil {
			texts = append(texts, *ch.Title)
		}
		if ch.Detail != nil {
			texts = append(texts, *ch.Detail)
		}
		in = append(in, ProposalChange{Op: ch.Op, ID: strings.TrimSpace(ch.ID), Title: ch.Title, Detail: ch.Detail, SortOrder: ch.SortOrder})
	}
	if err := scanDossierText(texts...); err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	create := CriteriaProposalCreate{
		Owner: owner, TaskID: t.ID, Reason: reason, Changes: in, ByKind: actor.Kind, ByID: actor.ID, Now: time.Now(),
		Idem: &WriteKeyClaim{Key: key, Op: overviewOpCriteriaPropose, ArgsSHA: digest.JSON([]any{changes, reason})},
	}
	if actor.Kind == dossierActorSession {
		create.ProposerSession = actor.ID
		create.Guard = TaskGuard{Host: actor.ID}
		if s, ok := a.sessions.Get(actor.ID); ok {
			create.MachineID = s.MachineID
		}
	} else {
		create.ProposerCredential = actor.ID
		create.ProposerName = textx.TruncRunes(a.agentCredentialName(owner, actor.ID), 60)
		create.Guard = TaskGuard{Writable: true}
	}
	res, err := a.dossier.CreateCriteriaProposal(ctx, create)
	if err != nil {
		a.auditOverview(ctx, owner, actor, t.ID, overviewOpCriteriaPropose, "denied", a.dossierErrorCode(err), "key="+key)
		return CriteriaProposalCreateResult{}, err
	}
	if res.Replayed {
		return res, nil
	}
	a.auditOverview(ctx, owner, actor, t.ID, overviewOpCriteriaPropose, "ok", "", fmt.Sprintf("proposal=%s changes=%d key=%s", res.Proposal.ID, len(res.Proposal.Changes), key))
	_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("%s申请修改达成条件（%d 处），等你在「等你决定」里确认：%s", proposerLabel(res.Proposal), len(res.Proposal.Changes), textx.TruncRunes(reason, 120)), actor.writer(), nil)
	a.refreshOverviewRevision(ctx, t)
	a.broadcastProposal(res.Proposal)
	a.emitDecisionNotice(proposalAsDecision(a.proposalAnswerLocale(res.Proposal), res.Proposal))
	a.broadcastFleet()
	return res, nil
}

// ── 呈现 ────────────────────────────────────────────────────────────────────

// decisionCriteriaText 是改动清单里条目的一面（旧文或新文）。
type decisionCriteriaText = ext.DecisionCriteriaText

// decisionCriteriaItem 是改动清单的一行：add 只有 to；remove 只有 from；edit / reorder 两面都有（没改的字段两面相同）。
type decisionCriteriaItem = ext.DecisionCriteriaItem

// decisionCriteriaChange 是 kind=criteria_change 的待决项独有的内容。
type decisionCriteriaChange = ext.DecisionCriteriaChange

func proposalItems(p CriteriaProposal) []decisionCriteriaItem {
	out := make([]decisionCriteriaItem, 0, len(p.Changes))
	for _, ch := range p.Changes {
		item := decisionCriteriaItem{Op: ch.Op, ID: ch.ID}
		str := func(v *string, fallback string) string {
			if v != nil {
				return *v
			}
			return fallback
		}
		switch ch.Op {
		case criteriaOpAdd:
			item.To = &decisionCriteriaText{Title: str(ch.Title, ""), Detail: str(ch.Detail, ""), SortOrder: ch.SortOrder}
		case criteriaOpRemove:
			item.From = &decisionCriteriaText{Title: ch.FromTitle, Detail: ch.FromDetail, SortOrder: ch.FromSortOrder}
		default: // edit / reorder：两面都给全，没改的字段两面相同，界面直接并排比
			item.From = &decisionCriteriaText{Title: ch.FromTitle, Detail: ch.FromDetail, SortOrder: ch.FromSortOrder}
			to := &decisionCriteriaText{Title: str(ch.Title, ch.FromTitle), Detail: str(ch.Detail, ch.FromDetail), SortOrder: ch.FromSortOrder}
			if ch.SortOrder != nil {
				to.SortOrder = ch.SortOrder
			}
			item.To = to
		}
		out = append(out, item)
	}
	return out
}

// proposalDecisionOf 把一条申请呈现成网页 / WS 共用的 decisionView（kind=criteria_change）。
// 已过期但扫描器还没扫到的 pending 一律按 expired 呈现。
func (a *App) proposalDecisionOf(p CriteriaProposal) decisionView {
	status := p.effectiveStatus(time.Now())
	exp := p.ExpiresAt
	crit := &decisionCriteriaChange{ActionID: p.TaskID, CriteriaRev: p.CriteriaRevAt, Reason: p.Reason, Changes: proposalItems(p)}
	if t, ok := a.taskOf(p.TaskID); ok {
		crit.Codename = t.Codename
	}
	if p.Outcome != "" {
		crit.Outcome = p.Outcome
	}
	dv := decisionView{
		ID: p.ID, Kind: decisionKindCriteria, Status: status, Question: "修改这个会话的达成条件？", Options: relayChoiceLabels("criteria_change"),
		Context: p.Reason, SessionID: p.ProposerSession, MachineID: p.MachineID, CreatedAt: p.CreatedAt, ExpiresAt: &exp,
		Asker: decisionAsker{Kind: "session"}, Criteria: crit,
	}
	if p.ProposerCredential != "" {
		dv.Asker = decisionAsker{Kind: "agent", Name: p.ProposerName}
	}
	if s, ok := a.sessions.Get(p.ProposerSession); ok && p.ProposerSession != "" {
		s = a.withDisplayTitle(s)
		dv.SessionTitle = strings.TrimSpace(s.Title)
		dv.Goal = s.Goal
		dv.Asker.Name = attentionSessionLabel(s)
		if dv.Asker.Name == "" {
			dv.Asker.Name = dv.SessionTitle
		}
	}
	switch status {
	case decisionAnswered:
		dv.Answer, dv.AnsweredAt, dv.AnsweredBy = p.Answer, p.ResolvedAt, p.ResolvedBy
	case decisionWithdrawn:
		dv.WithdrawnBy, dv.ResolvedAt = withdrawnByView(p.ResolvedBy), p.ResolvedAt
	case decisionExpired:
		if dv.ResolvedAt = p.ResolvedAt; dv.ResolvedAt == nil {
			dv.ResolvedAt = &exp
		}
	}
	// 修改达成条件也是 relay 自拟的一张卡：网页按码出选项、点选回码。
	if set, ok := relayChoiceSetByFamily("criteria_change"); ok {
		fillChoiceView(&dv, set, status, p.Answer, dv.Options)
	}
	return dv
}

// broadcastProposal 把申请的新状态推给这个账号所有声明了 caps=decision-kinds 的在线网页（旧标签页看不懂新的 kind；重连后自行 GET 纠偏）。
func (a *App) broadcastProposal(p CriteriaProposal) {
	if a.hub == nil || p.Owner == "" {
		return
	}
	f, err := wire.NewFrame(wire.TypeDecisionUpdated, a.proposalDecisionOf(p))
	if err != nil {
		return
	}
	owner := p.Owner
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool {
		return c.decisionKinds && (c.actor == owner || isDevEscapeActor(owner))
	})
	a.announceAppEvent(owner, "decision", p.ID)
}

// proposalQuestionPrefix 是这条申请的待决项题面前缀（给用户看的卡片文字，归 Q4）。
const proposalQuestionPrefix = "修改达成条件："

// ── 处理：用户同意 / 不同意，发问方撤回，到期 ───────────────────────────────

// proposalHostNote 是给主持看的结论（也是送回主持终端的那句话的主体）。
func proposalHostNote(loc agenttext.Locale, p CriteriaProposal) string {
	switch p.Status {
	case decisionAnswered:
		switch p.Outcome {
		case proposalOutcomeApplied:
			return agenttext.T(loc, "answer.proposal.host.applied", nil)
		case proposalOutcomeStale:
			return agenttext.T(loc, "answer.proposal.host.stale", nil)
		default:
			return agenttext.T(loc, "answer.proposal.host.rejected", agenttext.P{"answer": strings.TrimSpace(p.Answer)})
		}
	case decisionExpired:
		return agenttext.T(loc, "answer.proposal.host.expired", nil)
	case decisionWithdrawn:
		return agenttext.T(loc, "answer.proposal.host.withdrawn", nil)
	}
	return ""
}

// proposalAnswerLocale 是这条申请的答复要送回哪个对话、那个对话的语言。
func (a *App) proposalAnswerLocale(p CriteriaProposal) agenttext.Locale {
	if p.ProposerSession != "" {
		return a.agentLocaleOf(p.ProposerSession)
	}
	if t, ok := a.taskOf(p.TaskID); ok && t.MainSessionID != "" {
		return a.agentLocaleOf(t.MainSessionID)
	}
	return agenttext.ZH
}

// proposalAsDecision 是申请在既有待决答复通道（事件、送回主持终端）里的投影：这些通道只认 AgentDecision。
func proposalAsDecision(loc agenttext.Locale, p CriteriaProposal) AgentDecision {
	d := AgentDecision{
		ID: p.ID, Owner: p.Owner, MachineID: p.MachineID, SessionID: p.ProposerSession, Question: proposalQuestionPrefix + textx.TruncRunes(p.Reason, 60),
		Persistent: true, Status: p.Status, Answer: proposalHostNote(loc, p), ResolvedBy: p.ResolvedBy, ResolvedVia: p.ResolvedVia,
		CreatedAt: p.CreatedAt, TaskID: p.TaskID, ResolvedAt: p.ResolvedAt,
	}
	if p.ProposerCredential != "" {
		// 远程凭据提的：没有会话可送，对方凭 get_decision 取；答复不改投给主持。
		d.AskerCredential, d.AskerName, d.TaskID = p.ProposerCredential, p.ProposerName, ""
	}
	return d
}

// proposerLabel 是档案时间线里“谁提的申请”：主持会话 → 「主持」；用户的远程智能体 → 「你的智能体「名字」」（取不到名字就不带）。
func proposerLabel(p CriteriaProposal) string {
	if p.ProposerCredential == "" {
		return "主持"
	}
	if p.ProposerName != "" {
		return "你的智能体「" + p.ProposerName + "」"
	}
	return "你的智能体"
}

// finishProposal 把一条申请迁到结束态并做完全部后续：应用改动（同意时，同一事务）、推网页、记事件、送回主持、审计。
// Changed=false 表示它早就结束了（只认第一个处理）。
func (a *App) finishProposal(ctx context.Context, owner, id, action, answer, by, via string) (CriteriaProposalResolveResult, error) {
	res, err := a.dossier.ResolveCriteriaProposal(ctx, CriteriaProposalResolve{Owner: owner, ID: id, Action: action, Answer: answer, By: by, Via: via, Now: time.Now(), RequireWritable: true})
	if err != nil || !res.Changed {
		return res, err
	}
	p := res.Proposal
	t, taskOK := a.taskOf(p.TaskID)
	if taskOK {
		a.refreshOverviewRevision(ctx, t)
		switch {
		case res.Applied != nil && res.Applied.DefChanged:
			_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("你同意了%s申请的修改，达成条件已更新（%d 处）：%s", proposerLabel(p), len(res.Applied.Changes), textx.TruncRunes(p.Reason, 120)), "user", nil)
		case p.Outcome == proposalOutcomeRejected:
			_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("你没有同意%s申请的条件修改，条件保持不变", proposerLabel(p)), "user", nil)
		case p.Outcome == proposalOutcomeStale:
			_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("%s申请的条件修改没有应用：你在这之前改过条件，需要%s按最新的重新申请", proposerLabel(p), proposerLabel(p)), "user", nil)
		}
	}
	// 远程凭据提的申请生效了：写入方不是主持，要告诉主持（标明是用户的智能体、带旧 → 新）。
	if taskOK && p.ProposerCredential != "" && res.Applied != nil && res.Applied.DefChanged {
		entries := criteriaUpdateEntries(res.Applied.Changes)
		for i := range entries {
			entries[i].Approved = true
		}
		a.notifyHostOfUserUpdate(ctx, t, dossierActor{Kind: dossierActorCredential, ID: p.ProposerCredential}, "prop:"+p.ID, entries)
	}
	a.broadcastProposal(p)
	a.broadcastFleet()
	kind := map[string]string{
		decisionAnswered: sessiontools.EventDecisionAnswered, decisionExpired: sessiontools.EventDecisionExpired,
		decisionWithdrawn: sessiontools.EventDecisionWithdrawn,
	}[p.Status]
	d := proposalAsDecision(a.proposalAnswerLocale(p), p)
	if !d.selfWithdrawn() {
		if kind != "" {
			a.emitDecisionEvent(owner, d, kind)
		}
		a.deliverDecisionToAsker(d)
	}
	detail := "by=" + by + " via=" + via
	if p.Outcome != "" {
		detail += " outcome=" + p.Outcome
	}
	if res.Applied != nil {
		detail += " " + criteriaChangesSummary(res.Applied.Changes)
	}
	a.audit.Log(AuditEntry{
		Kind: AuditTaskDossier, Actor: owner, MachineID: p.MachineID, SessionID: p.ProposerSession, Target: p.ID,
		Result: p.Status, Detail: fmt.Sprintf("op=%s task=%s %s", overviewOpCriteriaAnswer, p.TaskID, detail),
	})
	return res, nil
}

// answerCriteriaProposal：用户本人答复一条申请。答复恰为「同意修改」才应用，其余一律视为不同意。
// 调用方负责确认这是用户本人（非委托身份的网页）。
func (a *App) answerCriteriaProposal(ctx context.Context, owner, id, answer, via string) (CriteriaProposalResolveResult, error) {
	answer = normalizeProposalChoice(answer)
	if answer == "" {
		return CriteriaProposalResolveResult{}, criterionRejected(rejAnswerRequired)
	}
	action := proposalActReject
	if answer == relayChoiceLabel("criteria_change.agree") {
		action = proposalActAgree
	}
	return a.finishProposal(ctx, owner, id, action, answer, decisionByUser, via)
}

// withdrawCriteriaProposal：发问的主持（或此刻的主持）撤回自己的申请。
// by 是谁撤的：提申请的那个会话 / 凭据自己是 decisionByAsker，此刻的主持（另一个会话）是 decisionByHost。
func (a *App) withdrawCriteriaProposal(ctx context.Context, owner, id, by string) (CriteriaProposalResolveResult, error) {
	return a.finishProposal(ctx, owner, id, proposalActWithdraw, "", by, "mcp")
}

// sweepDueProposals 把到了期限仍没处理的申请落成 expired（不是拒绝，条件不动）。
func (a *App) sweepDueProposals(ctx context.Context) {
	if a.dossier == nil {
		return
	}
	due, err := a.dossier.DueCriteriaProposals(ctx, time.Now(), 200)
	if err != nil {
		a.log.Warn("relay: 查询到期的改条件申请失败", zap.Error(err))
		return
	}
	for _, p := range due {
		if _, err := a.finishProposal(ctx, p.Owner, p.ID, proposalActExpire, "", decisionByRelay, "deadline"); err != nil {
			a.log.Warn("relay: 改条件申请到期落定失败", zap.String("proposal", p.ID), zap.Error(err))
		}
	}
}

// ── 门面：REST 列表 ─────────────────────────────────────────────────────────

// listProposalDecisions 是 GET /v1/decisions 对 kind=criteria_change 的实现（按创建时间倒序）。
func (a *App) listProposalDecisions(ctx context.Context, owner string, pendingOnly bool, limit int) ([]decisionView, error) {
	list, err := a.dossier.ListCriteriaProposals(ctx, owner, pendingOnly, limit)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]decisionView, 0, len(list))
	for _, p := range list {
		if pendingOnly && p.effectiveStatus(now) != decisionPending {
			continue
		}
		out = append(out, a.proposalDecisionOf(p))
	}
	return out, nil
}

// ── 门面：MCP get / list / withdraw ─────────────────────────────────────────

// proposalVisibleTo：读取按账号级处理（同账号的智能体都能看，不受凭据的机器范围约束——申请本身要用户本人确认才生效）。
// owner 已由存储层按账号取出，这里不再收窄。
func (a *App) proposalVisibleTo(_ agentCredential, _ CriteriaProposal) bool { return true }

func (a *App) isCurrentHostOf(p CriteriaProposal, sessionID string) bool {
	t, ok := a.taskOf(p.TaskID)
	return ok && t.Owner == p.Owner && t.MainSessionID != "" && t.MainSessionID == sessionID
}

func proposalMeaning(loc agenttext.Locale, p CriteriaProposal, status string) string {
	switch status {
	case decisionPending:
		return "仍在等用户在「等你决定」里确认；条件还没有变。这不是拒绝。"
	case decisionAnswered:
		return proposalHostNote(loc, p)
	case decisionExpired:
		return "过期了，用户没处理（这不是拒绝），条件保持不变。"
	case decisionWithdrawn:
		return "已撤下，条件保持不变。"
	}
	return ""
}

func (a *App) proposalToolView(p CriteriaProposal) map[string]any {
	status := p.effectiveStatus(time.Now())
	loc := a.proposalAnswerLocale(p)
	out := map[string]any{
		"decisionId": p.ID, "kind": decisionKindCriteria, "status": status, "actionId": p.TaskID, "reason": p.Reason,
		"changes": proposalItems(p), "criteriaRev": p.CriteriaRevAt, "createdAt": p.CreatedAt, "expiresAt": p.ExpiresAt,
		"meaning": proposalMeaning(loc, p, status),
	}
	if p.Outcome != "" {
		out["outcome"] = p.Outcome
	}
	if status == decisionAnswered {
		out["answer"], out["answeredBy"], out["answeredAt"] = p.Answer, p.ResolvedBy, p.ResolvedAt
	}
	return out
}

func (a *App) proposalToolGet(ctx context.Context, c agentCredential, id string) (any, error) {
	p, found, err := a.dossier.GetCriteriaProposal(ctx, c.Owner, id)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || !a.proposalVisibleTo(c, p) {
		return nil, errors.New("not_found")
	}
	return a.proposalToolView(p), nil
}

func (a *App) proposalToolList(ctx context.Context, c agentCredential, pendingOnly bool, limit int) ([]map[string]any, error) {
	list, err := a.dossier.ListCriteriaProposals(ctx, c.Owner, pendingOnly, limit)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	now := time.Now()
	out := []map[string]any{}
	for _, p := range list {
		if pendingOnly && p.effectiveStatus(now) != decisionPending {
			continue
		}
		if a.proposalVisibleTo(c, p) {
			out = append(out, a.proposalToolView(p))
		}
	}
	return out, nil
}

// proposalToolWithdraw：只有发问的主持会话，或此刻的主持会话，能撤回；其余（含远程凭据）not_asker。
func (a *App) proposalToolWithdraw(ctx context.Context, c agentCredential, id string) (any, error) {
	p, found, err := a.dossier.GetCriteriaProposal(ctx, c.Owner, id)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || !a.proposalVisibleTo(c, p) {
		return nil, errors.New("not_found")
	}
	sid := callerSessionOf(c)
	byCredential := sid == "" && p.ProposerCredential != "" && c.ID == p.ProposerCredential
	bySession := sid != "" && ((p.ProposerSession != "" && sid == p.ProposerSession) || a.isCurrentHostOf(p, sid))
	if !byCredential && !bySession {
		return nil, errors.New("not_asker")
	}
	by := decisionByAsker
	if !byCredential && (p.ProposerSession == "" || sid != p.ProposerSession) {
		by = decisionByHost
	}
	res, err := a.withdrawCriteriaProposal(ctx, c.Owner, id, by)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	out := a.proposalToolView(res.Proposal)
	if res.Changed && res.Proposal.Status == decisionWithdrawn {
		out["result"] = "withdrawn"
	}
	return out, nil
}

// proposalNoticeText 是送回主持终端的那条输入：带来源标注；申请编号放在 Refs 里，不写进正文。
func proposalNoticeText(loc agenttext.Locale, d AgentDecision, forwarded bool) noticeText {
	headKey, prefixKey := "answer.proposal.head.answered", "answer.prefix.user"
	if forwarded {
		headKey, prefixKey = "answer.proposal.head.answered_forwarded", "answer.prefix.user_prev_host"
	}
	if d.Status != decisionAnswered {
		headKey, prefixKey = "answer.proposal.head.pending", "answer.prefix.relay"
		if forwarded {
			headKey = "answer.proposal.head.pending_forwarded"
		}
	}
	head := agenttext.T(loc, headKey, agenttext.P{"prefix": agenttext.T(loc, prefixKey, nil)})
	title := textx.TruncRunes(strings.Join(strings.Fields(strings.TrimPrefix(d.Question, proposalQuestionPrefix)), " "), 60)
	body := agenttext.T(loc, "answer.proposal.body", agenttext.P{
		"head": head, "title": title, "answer": squashBlankLines(strings.TrimSpace(d.Answer)),
	})
	return noticeText{Body: body, Refs: []wire.NoticeRef{{Kind: wire.NoticeRefDecision, ID: d.ID, Label: noticeLabel(textx.TruncRunes(title, 24))}}}
}

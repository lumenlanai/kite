package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	kitdigest "github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// action_overview_service.go —— 行动概览改版的业务层（W2，设计 KITE-DOSSIER-USER-TODOS）。
//
// 网页接口（action_overview_api.go）与 MCP 工具（W3）都只调这一层：谁能写什么、幂等、审计、运行记录、通知主持都在这里。
//
// 约束：
//   - 条件的状态 / 进度 / 进展 / 依据：只有本行动**此刻的主持会话**能写。身份只信服务端状态——
//     会话经本机 MCP 桥绑定后由 relay 核对（dossierActorOf），这里再从任务行取 MainSessionID 比对；
//     工具参数里的 actionId 只用来选行动，不用来证明身份。成员、别的行动的主持、交接后的旧主持、远程凭据、网页一律
//     not_action_host 并落审计。
//   - 条件本身（增 / 删 / 改名称口径排序）：会话里的智能体只能申请（主持），用户同意才生效（W4）；
//     用户本人在网页上、用户的远程智能体（视同本人）可以直接改，改完通知主持。
//   - 通知主持按写入方身份去重，不靠时间窗：写入方就是此刻主持会话的不通知。

// 本层的写入操作名（审计 Detail 里的 op=）。
const (
	overviewOpCriteriaStatus = "criteria.status"
	overviewOpCriteriaEdit   = "criteria.edit"
	overviewOpTodoState      = "todo.state"
	overviewOpTodoReply      = "todo.reply"
)

var errCriteriaNeedsApproval = errors.New("criteria_needs_approval")

// errCriterionDropRequiresUser：智能体不能把条件标成「已放弃」，要走 request_action_criterion_drop 请用户本人答复。
var errCriterionDropRequiresUser = errors.New("criterion_drop_requires_user")

// criteriaStatusItem 是主持更新一条条件的状态 / 进度 / 进展 / 依据。
type criteriaStatusItem struct {
	Handoff         *CriterionHandoff    `json:"handoff,omitempty"`
	ID              string               `json:"id"`
	ExpectedVersion *int                 `json:"expectedVersion"`
	State           *string              `json:"state,omitempty"`
	Progress        *int                 `json:"progress,omitempty"`
	ClearProgress   bool                 `json:"clearProgress,omitempty"`
	Note            *string              `json:"note,omitempty"`
	Evidence        *[]CriterionEvidence `json:"evidence,omitempty"`
}

// criteriaChangeResult 是一次条件写入的结果。
type criteriaChangeResult struct {
	Items       []ActionCriterion `json:"items"`
	CriteriaRev int64             `json:"criteriaRev"`
	Applied     int               `json:"applied"`
	Revision    uint64            `json:"dossierRevision"`
	Replayed    bool              `json:"replayed,omitempty"`
	Next        []string          `json:"next,omitempty"`
}

// auditOverview 落一条概览写入的审计：成功与拒绝都记，写明谁（kind:id）、哪个会话、做了什么、幂等键。
func (a *App) auditOverview(owner string, actor dossierActor, taskID, op, result, reason, detail string) {
	d := fmt.Sprintf("op=%s task=%s by=%s", op, taskID, actor.writer())
	if reason != "" {
		d += " reason=" + reason
	}
	if detail != "" {
		d += " " + detail
	}
	sid := ""
	if actor.Kind == dossierActorSession {
		sid = actor.ID
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: owner, SessionID: sid, Result: result, Detail: d})
}

// requireActionHost：只有本行动此刻的主持会话通过。其余（成员、别的行动的主持、旧主持、远程凭据、网页、没人主持）
// 一律 not_action_host 并落审计。判断只用服务端状态：任务行上的 MainSessionID 与会话登记里的归属。
func (a *App) requireActionHost(ctx context.Context, owner string, actor dossierActor, taskID, op string) (AgentTask, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return AgentTask{}, err
	}
	deny := func(reason string) (AgentTask, error) {
		a.auditOverview(owner, actor, t.ID, op, "denied", reason, "")
		return AgentTask{}, errNotActionHost
	}
	if actor.Kind != dossierActorSession {
		return deny("not_action_host")
	}
	if t.codenameState() == actionStateEnded {
		return AgentTask{}, errActionNotWritable
	}
	s, ok := a.sessions.Get(actor.ID)
	// 草稿还没有主持；没人主持（unhosted）时，任务行上记着的旧主对话也不算主持。
	if st := t.codenameState(); st != actionStateActive {
		return deny("no_host")
	}
	if !ok || !a.ownsMachine(owner, s.MachineID) || s.TaskID != t.ID || t.MainSessionID == "" || t.MainSessionID != s.ID || taskRoleOf(t, s) != taskRoleMain {
		return deny("not_action_host")
	}
	return t, nil
}

// isHostWriter：这次写入的写入方是不是本行动此刻的主持会话（通知主持时用它去重）。
func isHostWriter(t AgentTask, actor dossierActor) bool {
	return actor.Kind == dossierActorSession && actor.ID != "" && actor.ID == t.MainSessionID
}

// requireWritableTask 取行动并确认没结束。
func (a *App) requireWritableTask(ctx context.Context, owner, taskID string) (AgentTask, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return AgentTask{}, err
	}
	if t.codenameState() == actionStateEnded {
		return AgentTask{}, errActionNotWritable
	}
	return t, nil
}

// refreshOverviewRevision only refreshes the cache. Each storage mutation
// commits its cursor in the same transaction as the source fact.
func (a *App) refreshOverviewRevision(ctx context.Context, t AgentTask) uint64 {
	next, err := a.loadCodenameTask(ctx, t.Owner, t.ID)
	if err != nil {
		a.log.Warn("relay: 读取概览修订号失败", zap.String("task", t.ID), zap.Error(err))
		return t.DossierRev
	}
	return next.DossierRev
}

// ── 条件：主持更新状态与进度 ────────────────────────────────────────────────

// updateCriteriaStatus：主持批量更新条件的状态 / 进度 / 进展 / 依据。一次最多 30 条，全成或全不成；不通知主持，只审计。
func (a *App) updateCriteriaStatus(ctx context.Context, owner string, actor dossierActor, taskID string, items []criteriaStatusItem, key string) (criteriaChangeResult, error) {
	t, err := a.requireActionHost(ctx, owner, actor, taskID, overviewOpCriteriaStatus)
	if err != nil {
		return criteriaChangeResult{}, err
	}
	if len(items) == 0 || len(items) > actionCriteriaMax {
		return criteriaChangeResult{}, criterionRejected(rejBatchSize)
	}
	if !ids.ValidIdemKey(key) {
		return criteriaChangeResult{}, errInvalidArguments // 缺幂等键由统一参数校验点名
	}
	ops := make([]CriteriaOp, 0, len(items))
	for _, it := range items {
		if strings.HasPrefix(it.ID, "robin:") {
			return criteriaChangeResult{}, errors.New("criteria_owned_by_robin")
		}

		if strings.TrimSpace(it.ID) == "" {
			return criteriaChangeResult{}, criterionRejected(rejIDRequired)
		}
		if it.ExpectedVersion == nil {
			return criteriaChangeResult{}, criterionRejected(rejVersionRequired)
		}
		if it.State != nil && !validCriterionState(*it.State) {
			return criteriaChangeResult{}, criterionRejected(rejStateInvalid)
		}
		if it.State != nil && *it.State == criterionDropped {
			return criteriaChangeResult{}, errCriterionDropRequiresUser // 放弃只能由用户本人决定：发决策卡请他答复
		}
		if it.Handoff != nil {
			if it.State == nil || *it.State != criterionHandoff {
				return criteriaChangeResult{}, criterionRejected(rejHandoffNeedsState)
			}
			if err := a.validateCriterionHandoff(ctx, owner, taskID, it.Handoff); err != nil {
				return criteriaChangeResult{}, err
			}
		}
		if it.Note != nil {
			if err := scanDossierText(*it.Note); err != nil {
				return criteriaChangeResult{}, err
			}
		}
		if it.Evidence != nil {
			for _, e := range *it.Evidence {
				if err := a.validateActionFileEvidence(ctx, owner, t.ID, e.URL); err != nil {
					return criteriaChangeResult{}, evidenceRejected(err)
				}
				if err := scanDossierText(e.Label, e.URL); err != nil {
					return criteriaChangeResult{}, err
				}
			}
		}
		ops = append(ops, CriteriaOp{Handoff: it.Handoff, Op: criteriaOpStatus, ID: it.ID, ExpectedVersion: it.ExpectedVersion, State: it.State, Progress: it.Progress, ClearProgress: it.ClearProgress, Note: it.Note, Evidence: it.Evidence})
	}
	res, err := a.dossier.ApplyCriteria(ctx, CriteriaApply{
		Owner: owner, TaskID: t.ID, Ops: ops, ByKind: actor.Kind, ByID: actor.ID, Now: time.Now(),
		Idem:  &WriteKeyClaim{Key: key, Op: overviewOpCriteriaStatus, ArgsSHA: kitdigest.JSON(items)},
		Guard: TaskGuard{Host: actor.ID}, // 主持身份与行动状态在写入事务里（任务行锁内）再核对一次：交接 / 结束之后写不进去
	})
	if err != nil {
		a.auditOverview(owner, actor, t.ID, overviewOpCriteriaStatus, "denied", a.dossierErrorCode(err), "key="+key)
		return criteriaChangeResult{}, err
	}
	out := criteriaChangeResult{CriteriaRev: res.CriteriaRev, Applied: len(res.Changes), Replayed: res.Replayed, Revision: t.DossierRev}
	for _, ch := range res.Changes {
		if ch.After != nil {
			out.Items = append(out.Items, *ch.After)
		}
		if ch.After != nil && ch.After.State == criterionMet && ch.After.Note == "" && len(ch.After.Evidence) == 0 {
			out.Next = append(out.Next, fmt.Sprintf("「%s」标了已达成，但没有附依据链接或一句进展说明；补一条能让用户一眼看出凭什么算达成。", ch.After.Title))
		}
	}
	if res.Replayed {
		return out, nil
	}
	out.Revision = a.refreshOverviewRevision(ctx, t)
	a.auditOverview(owner, actor, t.ID, overviewOpCriteriaStatus, "ok", "", "key="+key+" "+criteriaChangesSummary(res.Changes))
	for _, ch := range res.Changes {
		if line := statusLogLine(ch); line != "" {
			_, _ = a.appendDossierLog(ctx, t, logKindState, line, actor.writer(), nil)
		}
	}
	return out, nil
}

func stateLabel(s string) string {
	switch s {
	case criterionPending:
		return "未开始"
	case criterionActive:
		return "进行中"
	case criterionMet:
		return "已达成"
	case criterionDeferred:
		return "顺延"
	case criterionHandoff:
		return "已转交"
	case criterionDropped:
		return "已放弃"
	}
	return s
}

// statusLogLine 是给人看的运行记录：「主持把「…」标为已达成」。进度与进展有变化也记一句。
func statusLogLine(ch CriteriaChange) string {
	if ch.After == nil || ch.Before == nil {
		return ""
	}
	b, af := ch.Before, ch.After
	switch {
	case b.State != af.State:
		return fmt.Sprintf("主持把「%s」标为%s", af.Title, stateLabel(af.State))
	case af.Progress != nil && (b.Progress == nil || *b.Progress != *af.Progress):
		return fmt.Sprintf("主持把「%s」的进度更新为 %d%%", af.Title, *af.Progress)
	case b.Note != af.Note && af.Note != "":
		return fmt.Sprintf("主持更新了「%s」的进展：%s", af.Title, af.Note)
	}
	return ""
}

// criteriaChangesSummary 是审计里的改动摘要（旧值 → 新值；内容已过密钥扫描，这里再截断）。
func criteriaChangesSummary(changes []CriteriaChange) string {
	parts := make([]string, 0, len(changes))
	for _, ch := range changes {
		switch {
		case ch.Before == nil && ch.After != nil:
			parts = append(parts, fmt.Sprintf("add:%s title=%q", ch.After.ID, textx.TruncRunes(ch.After.Title, 40)))
		case ch.After == nil && ch.Before != nil:
			parts = append(parts, fmt.Sprintf("remove:%s title=%q", ch.Before.ID, textx.TruncRunes(ch.Before.Title, 40)))
		case ch.Before != nil && ch.After != nil:
			b, af := ch.Before, ch.After
			var d []string
			if b.Title != af.Title {
				d = append(d, fmt.Sprintf("title %q->%q", textx.TruncRunes(b.Title, 30), textx.TruncRunes(af.Title, 30)))
			}
			if b.Detail != af.Detail {
				d = append(d, "detail")
			}
			if b.SortOrder != af.SortOrder {
				d = append(d, fmt.Sprintf("sort %d->%d", b.SortOrder, af.SortOrder))
			}
			if b.State != af.State {
				d = append(d, fmt.Sprintf("state %s->%s", b.State, af.State))
			}
			if !equalIntPtr(b.Progress, af.Progress) {
				d = append(d, fmt.Sprintf("progress %s->%s", fmtIntPtr(b.Progress), fmtIntPtr(af.Progress)))
			}
			if b.Note != af.Note {
				d = append(d, "note")
			}
			if len(b.Evidence) != len(af.Evidence) {
				d = append(d, "evidence")
			}
			parts = append(parts, fmt.Sprintf("%s:%s v%d->v%d", ch.Op, af.ID, b.Version, af.Version)+" ["+strings.Join(d, ",")+"]")
		}
	}
	return strings.Join(parts, "; ")
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func fmtIntPtr(p *int) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *p)
}

// ── 条件：用户本人直接改条件本身 ────────────────────────────────────────────

// userEditCriteria：用户本人在网页上增 / 删 / 改条件的名称、口径、排序。
// 会话里的智能体和用户的远程智能体一律不行：都走申请（用户在「等你决定」里同意才生效），成员把建议写进报告。改完通知主持（带旧 → 新）。
// edit / remove 必须带 expectedVersion（单条 CAS），不带就拒（复审 R2）。
func (a *App) userEditCriteria(ctx context.Context, owner string, actor dossierActor, taskID string, ops []CriteriaOp, key string) (criteriaChangeResult, error) {
	t, err := a.requireWritableTask(ctx, owner, taskID)
	if err != nil {
		return criteriaChangeResult{}, err
	}
	// 只有用户本人（网页）能直接改条件本身；会话里的智能体和用户的远程智能体都只能申请（用户 10-12 拍板），由用户同意才生效。
	if actor.Kind != dossierActorUser {
		a.auditOverview(owner, actor, t.ID, overviewOpCriteriaEdit, "denied", "criteria_needs_approval", "")
		return criteriaChangeResult{}, errCriteriaNeedsApproval
	}
	if len(ops) == 0 || len(ops) > actionCriteriaMax {
		return criteriaChangeResult{}, criterionRejected(rejBatchSize)
	}
	if !ids.ValidIdemKey(key) {
		return criteriaChangeResult{}, errInvalidArguments
	}
	digest := make([]any, 0, len(ops))
	for _, op := range ops {
		if op.Op != criteriaOpAdd && op.Op != criteriaOpEdit && op.Op != criteriaOpRemove {
			return criteriaChangeResult{}, criterionRejected(rejOpInvalid)
		}
		if (op.Op == criteriaOpEdit || op.Op == criteriaOpRemove) && (op.ExpectedVersion == nil || *op.ExpectedVersion <= 0) {
			return criteriaChangeResult{}, criterionRejected(rejVersionRequired)
		}
		var texts []string
		if op.Title != nil {
			texts = append(texts, *op.Title)
		}
		if op.Detail != nil {
			texts = append(texts, *op.Detail)
		}
		if err := scanDossierText(texts...); err != nil {
			return criteriaChangeResult{}, err
		}
		digest = append(digest, op)
	}
	res, err := a.dossier.ApplyCriteria(ctx, CriteriaApply{
		Owner: owner, TaskID: t.ID, Ops: ops, ByKind: actor.Kind, ByID: actor.ID, Now: time.Now(),
		Idem:  &WriteKeyClaim{Key: key, Op: overviewOpCriteriaEdit, ArgsSHA: kitdigest.JSON(digest)},
		Guard: TaskGuard{Writable: true},
	})
	if err != nil {
		a.auditOverview(owner, actor, t.ID, overviewOpCriteriaEdit, "denied", a.dossierErrorCode(err), "key="+key)
		return criteriaChangeResult{}, err
	}
	out := criteriaChangeResult{CriteriaRev: res.CriteriaRev, Applied: len(res.Changes), Replayed: res.Replayed, Revision: t.DossierRev}
	for _, ch := range res.Changes {
		if ch.After != nil {
			out.Items = append(out.Items, *ch.After)
		}
	}
	if res.Replayed {
		return out, nil
	}
	out.Revision = a.refreshOverviewRevision(ctx, t)
	a.auditOverview(owner, actor, t.ID, overviewOpCriteriaEdit, "ok", "", "key="+key+" "+criteriaChangesSummary(res.Changes))
	entries := criteriaUpdateEntries(res.Changes)
	for _, ch := range res.Changes {
		switch {
		case ch.Before == nil && ch.After != nil:
			_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("你添加了达成条件：%s", ch.After.Title), actor.writer(), nil)
		case ch.After == nil && ch.Before != nil:
			_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("你删掉了达成条件：%s", ch.Before.Title), actor.writer(), nil)
		case ch.Before.Title != ch.After.Title || ch.Before.Detail != ch.After.Detail:
			_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("你改了达成条件：%s", ch.After.Title), actor.writer(), nil)
		}
	}
	a.notifyHostOfUserUpdate(ctx, t, actor, key, entries)
	return out, nil
}

// criteriaUpdateEntries 把一批已应用的条件改动整理成送给主持的动静（旧 → 新）；只调了排序的不打扰主持。
func criteriaUpdateEntries(changes []CriteriaChange) []userUpdateEntry {
	entries := make([]userUpdateEntry, 0, len(changes))
	for _, ch := range changes {
		switch {
		case ch.Before == nil && ch.After != nil:
			entries = append(entries, userUpdateEntry{Type: updateCriteriaAdd, CriterionID: ch.After.ID, To: ch.After.Title})
		case ch.After == nil && ch.Before != nil:
			entries = append(entries, userUpdateEntry{Type: updateCriteriaRemove, CriterionID: ch.Before.ID, From: ch.Before.Title})
		case ch.Before.Title != ch.After.Title || ch.Before.Detail != ch.After.Detail:
			e := userUpdateEntry{Type: updateCriteriaEdit, CriterionID: ch.After.ID, From: ch.Before.Title, To: ch.After.Title}
			if ch.Before.Title == ch.After.Title {
				e.From, e.To = "（口径）"+textx.TruncRunes(ch.Before.Detail, 80), "（口径）"+textx.TruncRunes(ch.After.Detail, 80)
				e.Text = ch.After.Title
			}
			entries = append(entries, e)
		}
	}
	return entries
}

// ── 待办：勾掉 / 重新打开、回复 ─────────────────────────────────────────────

// setTodoState：把一条待办标成完成或重新打开。用户本人（网页）、用户的远程凭据替用户、本行动此刻的主持会话可以；
// 用户与凭据只能动 who=user 的条目。写入方不是主持时通知主持（带条目原文）。
func (a *App) setTodoState(ctx context.Context, owner string, actor dossierActor, taskID string, todoID int64, state string, expectedVersion int, key string) (TodoStateResult, error) {
	if (state != "done" && state != "open") || expectedVersion <= 0 || !ids.ValidIdemKey(key) {
		return TodoStateResult{}, errInvalidArguments
	}
	var t AgentTask
	var err error
	requireWho := "user"
	switch actor.Kind {
	case dossierActorUser, dossierActorCredential:
		t, err = a.requireWritableTask(ctx, owner, taskID)
	case dossierActorSession:
		t, err = a.requireActionHost(ctx, owner, actor, taskID, overviewOpTodoState)
		requireWho = ""
	default:
		t, err = a.loadCodenameTask(ctx, owner, taskID)
		if err == nil {
			a.auditOverview(owner, actor, t.ID, overviewOpTodoState, "denied", "not_allowed", "")
			err = errActionNotWritable
		}
	}
	if err != nil {
		return TodoStateResult{}, err
	}
	guard := TaskGuard{Writable: true}
	if actor.Kind == dossierActorSession {
		guard = TaskGuard{Host: actor.ID}
	}
	res, err := a.dossier.SetTodoState(ctx, TodoStateChange{
		Guard: guard,
		Owner: owner, TaskID: t.ID, TodoID: todoID, ExpectedVersion: expectedVersion, State: state, RequireWho: requireWho, By: actor.writer(), Now: time.Now(),
		Idem: &WriteKeyClaim{Key: key, Op: overviewOpTodoState, ArgsSHA: kitdigest.JSON([]any{todoID, state, expectedVersion})},
	})
	if err != nil {
		a.auditOverview(owner, actor, t.ID, overviewOpTodoState, "denied", a.dossierErrorCode(err), fmt.Sprintf("todo=%d key=%s", todoID, key))
		return TodoStateResult{}, err
	}
	if res.Replayed || !res.Changed {
		return res, nil
	}
	a.refreshOverviewRevision(ctx, t)
	a.auditOverview(owner, actor, t.ID, overviewOpTodoState, "ok", "", fmt.Sprintf("todo=%d state %s->%s key=%s", todoID, res.Before.State, res.Todo.State, key))
	who := "你"
	if actor.Kind == dossierActorCredential {
		who = "你的智能体替你"
	} else if actor.Kind == dossierActorSession {
		who = "主持"
	}
	typ, verb := updateTodoDone, "标了完成"
	if state == "open" {
		typ, verb = updateTodoReopen, "重新打开了"
	}
	_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("%s%s：%s", who, verb, textx.TruncRunes(res.Todo.Body, 120)), actor.writer(), nil)
	a.notifyHostOfUserUpdate(ctx, t, actor, key, []userUpdateEntry{{Type: typ, TodoID: todoID, Text: textx.TruncRunes(res.Todo.Body, 200)}})
	return res, nil
}

// replyTodo：用户（或替用户的凭据）回复主持一句话。会话里的智能体不能回复：主持没必要回自己的待办（not_for_host），成员不是主持（not_action_host）。
func (a *App) replyTodo(ctx context.Context, owner string, actor dossierActor, taskID string, todoID int64, text, key string) (TodoReplyResult, error) {
	var t AgentTask
	var err error
	switch actor.Kind {
	case dossierActorUser, dossierActorCredential:
		t, err = a.requireWritableTask(ctx, owner, taskID)
	case dossierActorSession:
		t, err = a.loadCodenameTask(ctx, owner, taskID)
		if err == nil {
			if isHostWriter(t, actor) {
				err = errNotForHost
			} else {
				a.auditOverview(owner, actor, t.ID, overviewOpTodoReply, "denied", "not_action_host", "")
				err = errNotActionHost
			}
		}
	default:
		t, err = a.loadCodenameTask(ctx, owner, taskID)
		if err == nil {
			err = errActionNotWritable
		}
	}
	if err != nil {
		return TodoReplyResult{}, err
	}
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > todoReplyMaxRunes || !ids.ValidIdemKey(key) {
		return TodoReplyResult{}, errInvalidArguments
	}
	if err := scanDossierText(text); err != nil {
		return TodoReplyResult{}, err
	}
	res, err := a.dossier.AddTodoReply(ctx, TodoReplyAdd{
		Guard: TaskGuard{Writable: true},
		Owner: owner, TaskID: t.ID, TodoID: todoID, Text: text, ByKind: actor.Kind, ByID: actor.ID, RequireWho: "user", Now: time.Now(),
		Idem: &WriteKeyClaim{Key: key, Op: overviewOpTodoReply, ArgsSHA: kitdigest.JSON([]any{todoID, text})},
	})
	if err != nil {
		a.auditOverview(owner, actor, t.ID, overviewOpTodoReply, "denied", a.dossierErrorCode(err), fmt.Sprintf("todo=%d key=%s", todoID, key))
		return TodoReplyResult{}, err
	}
	if res.Replayed {
		return res, nil
	}
	a.refreshOverviewRevision(ctx, t)
	a.auditOverview(owner, actor, t.ID, overviewOpTodoReply, "ok", "", fmt.Sprintf("todo=%d reply=%d key=%s", todoID, res.Reply.ID, key))
	who := "你"
	if actor.Kind == dossierActorCredential {
		who = "你的智能体替你"
	}
	_, _ = a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("%s回复「%s」：%s", who, textx.TruncRunes(res.Todo.Body, 60), textx.TruncRunes(text, 200)), actor.writer(), nil)
	a.notifyHostOfUserUpdate(ctx, t, actor, key, []userUpdateEntry{{Type: updateReply, TodoID: todoID, ReplyID: res.Reply.ID, Text: textx.TruncRunes(res.Todo.Body, 200), Reply: text}})
	return res, nil
}

// ── 通知主持 ────────────────────────────────────────────────────────────────

// 用户动静的种类。
const (
	updateTodoDone       = "todo_done"
	updateTodoReopen     = "todo_reopen"
	updateReply          = "reply"
	updateCriteriaAdd    = "criteria_add"
	updateCriteriaEdit   = "criteria_edit"
	updateCriteriaRemove = "criteria_remove"
)

// userUpdateEntry 是送给主持的一条动静。
type userUpdateEntry struct {
	Type        string `json:"type"`
	TodoID      int64  `json:"todoId,omitempty"`
	ReplyID     int64  `json:"replyId,omitempty"`
	CriterionID string `json:"criterionId,omitempty"`
	Text        string `json:"text,omitempty"`  // 待办原文 / 条件名称
	Reply       string `json:"reply,omitempty"` // 回复内容
	// Approved：这条条件改动是远程智能体的申请经用户同意后生效的（不是用户亲手改）。
	Approved bool   `json:"approved,omitempty"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
}

// notifyHostOfUserUpdate：写入方不是本行动此刻的主持会话时，把动静记成 action.user_update 事件并入主持的送达队列
// （复用成员动静的合并去抖、忙 / 有草稿时退避、送达回执）。主持自己的写入不回推。失败只记日志：写入已经成功，事件日志与续接包里仍查得到。
func (a *App) notifyHostOfUserUpdate(ctx context.Context, t AgentTask, writer dossierActor, key string, entries []userUpdateEntry) {
	if len(entries) == 0 || isHostWriter(t, writer) || a.agentEvents == nil {
		return
	}
	by := "user"
	if writer.Kind == dossierActorCredential {
		by = "agent_for_user"
	}
	detail := map[string]any{"taskId": t.ID, "codename": t.Codename, "by": by, "entries": entries}
	detail["sourceEventId"] = "upd:" + t.ID + ":" + key
	class, severity := sessiontools.ClassifyEvent(sessiontools.EventActionUserUpdate, detail)
	detail["v"], detail["class"], detail["severity"] = sessiontools.EventVersion, class, severity
	payload, err := json.Marshal(detail)
	if err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ev, ok, err := a.agentEvents.AppendAgentEvent(cctx, AgentEvent{Owner: t.Owner, Kind: sessiontools.EventActionUserUpdate, Payload: payload}, "upd:"+t.ID+":"+key)
	if err != nil {
		a.log.Warn("relay: 记录用户动静事件失败", zap.String("task", t.ID), zap.Error(err))
		return
	}
	if !ok {
		return // 同一个幂等键已经记过：不重复通知
	}
	a.agentEventWaiters.notify(t.Owner)
	row := memberNoticeRow{Owner: t.Owner, Recipient: a.updateRecipient(t), Member: updateMemberKey(t.ID, ev.Cursor), Event: ev}
	if err := a.upsertMemberNotice(cctx, row); err != nil {
		a.log.Warn("relay: 用户动静入送达队列失败", zap.String("task", t.ID), zap.Error(err))
	}
}

// updateMemberKey / parseUpdateMember：用户动静在送达队列里的「成员」位置不是会话，而是 upd:<行动号>:<事件游标>，每条事件各占一行，
// 3 秒内的多条在送达时并成一条消息。
func updateMemberKey(taskID string, cursor uint64) string {
	return fmt.Sprintf("upd:%s:%d", taskID, cursor)
}

func parseUpdateMember(member string) (taskID string, ok bool) {
	rest, found := strings.CutPrefix(member, "upd:")
	if !found {
		return "", false
	}
	taskID, _, found = strings.Cut(rest, ":")
	return taskID, found && taskID != ""
}

// updateRecipient：用户动静该送给谁——主持在线送主持，否则挂在行动名下等新主持（与成员提醒同一口径）。
func (a *App) updateRecipient(t AgentTask) string {
	if t.MainSessionID == "" {
		return holdRecipient(t.ID)
	}
	if _, live := a.mainLive(t); !live {
		return holdRecipient(t.ID)
	}
	return t.MainSessionID
}

// updateNoticeText 是送进主持终端的用户动静。标明经云鸢转达；正文只写发生了什么，
// 会话编号放在 Refs 里（待办和最新全貌经 get_notice_refs 给出的读法去取）。
func updateNoticeText(loc agenttext.Locale, rows []memberNoticeRow) noticeText {
	var todoLines, critLines []string
	codename, taskID := "", ""
	viaAgent, viaApproval := false, false
	for _, row := range rows {
		var d struct {
			Codename string            `json:"codename"`
			By       string            `json:"by"`
			Entries  []userUpdateEntry `json:"entries"`
		}
		_ = json.Unmarshal(row.Event.Payload, &d)
		if codename == "" {
			codename = textx.SanitizeForNotify(d.Codename, 40)
		}
		if taskID == "" {
			taskID, _ = parseUpdateMember(row.Member)
		}
		viaAgent = viaAgent || d.By == "agent_for_user"
		for _, e := range d.Entries {
			text, reply := textx.SanitizeForNotify(e.Text, 160), textx.SanitizeForNotify(e.Reply, 400)
			viaApproval = viaApproval || e.Approved
			switch e.Type {
			case updateTodoDone:
				todoLines = append(todoLines, agenttext.T(loc, "notice.update.todo_done", agenttext.P{"text": text}))
			case updateTodoReopen:
				todoLines = append(todoLines, agenttext.T(loc, "notice.update.todo_reopen", agenttext.P{"text": text}))
			case updateReply:
				todoLines = append(todoLines, agenttext.T(loc, "notice.update.reply", agenttext.P{"text": text, "reply": reply}))
			case updateCriteriaAdd:
				critLines = append(critLines, agenttext.T(loc, "notice.update.criteria_add", agenttext.P{"title": textx.SanitizeForNotify(e.To, 160)}))
			case updateCriteriaRemove:
				critLines = append(critLines, agenttext.T(loc, "notice.update.criteria_remove", agenttext.P{"title": textx.SanitizeForNotify(e.From, 160)}))
			case updateCriteriaEdit:
				critLines = append(critLines, agenttext.T(loc, "notice.update.criteria_edit", agenttext.P{"from": textx.SanitizeForNotify(e.From, 160), "to": textx.SanitizeForNotify(e.To, 160)}))
			}
		}
	}
	who := agenttext.T(loc, "notice.update.who.user", nil)
	if viaAgent {
		who = agenttext.T(loc, "notice.update.who.agent", nil)
	}
	critWho := who
	if viaApproval {
		critWho = agenttext.T(loc, "notice.update.who.agent_approved", nil)
	}
	// 每块自己带转达开头；第一块之后的开头留空（用户动静和成员动静之间只隔一个换行）。
	head := agenttext.T(loc, "notice.prefix.relayed", nil)
	block := func(text string) string {
		if head == "" {
			return text
		}
		out := agenttext.T(loc, "notice.update.block", agenttext.P{"prefix": head, "text": text})
		head = ""
		return out
	}
	var lines []string
	if len(todoLines) > 0 {
		lines = append(lines, block(agenttext.T(loc, "notice.update.todos_head", agenttext.P{"who": who, "codename": codename})))
		lines = append(lines, todoLines...)
	}
	if len(critLines) > 0 {
		lines = append(lines, block(agenttext.T(loc, "notice.update.criteria_head", agenttext.P{"who": critWho, "codename": codename})))
		lines = append(lines, critLines...)
	}
	lines = append(lines, block(agenttext.T(loc, "notice.update.tail", nil)))
	out := noticeText{Body: strings.Join(lines, "\n")}
	if taskID != "" {
		out.Refs = []wire.NoticeRef{{Kind: wire.NoticeRefAction, ID: taskID, Label: noticeLabel(codename)}}
	}
	return out
}

// classifyUpdateRow 决定一条用户动静行在这一轮送达里怎么办：
//
//	"done" 已处理（改投 / 丢弃 / 落定），"wait" 先不动，"held" 挂在行动名下等新主持，"group" 此刻可送进主持终端。
func (a *App) classifyUpdateRow(ctx context.Context, row memberNoticeRow) (string, error) {
	taskID, _ := parseUpdateMember(row.Member)
	t, ok := a.taskOf(taskID)
	if !ok || !t.hasCodename() || t.Owner != row.Owner || t.codenameState() == actionStateEnded || t.DeletedAt != nil {
		return "done", a.memberNoticeDrop(ctx, row, "task_gone")
	}
	recipient := a.updateRecipient(t)
	if recipient != row.Recipient {
		next := row
		next.Recipient = recipient
		if isHoldRecipient(row.Recipient) && !isHoldRecipient(recipient) {
			next.Event.CreatedAt = time.Now().UTC() // 过期以改投这一刻起算
		}
		if err := a.upsertMemberNotice(ctx, next); err != nil {
			return "done", err
		}
		return "done", a.markMemberNotice(ctx, row, "superseded")
	}
	maxAge := memberNoticeMaxAge
	if isHoldRecipient(row.Recipient) {
		maxAge = heldNoticeMaxAge
	}
	if !row.Event.CreatedAt.IsZero() && time.Since(row.Event.CreatedAt) > maxAge {
		return "done", a.memberNoticeDrop(ctx, row, "expired")
	}
	// 不看「成员动静」的类型开关：那是主持挑选要不要收成员的动静，用户自己在概览里做的事一律要让主持知道。
	if a.agentEventWaiters.coversMember(row.Owner, row.Recipient, row.Member, row.Event) {
		return "wait", nil // 主持正在 wait_events 里等：事件交给等待方
	}
	if !row.Event.CreatedAt.IsZero() && time.Since(row.Event.CreatedAt) < memberNoticeDebounce {
		return "wait", nil // 合并去抖：3 秒内的多条并成一条
	}
	if isHoldRecipient(recipient) {
		return "held", nil
	}
	if target, ok := a.sessions.Get(recipient); ok && reconcileAbsentRecoverable(target, a.sessions.now()) {
		return "wait", nil
	}
	if target, ok := a.sessions.Get(recipient); !ok || !target.Running || !a.hub.DaemonOnline(target.MachineID) {
		return "done", a.memberNoticeDrop(ctx, row, "recipient_gone")
	}
	return "group", nil
}

// markUpdateRepliesDelivered：提醒已送进主持终端，其中携带的回复由「已送到队列」改为「已送到主持」，并推进修订号让网页刷新。
func (a *App) markUpdateRepliesDelivered(rows []memberNoticeRow) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	touched := map[string]bool{}
	for _, row := range rows {
		taskID, ok := parseUpdateMember(row.Member)
		if !ok {
			continue
		}
		var d struct {
			Entries []userUpdateEntry `json:"entries"`
		}
		_ = json.Unmarshal(row.Event.Payload, &d)
		for _, e := range d.Entries {
			if e.Type == updateReply && e.ReplyID != 0 {
				if err := a.dossier.SetTodoReplyDelivery(ctx, row.Owner, taskID, e.ReplyID, "delivered", row.Member); err == nil {
					touched[taskID] = true
				}
			}
		}
	}
	for taskID := range touched {
		if t, ok := a.taskOf(taskID); ok {
			a.refreshOverviewRevision(ctx, t)
			a.broadcastFleet()
		}
	}
}

// updateTaskIDOf 取一条用户动静事件所属的行动号。
func updateTaskIDOf(ev AgentEvent) string {
	var d struct {
		TaskID string `json:"taskId"`
	}
	_ = json.Unmarshal(ev.Payload, &d)
	return d.TaskID
}

func todoLinkTexts(links []TodoLink) []string {
	out := make([]string, 0, len(links)*2)
	for _, l := range links {
		out = append(out, l.Ref, l.Label)
	}
	return out
}

// checkTodoLinks 核对关联入口指向的东西真的属于这个账号 / 这份档案：会话在账号的机器上，等你决定属于账号，文件在本档案里。
// 链接只收 https 已在 validateTodoLinks 里挡过。
func (a *App) checkTodoLinks(ctx context.Context, t AgentTask, links []TodoLink) error {
	var docs map[string]bool
	for _, l := range links {
		switch l.Kind {
		case todoLinkSession:
			s, ok := a.sessions.Get(l.Ref)
			if !ok || !a.ownsMachine(t.Owner, s.MachineID) {
				return errInvalidArguments
			}
		case todoLinkDecision:
			if a.decisions == nil {
				return errInvalidArguments
			}
			if _, found, err := a.decisions.GetDecision(ctx, t.Owner, l.Ref); err != nil {
				return errors.New("request_unavailable")
			} else if !found {
				return errInvalidArguments
			}
		case todoLinkDoc:
			if docs == nil {
				list, err := a.dossier.ListDocs(ctx, t.Owner, t.ID)
				if err != nil {
					return errors.New("request_unavailable")
				}
				docs = map[string]bool{}
				for _, d := range list {
					docs[d.Path] = true
				}
			}
			if !docs[l.Ref] {
				return errInvalidArguments
			}
		}
	}
	return nil
}

// 等用户的待办只是统一决策卡在档案里的影子：用户只在「等你决定」里看到并答复那张卡，行动页不再单列一份。
var (
	errTodoDecisionRequired = hintedError{code: "decision_required", hint: "要用户答复或动手的事只走统一决策卡：先用 request_review 发一张决策卡，再把返回的 decisionId 填进这条待办（who=user）。只是你自己要跟进的事，写成 who=host。"}
	errTodoDecisionClosed   = hintedError{code: "decision_closed", hint: "这条待办挂的决策卡已经答复、过期或撤回了，不能再以「等用户」开着。按答复推进后把它标成 done；还要用户再定，就用 request_review 重新发一张卡，换上新的 decisionId。"}
)

// checkTodoDecision：开着的 who=user 待办挂的决策卡必须是这个账号的、还在等用户答复，而且不属于别的行动。
func (a *App) checkTodoDecision(ctx context.Context, t AgentTask, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errTodoDecisionRequired
	}
	if a.decisions == nil {
		return errors.New("request_unavailable")
	}
	d, found, err := a.decisions.GetDecision(ctx, t.Owner, id)
	if err != nil {
		return errors.New("request_unavailable")
	}
	if !found || (d.TaskID != "" && d.TaskID != t.ID) {
		return errTodoDecisionRequired
	}
	if !d.pending() {
		return errTodoDecisionClosed
	}
	return nil
}

// settleTodosForDecision：决策卡结束时，把挂着它、还开着的 who=user 待办一并收尾——答复了标完成，
// 撤下 / 到期标放弃——并在运行记录里各记一条。卡已经把结果送回主持，这里不再另外通知主持。
// 只认带行动的卡（会话在行动里发的卡都带）；行动已结束或找不到时什么都不做。
func (a *App) settleTodosForDecision(ctx context.Context, owner string, d AgentDecision) {
	if a.dossier == nil || d.TaskID == "" || d.pending() {
		return
	}
	state, writer := "dropped", dossierActor{Kind: dossierActorRelay}
	if d.Status == decisionAnswered {
		state, writer = "done", dossierActor{Kind: dossierActorUser}
	}
	t, err := a.loadCodenameTask(ctx, owner, d.TaskID)
	if err != nil || t.codenameState() == actionStateEnded {
		return
	}
	todos, err := a.dossier.ListTodos(ctx, owner, t.ID, true)
	if err != nil {
		return
	}
	changed := false
	for _, td := range todos {
		if td.Who != "user" || td.State != "open" || strings.TrimSpace(td.DecisionID) != d.ID {
			continue
		}
		res, err := a.dossier.SetTodoState(ctx, TodoStateChange{
			Guard: TaskGuard{Writable: true},
			Owner: owner, TaskID: t.ID, TodoID: td.ID, ExpectedVersion: td.Version, State: state, RequireWho: "user", By: writer.writer(), Now: time.Now(),
		})
		if err != nil {
			a.auditOverview(owner, writer, t.ID, overviewOpTodoState, "denied", a.dossierErrorCode(err), fmt.Sprintf("todo=%d decision=%s", td.ID, d.ID))
			continue
		}
		if !res.Changed {
			continue
		}
		changed = true
		a.auditOverview(owner, writer, t.ID, overviewOpTodoState, "ok", "", fmt.Sprintf("todo=%d state %s->%s decision=%s status=%s", td.ID, res.Before.State, res.Todo.State, d.ID, d.Status))
		_, _ = a.appendDossierLog(ctx, t, logKindState, decisionTodoLogText(d.Status, res.Todo.Body), writer.writer(), nil)
	}
	if changed {
		a.refreshOverviewRevision(ctx, t)
	}
}

// decisionTodoLogText 是运行记录里那一句：用户读得懂的结果，不提卡号与内部状态。
func decisionTodoLogText(status, body string) string {
	body = textx.TruncRunes(body, 120)
	switch status {
	case decisionAnswered:
		return "你在「等你决定」里答复了，这条待办随之完成：" + body
	case decisionExpired:
		return "这件事过了答复期限，不再等你，这条待办已关闭：" + body
	default:
		return "这件事已撤下，不再等你，这条待办已关闭：" + body
	}
}

// presentTodos：读出给人和智能体看的待办时，没挂决策卡的旧「等用户」待办按主持记账给出（不展示给用户、不再算作等用户）。
// 库里原样保留，不做迁移；这些条目由主持自己处理或放弃。
func presentTodos(todos []ActionTodo) []ActionTodo {
	for i := range todos {
		if todos[i].Who == "user" && strings.TrimSpace(todos[i].DecisionID) == "" {
			todos[i].Who = "host"
		}
	}
	return todos
}

// heldUserUpdates：挂在行动名下、还没送到主持终端的用户动静（主持不在期间用户处理过的），新主持在续接包里一眼看到。
func (a *App) heldUserUpdates(ctx context.Context, t AgentTask) []userUpdateEntry {
	rows, err := a.pendingMemberNotices(ctx)
	if err != nil {
		return nil
	}
	hold := holdRecipient(t.ID)
	var out []userUpdateEntry
	for _, row := range rows {
		if row.Owner != t.Owner || row.Recipient != hold || !memberNoticeOpen(row.Status) {
			continue
		}
		if id, ok := parseUpdateMember(row.Member); !ok || id != t.ID {
			continue
		}
		var d struct {
			Entries []userUpdateEntry `json:"entries"`
		}
		_ = json.Unmarshal(row.Event.Payload, &d)
		out = append(out, d.Entries...)
	}
	return out
}

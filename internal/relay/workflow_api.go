package relay

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/textx"
)

// 受控工作流行动与行动模板的网页接口。
//
// 🔴 relay 只回码不回文案：错误一律是 {"error": "<码>", ...定位字段}，界面按码说人话。

const (
	maxWorkflowBodyBytes = 128 << 10
	workflowAPITimeout   = 10 * time.Second
)

func (a *App) workflowActor(c *gin.Context) (string, bool) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", false
	}
	if a.workflows == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return "", false
	}
	return actor, true
}

// ── 模板 ─────────────────────────────────────────────────────────────────

// getActionCreationOptions 是新建行动弹框读的选项：服务端支持哪些合同、各机器上各智能体此刻可选的
// 思考深度与模型。路径仍叫 /action-templates，老网页照读；模板本身已随托管入口下线，不再返回。
func (a *App) getActionCreationOptions(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	c.JSON(http.StatusOK, gin.H{
		"capabilities": actionCapabilities(), "effortOptions": a.effortOptionsFor(ctx, actor),
		"modelOptions": a.modelOptionsFor(ctx, actor),
	})
}

// ── 行动 ─────────────────────────────────────────────────────────────────

// listWorkflows：行动列表。
//
// 按页取（游标约定）：
//
//	GET /v1/workflows?state=open                  还没到终态的行动（少数，一次给全，不翻页）→ {items,next}
//	GET /v1/workflows?state=ended&limit=&after=   已到终态的行动，最近更新的在前，滚动到底再取下一页 → {items,next}
//
// 不带 state 时仍是旧形态 {runs}（最近更新的 workflowListLimit 条），给还没换到按页取的网页包留着。
// 🗑 旧形态在 删除（连同 workflowRepo.ListRuns）：网页本版已换成按页取，留一个版本给没升级的网页包过渡。
func (a *App) listWorkflows(c *gin.Context) {
	actor, ok := a.workflowActor(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	if state, paged := c.GetQuery("state"); paged {
		a.listWorkflowsPage(c, ctx, actor, state)
		return
	}
	runs, err := a.workflows.ListRuns(ctx, actor, workflowListLimit)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].UpdatedAt.After(runs[j].UpdatedAt) })
	c.JSON(http.StatusOK, gin.H{"runs": runs})
}

func (a *App) listWorkflowsPage(c *gin.Context, ctx context.Context, actor, state string) {
	if state != "open" && state != "ended" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "state 无效"})
		return
	}
	q := WorkflowPageQuery{Ended: state == "ended"}
	limit := workflowOpenMax
	if q.Ended {
		var ok bool
		limit, q.After, ok = parseCursorPageQuery(c, workflowEndedPageDefault, workflowEndedPageMax)
		if !ok {
			return
		}
		q.Limit = limit
	}
	rows, err := a.workflows.ListRunsPage(ctx, actor, q)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return
	}
	page := CursorPage[WorkflowRunSummary]{Items: rows}
	if len(rows) > limit {
		page.Items = rows[:limit]
		if q.Ended {
			last := page.Items[limit-1]
			page.Next = encodeCursor(workflowRunKey(last), last.ID)
		} else if a.log != nil {
			// 没到终态的行动一次给全、不翻页：超过上限时只能截断，不能悄悄截——记一条告警。
			a.log.Warn("relay: 没到终态的行动超过单次上限，列表已截断（只给最近更新的这些）", zap.Int("limit", limit))
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, page)
}

// waitingWorkflowRuns 列出停下来等人的行动（最近更新的在前）：红点计数和「等你决定」据它找出要人拍板的那几场。
// 按 owner + 等人状态直接查，**不经过**「没到终态的只给最近 workflowOpenMax 条」——此前这两处读的是
// 「最近更新的 100 场」再筛选，等人的那场更新得早又赶上历史很多，就既不计数也不出卡；换成取没结束的 300 条
// 只是把窗口放大，没结束的行动一多照样漏。
func (a *App) waitingWorkflowRuns(ctx context.Context, owner string) ([]WorkflowRunSummary, error) {
	rows, err := a.workflows.ListWaitingRuns(ctx, owner)
	if err != nil {
		return nil, err
	}
	if len(rows) >= workflowWaitingMax && a.log != nil {
		a.log.Warn("relay: 等人的行动取满单次上限，红点计数可能偏少", zap.Int("limit", workflowWaitingMax))
	}
	return rows, nil
}

func (a *App) getWorkflow(c *gin.Context) {
	actor, ok := a.workflowActor(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	run, found, err := a.workflows.GetRun(ctx, actor, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "workflow_not_found"})
		return
	}
	events, err := a.workflows.ListEvents(ctx, actor, run.ID, workflowEventsLimit)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"run": run, "events": events, "effective": run.Template.Roles.effectiveRoles()})
}

func (a *App) getWorkflowPlans(c *gin.Context) {
	actor, ok := a.workflowActor(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	id := strings.TrimSpace(c.Param("id"))
	if _, found, err := a.workflows.GetRun(ctx, actor, id); err != nil || !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "workflow_not_found"})
		return
	}
	plans, err := a.workflows.ListPlans(ctx, actor, id)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"plans": plans})
}

// mutateWorkflow 读 → 改 → 按 Version 写，撞了冲突重读再试（引擎可能刚落过一次库）。
func (a *App) mutateWorkflow(ctx context.Context, owner, id string,
	change func(WorkflowRun) (WorkflowRun, error)) (WorkflowRun, error) {
	for attempt := 0; attempt < 5; attempt++ {
		run, found, err := a.workflows.GetRun(ctx, owner, id)
		if err != nil {
			return WorkflowRun{}, err
		}
		if !found {
			return WorkflowRun{}, errWorkflowNotFound
		}
		next, err := change(run)
		if err != nil {
			return run, err
		}
		saved, err := a.saveWorkflow(ctx, next)
		if errors.Is(err, errWorkflowConflict) {
			continue
		}
		if err == nil && workflowStatusWaiting(run.Status) && !workflowStatusWaiting(saved.Status) {
			// 人答复 / 终止了一件在等他的事：把导航红点的权威值推下去。
			// 此前只有旧行动推，这边答完红点一直亮着，要整页刷新才灭。
			a.pushActionAttention(ctx, owner)
		}
		if err == nil && run.Pending != nil && !sameWorkflowWait(run.Pending, saved.Pending) {
			// 这一次等人结束了（答了、终止了、机器回来自动接着走了）：那条「在等你」的通知标成已读，
			// 不让铃铛里留着一条点进去已经不用处理的提醒（汇流 DC-2）。
			a.settleDecisionNotification(ctx, owner, workflowAttentionEventID(run.ID, *run.Pending))
		}
		return saved, err
	}
	return WorkflowRun{}, errWorkflowConflict
}

func (a *App) cancelWorkflow(c *gin.Context) {
	actor, ok := a.workflowActor(c)
	if !ok || !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	id := strings.TrimSpace(c.Param("id"))
	saved, err := a.mutateWorkflow(ctx, actor, id, func(run WorkflowRun) (WorkflowRun, error) {
		if workflowStatusTerminal(run.Status) {
			return run, errWorkflowTerminal
		}
		now := time.Now().UTC()
		run.Status = WorkflowStatusCancelled
		run.ErrorCode = WorkflowFailAbortedByUser
		run.Pending = nil
		run.FinishedAt = &now
		return run, nil
	})
	if !a.writeWorkflowMutationError(c, err) {
		return
	}
	if _, err := a.workflows.AppendEvent(ctx, actor, id, WorkflowEvent{Kind: WorkflowEventCancelled}); err != nil {
		a.log.Warn("workflow: 记时间线失败")
	}
	a.auditWorkflow(actor, saved, "cancelled", "")
	c.JSON(http.StatusOK, gin.H{"run": saved})
}

type workflowReplyRequest struct {
	Action string `json:"action"`
	Note   string `json:"note"`
	// PendingID / PendingSince：答复针对的那一次「等你」。优先 pendingId（取自 run.pending.id，原样带回）；
	// 升级前落库、还没有 id 的等待用 pendingSince（run.pending.since，按毫秒比对）。给了且与此刻不符 → 409 decision_stale，
	// 不执行。委托短票必须带其中之一（缺 → 400 pending_required）；账号本人票为兼容旧网页可以不带。
	PendingID    string `json:"pendingId,omitempty"`
	PendingSince string `json:"pendingSince,omitempty"`
}

// sameWorkflowWait：两份快照是不是同一次等人。升级前落库的等待没有 ID、下一次落库才补上，
// 所以有一边没有 ID 时按种类与起始时刻认。
func sameWorkflowWait(before, after *WorkflowPending) bool {
	if before == nil || after == nil {
		return before == after
	}
	if before.ID != "" && after.ID != "" {
		return before.ID == after.ID
	}
	return before.Kind == after.Kind && before.Since.Equal(after.Since)
}

// pendingMatches 比对答复针对的那一次等待：给了 id 比 id；给了 since 按毫秒比（客户端多半以毫秒解析时间）。两者都给则都要对上。
func pendingMatches(p *WorkflowPending, id, since string) bool {
	if p == nil {
		return false
	}
	if id = strings.TrimSpace(id); id != "" && id != p.ID {
		return false
	}
	if since = strings.TrimSpace(since); since != "" {
		at, err := time.Parse(time.RFC3339Nano, since)
		if err != nil || !at.UTC().Truncate(time.Millisecond).Equal(p.Since.UTC().Truncate(time.Millisecond)) {
			return false
		}
	}
	return true
}

func (a *App) replyWorkflow(c *gin.Context) {
	actor, ok := a.workflowActor(c)
	if !ok {
		return
	}
	if !a.requireHumanAction(c, "human_reply_required") {
		return
	}
	var req workflowReplyRequest
	if err := decodeStrictJSONBody(c, maxWorkflowBodyBytes, &req); err != nil || len(req.PendingID) > 64 || len(req.PendingSince) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request_body"})
		return
	}
	if delegatedTicket(c) && req.PendingID == "" && req.PendingSince == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "pending_required"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	saved, err := a.replyWorkflowPending(ctx, actor, strings.TrimSpace(c.Param("id")), req.PendingID, req.PendingSince,
		strings.TrimSpace(req.Action), req.Note, false)
	if !a.writeWorkflowMutationError(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"run": saved})
}

// replyWorkflowPending 是对「这一次等人」的回应：行动页的回应接口与「等你决定」里的工作流卡走同一段。
// pendingID / pendingSince 给了就必须对上此刻的等待（同一次 CAS 读改写里比对），对不上回 errWorkflowDecisionStale。
// strictNote = 按 workflowReplyNeedsNote 要求说明（「等你决定」那条路）；行动页原来那条回应接口不带它，契约不变。
func (a *App) replyWorkflowPending(ctx context.Context, actor, id, pendingID, pendingSince, action, note string, strictNote bool) (WorkflowRun, error) {
	var pending WorkflowPending
	saved, err := a.mutateWorkflow(ctx, actor, id, func(run WorkflowRun) (WorkflowRun, error) {
		if run.Pending != nil {
			pending = *run.Pending
		}
		// 过期的答复不执行：在同一次 CAS 读改写里比对，答复与引擎落库之间没有缝。
		if (pendingID != "" || pendingSince != "") && !workflowStatusTerminal(run.Status) && !pendingMatches(run.Pending, pendingID, pendingSince) {
			return run, errWorkflowDecisionStale
		}
		if strictNote && run.Pending != nil && workflowStatusWaiting(run.Status) &&
			workflowReplyNeedsNote(run.Pending.Kind, action) && strings.TrimSpace(note) == "" {
			// 领队问了一个问题：空着「继续」等于没答。
			return run, errWorkflowNoteMissing
		}
		return applyRetiredWorkflowReply(run, action)
	})
	if err != nil {
		return saved, err
	}
	// pendingId / pendingSince 记进时间线：「等你决定」据此认出这一张卡是被答复了，而不是被撤下
	// （升级前就在等的那批没有等待编号，卡号按起始时刻编，靠 pendingSince 认）。
	if _, err := a.workflows.AppendEvent(ctx, actor, id, WorkflowEvent{
		Kind: WorkflowEventUserReplied, Data: map[string]string{
			"action": action, "pending": pending.Kind, "pendingId": pending.ID,
			"pendingSince": pending.Since.UTC().Format(time.RFC3339Nano),
		},
	}); err != nil {
		a.log.Warn("workflow: 记时间线失败")
	}
	if saved.Status == WorkflowStatusCancelled {
		a.auditWorkflow(actor, saved, "cancelled", "")
	}
	return saved, nil
}

// writeWorkflowMutationError 把改动的错误写成码；没有错误回 true。
func (a *App) writeWorkflowMutationError(c *gin.Context, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, errWorkflowNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "workflow_not_found"})
	case errors.Is(err, errWorkflowTerminal):
		c.JSON(http.StatusConflict, gin.H{"error": "workflow_finished"})
	case errors.Is(err, errWorkflowDecisionStale):
		c.JSON(http.StatusConflict, gin.H{"error": "decision_stale"})
	case errors.Is(err, errWorkflowNotWaiting):
		c.JSON(http.StatusConflict, gin.H{"error": "workflow_not_waiting"})
	case errors.Is(err, errWorkflowBadReply):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_reply"})
	case errors.Is(err, errWorkflowNoteMissing):
		c.JSON(http.StatusBadRequest, gin.H{"error": "note_required"})
	case errors.Is(err, errWorkflowConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "workflow_conflict"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
	}
	return false
}

// auditWorkflow 记「谁在哪台机器上起了 / 停了一场行动」。只记元数据：不记目标原文、不记路径。
func (a *App) auditWorkflow(owner string, run WorkflowRun, result, code string) {
	if a.audit == nil {
		return
	}
	detail := "run=" + run.ID + " template=" + run.Template.ID
	if code != "" {
		detail += " code=" + code
	}
	a.audit.Log(AuditEntry{
		Kind: AuditWorkflow, MachineID: run.MachineID, Actor: owner,
		Target: "workflow", Result: result, Detail: textx.TruncForAudit(detail),
	})
}

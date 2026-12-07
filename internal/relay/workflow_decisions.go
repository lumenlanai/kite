package relay

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// workflow_decisions.go —— 汇流 DC-2：受控工作流行动停下来等人的那一步进「等你决定」统一的待决卡，
// 不在行动面板里自造说明框与按钮组。
//
// 不另建表：待决项从行动文档的 Pending 派生（与 action_ask_decisions.go 同一个做法）。
//
//	wp_<行动编号>_<等待编号尾>   这场行动此刻在等的那一次
//
// 卡号带行动编号：查一张卡就是 (owner, 行动) 点查，越权天然拿不到别人的事；带等待编号：答复针对的就是这一次，
// 行动已经往下走了、又停在下一次，旧卡的答复对不上，回 409，不执行。升级前落库、还没有等待编号的，
// 尾部用 t<起始毫秒>，答复按起始时刻比对（与行动页那条接口的 pendingSince 同一口径）。
//
// 答复走 replyWorkflowPending——与行动页的回应接口同一段（CAS 读改写里比对等待、落库、推进、记时间线）。
// 推送：进入等待（afterWorkflowUpdate）与离开等待（mutateWorkflow）都已推 action.attention，网页据此拉卡。

const decisionKindWorkflow = "workflow"

const workflowDecisionPrefix = "wp_"

// workflowDecisionSincePrefix 标出「这一次等待还没有编号、按起始时刻认」的卡号尾。
const workflowDecisionSincePrefix = "t"

// decisionWorkflow 是 kind=workflow 的待决项独有的内容。等的是什么只给码（kind / code），网页按码出话；
// 领队问用户的那句话是原文，放在 decisionView.Question。
type decisionWorkflow = ext.DecisionWorkflow

func isWorkflowDecisionRef(id string) bool { return strings.HasPrefix(id, workflowDecisionPrefix) }

// workflowDecisionID 由行动编号与这一次等待派生卡号。
func workflowDecisionID(runID string, pending WorkflowPending) string {
	tail := strings.TrimPrefix(pending.ID, workflowDecisionPrefix)
	if pending.ID == "" {
		tail = workflowDecisionSincePrefix + strconv.FormatInt(pending.Since.UnixMilli(), 10)
	}
	return workflowDecisionPrefix + runID + "_" + tail
}

// parseWorkflowDecisionRef 拆出行动编号，以及等待编号或起始时刻（二者给其一）。
// 行动编号本身带下划线（wf_…），所以从最后一个下划线切。
func parseWorkflowDecisionRef(id string) (runID, pendingID, pendingSince string, ok bool) {
	rest, found := strings.CutPrefix(id, workflowDecisionPrefix)
	if !found {
		return "", "", "", false
	}
	i := strings.LastIndexByte(rest, '_')
	if i <= 0 || i == len(rest)-1 {
		return "", "", "", false
	}
	runID, tail := rest[:i], rest[i+1:]
	if ms, isSince := strings.CutPrefix(tail, workflowDecisionSincePrefix); isSince {
		n, err := strconv.ParseInt(ms, 10, 64)
		if err != nil || n <= 0 {
			return "", "", "", false
		}
		return runID, "", time.UnixMilli(n).UTC().Format(time.RFC3339Nano), true
	}
	for _, r := range tail {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
			return "", "", "", false
		}
	}
	return runID, workflowDecisionPrefix + tail, "", true
}

// workflowDecisionOf 把「这场行动此刻在等的那一次」投成一张卡。行动已经不在等这一次时用 workflowDecisionGone。
func workflowDecisionOf(run WorkflowRun) decisionView {
	pending := *run.Pending
	x := &decisionWorkflow{
		RunID: run.ID, RunTitle: strings.TrimSpace(run.Title),
		PendingKind: pending.Kind, PendingCode: pending.Code, TaskSeq: pending.TaskSeq,
		Actions: workflowReplyActions(pending.Kind),
	}
	for _, action := range x.Actions {
		if workflowReplyNeedsNote(pending.Kind, action) {
			x.NoteRequired = append(x.NoteRequired, action)
		}
	}
	if idx := run.taskIndex(pending.TaskSeq); pending.TaskSeq > 0 && idx >= 0 {
		x.TaskTitle = strings.TrimSpace(run.Tasks[idx].Title)
	}
	if pending.Kind == WorkflowWaitApprovePlan && run.Plan != nil {
		x.PlanTitle = strings.TrimSpace(run.Plan.Title)
		for _, task := range run.Plan.Tasks {
			x.PlanSteps = append(x.PlanSteps, strings.TrimSpace(task.Title))
		}
	}
	return decisionView{
		ID: workflowDecisionID(run.ID, pending), Kind: decisionKindWorkflow, Status: decisionPending,
		Question:  pending.Question,
		Asker:     decisionAsker{Kind: "agent", Name: x.RunTitle},
		CreatedAt: pending.Since,
		Workflow:  x,
	}
}

// workflowDecisionGone 是一张已经不在等的卡的现状：这一次被用户回应过 = answered（答复是那个回应），
// 否则 = withdrawn（行动自己往下走了、被停了、或结束了）。「这一次」按等待编号认；升级前就在等的那批没有编号，
// 按起始时刻认（毫秒，与卡号同一精度）。
func (a *App) workflowDecisionGone(ctx context.Context, owner string, run WorkflowRun, id, pendingID, pendingSince string) decisionView {
	d := decisionView{
		ID: id, Kind: decisionKindWorkflow, Status: decisionWithdrawn, WithdrawnBy: "asker",
		Asker:    decisionAsker{Kind: "agent", Name: strings.TrimSpace(run.Title)},
		Workflow: &decisionWorkflow{RunID: run.ID, RunTitle: strings.TrimSpace(run.Title)},
	}
	if pendingID == "" && pendingSince == "" {
		return d
	}
	events, err := a.workflows.ListEvents(ctx, owner, run.ID, workflowEventsLimit)
	if err != nil {
		return d
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Kind == WorkflowEventUserReplied && workflowReplyEventMatches(e, pendingID, pendingSince) {
			at := e.At
			d.Status, d.WithdrawnBy = decisionAnswered, ""
			d.Answer, d.AnsweredAt, d.AnsweredBy = e.Data["action"], &at, decisionByUser
			d.Workflow.PendingKind = e.Data["pending"]
			break
		}
	}
	return d
}

// workflowReplyEventMatches：这条「用户回应了」记的是不是这一次等待。
func workflowReplyEventMatches(e WorkflowEvent, pendingID, pendingSince string) bool {
	if pendingID != "" {
		return e.Data["pendingId"] == pendingID
	}
	if e.Data["pendingId"] != "" {
		return false
	}
	want, err := time.Parse(time.RFC3339Nano, pendingSince)
	if err != nil {
		return false
	}
	got, err := time.Parse(time.RFC3339Nano, e.Data["pendingSince"])
	return err == nil && got.UnixMilli() == want.UnixMilli()
}

// listWorkflowDecisions 是「等你决定」里还在等你的工作流行动（每场至多一张：一场行动同一时刻只等一件事）。
// 口径与导航红点同一条（attentionCounts 里数的就是这些）。所有查询都带 owner。
func (a *App) listWorkflowDecisions(ctx context.Context, owner string, limit int) ([]decisionView, error) {
	if a.workflows == nil || owner == "" {
		return nil, nil
	}
	if limit <= 0 || limit > workflowListLimit {
		limit = workflowListLimit
	}
	runs, err := a.waitingWorkflowRuns(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := []decisionView{}
	for _, summary := range runs {
		if !workflowStatusWaiting(summary.Status) {
			continue
		}
		run, found, err := a.workflows.GetRun(ctx, owner, summary.ID)
		if err != nil {
			return nil, err
		}
		if !found || run.Owner != owner || !workflowStatusWaiting(run.Status) || run.Pending == nil {
			continue
		}
		out = append(out, workflowDecisionOf(run))
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// loadWorkflowDecision 按卡号点查（带 owner）。行动还在等这一次 → pending 卡；否则回现状（answered / withdrawn）。
func (a *App) loadWorkflowDecision(ctx context.Context, owner, id string) (decisionView, bool, error) {
	runID, pendingID, pendingSince, ok := parseWorkflowDecisionRef(id)
	if !ok || a.workflows == nil {
		return decisionView{}, false, nil
	}
	run, found, err := a.workflows.GetRun(ctx, owner, runID)
	if err != nil || !found || run.Owner != owner {
		return decisionView{}, false, err
	}
	if workflowStatusWaiting(run.Status) && pendingMatches(run.Pending, pendingID, pendingSince) {
		return workflowDecisionOf(run), true, nil
	}
	return a.workflowDecisionGone(ctx, owner, run, id, pendingID, pendingSince), true, nil
}

// workflowDecisionAnswerRequest 是卡上的回应：动作 + 说明。针对哪一次等待由卡号定，不另带。
type workflowDecisionAnswerRequest struct {
	Action string `json:"action"`
	Note   string `json:"note"`
}

// answerWorkflowDecision 是 POST /v1/decisions/:id/answer 对 wp_ 的分派：只有本人网页或精确手机应用用户委托身份能答
// 与老行动提问同一道决策卡本人门，独立于行动客户端可配置名单。
// 领队问的问题必须有答案（strictNote），过期的答复不执行。
func (a *App) answerWorkflowDecision(c *gin.Context, actor, id string) {
	if !a.requireDecisionUser(c) {
		return
	}
	if a.workflows == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "workflow_unavailable"})
		return
	}
	var req workflowDecisionAnswerRequest
	if err := decodeStrictJSONBody(c, maxWorkflowBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	runID, pendingID, pendingSince, ok := parseWorkflowDecisionRef(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), workflowAPITimeout)
	defer cancel()
	action := strings.TrimSpace(req.Action)
	saved, err := a.replyWorkflowPending(ctx, actor, runID, pendingID, pendingSince, action, req.Note, true)
	switch {
	case errors.Is(err, errWorkflowNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case errors.Is(err, errWorkflowDecisionStale), errors.Is(err, errWorkflowNotWaiting), errors.Is(err, errWorkflowTerminal):
		// 这一次已经有了结果（别处答了、行动自己往下走了、被停了）：如实回现状，卡据此收起。
		current, found, loadErr := a.loadWorkflowDecision(ctx, actor, id)
		if loadErr != nil || !found {
			c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending"})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": current})
		return
	case err != nil:
		a.writeWorkflowMutationError(c, err)
		return
	}
	now := time.Now().UTC()
	c.JSON(http.StatusOK, gin.H{"decision": decisionView{
		ID: id, Kind: decisionKindWorkflow, Status: decisionAnswered,
		Answer: action, AnsweredAt: &now, AnsweredBy: decisionByUser,
		Asker:    decisionAsker{Kind: "agent", Name: strings.TrimSpace(saved.Title)},
		Workflow: &decisionWorkflow{RunID: saved.ID, RunTitle: strings.TrimSpace(saved.Title)},
	}})
}

// workflowToolGet 是 get_decision 对 wp_ 的分派：骨架，不含行动里的机器、目录、计划正文与过程。
// 带机器范围的远程凭据看不到（与老行动的提问同一口径）。
func (a *App) workflowToolGet(ctx context.Context, c agentCredential, id string) (any, error) {
	if !externalToolAllowed(c) {
		return nil, errors.New("not_found")
	}
	d, found, err := a.loadWorkflowDecision(ctx, c.Owner, id)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found {
		return nil, errors.New("not_found")
	}
	return workflowToolView(d), nil
}

// workflowToolList 是 list_decisions(kind=workflow)：还在等用户回应的工作流行动（只列还在等的）。
func (a *App) workflowToolList(ctx context.Context, c agentCredential, limit int) ([]map[string]any, error) {
	if !externalToolAllowed(c) {
		return nil, nil
	}
	list, err := a.listWorkflowDecisions(ctx, c.Owner, limit)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	out := make([]map[string]any, 0, len(list))
	for _, d := range list {
		out = append(out, workflowToolView(d))
	}
	return out, nil
}

// workflowToolView 给智能体的骨架：哪场行动、在等什么、现在是什么状态，外加一句可以照着告诉用户的话。
// 批计划、继续、终止只在用户本人的「等你决定」里做，智能体没有答复工具。
func workflowToolView(d decisionView) map[string]any {
	v := map[string]any{
		"id": d.ID, "kind": d.Kind, "status": d.Status,
		"meaning": workflowToolMeaning(d),
	}
	if !d.CreatedAt.IsZero() {
		v["createdAt"] = d.CreatedAt
	}
	if x := d.Workflow; x != nil {
		v["workflowId"] = x.RunID
		if x.RunTitle != "" {
			v["workflowTitle"] = x.RunTitle
		}
		if x.PendingKind != "" {
			v["waitingFor"] = x.PendingKind
		}
	}
	if d.Question != "" {
		v["question"] = d.Question
	}
	if d.Status == decisionAnswered {
		v["reply"] = d.Answer
		v["answeredAt"] = d.AnsweredAt
	}
	return v
}

func workflowToolMeaning(d decisionView) string {
	switch d.Status {
	case decisionPending:
		if d.Workflow != nil && d.Workflow.PendingKind == WorkflowWaitApprovePlan {
			return "计划拟好了，等用户在「等你决定」里批准、要求修改或终止；只有用户本人能做。"
		}
		return "这个会话停下来等用户，卡在用户的「等你决定」里；继续或终止只有用户本人能做。"
	case decisionAnswered:
		return "用户已经回应，会话会按回应往下走（终止的就停了）。"
	}
	return "这一步不用再处理了（会话已经往下走、被停止或已结束）。"
}

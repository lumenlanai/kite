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

// action_ask_decisions.go —— 汇流 DC-1：老行动（ap_）里领队 / 执行体 / 云鸢自己发的提问进「等你决定」统一的待决卡，
// 不在行动中心自造横幅与流内选项卡。
//
// 不另建表：待决项从行动收件箱派生（与发布卡 release_decisions.go、密钥卡 secret_decision.go 同一个做法）。
//
//	aq_<行动编号>_<收件箱序号>   一条还没结清的 decision_requested
//
// 卡号里带行动编号与序号：查一条卡就是 (owner, 行动, 序号) 点查，越权天然拿不到别人的事。
// 答复走 settleActionDecisionAnswer——与行动中心的选项按钮、底部输入框、委托产品原处回答是同一段，
// 先投递再结清的顺序与幂等都在那里，这里不复制。
//
// 推送：提问出现、被答复、被作废都已经推一帧 action.attention（权威的「等你」计数），网页收到后
// 只拉 kind=action_ask 的待决项落卡，不再另起一种帧。

const decisionKindActionAsk = "action_ask"

const actionAskDecisionPrefix = "aq_"

// actionAskListMax 是一次最多列出的提问张数（与其它种类各按 limit 取、合并后排序的口径一致）。
const actionAskListMax = 200

// decisionActionAsk 是 kind=action_ask 的待决项独有的内容。问话与选项：云鸢自己发的问只给码，网页按码出话；
// 领队与执行体自己写的问话是原文（那是它们说的话，翻译它等于篡改），放在 decisionView.Question / Options。
type decisionActionAsk = ext.DecisionActionAsk

func isActionAskRef(id string) bool { return strings.HasPrefix(id, actionAskDecisionPrefix) }

func actionAskDecisionID(projectID string, seq uint64) string {
	return actionAskDecisionPrefix + projectID + "_" + strconv.FormatUint(seq, 10)
}

// parseActionAskRef 拆出行动编号与序号。行动编号本身可以带下划线，所以从最后一个下划线切。
func parseActionAskRef(id string) (projectID string, seq uint64, ok bool) {
	rest, found := strings.CutPrefix(id, actionAskDecisionPrefix)
	if !found {
		return "", 0, false
	}
	i := strings.LastIndexByte(rest, '_')
	if i <= 0 || i == len(rest)-1 {
		return "", 0, false
	}
	n, err := strconv.ParseUint(rest[i+1:], 10, 64)
	if err != nil || n == 0 {
		return "", 0, false
	}
	return rest[:i], n, true
}

// actionAskStatus 把一条收件箱提问投到牌堆的四种状态：
// 没结清 = pending（所属行动已结束的按 withdrawn——没人等了）；结清且有答复 = answered；
// 结清但没答复（作废、随那一步失效）= withdrawn，由发问方撤回。
func actionAskStatus(project ActionProject, event DecisionInboxEvent) (status, withdrawnBy string) {
	switch {
	case event.AckedAt == nil && !actionProjectTerminal(project.State):
		return decisionPending, ""
	case event.AckedAt != nil && strings.TrimSpace(event.Payload.Answer) != "" && !event.Payload.Superseded:
		return decisionAnswered, ""
	}
	return decisionWithdrawn, "asker"
}

func actionAskDecisionOf(project ActionProject, event DecisionInboxEvent) decisionView {
	// 投递中的占位还没有结论，卡照「仍在等」呈现（汇流 DC-1 复审 C2）。
	event = actionDecisionEventAsSeen(event)
	status, withdrawnBy := actionAskStatus(project, event)
	p := event.Payload
	d := decisionView{
		ID: actionAskDecisionID(project.ID, event.Seq), Kind: decisionKindActionAsk, Status: status,
		Question: p.Question, Options: p.Options,
		Asker:     decisionAsker{Kind: "agent", Name: strings.TrimSpace(project.Title)},
		CreatedAt: event.CreatedAt,
		ActionAsk: &decisionActionAsk{
			ProjectID: project.ID, ProjectTitle: strings.TrimSpace(project.Title), Seq: event.Seq,
			QuestionCode: p.QuestionCode, QuestionParams: p.QuestionParams, OptionCodes: p.OptionCodes,
			AnswerKind: p.AnswerKind, FromWorker: event.WorkOrderID != "",
			Superseded: p.Superseded, Reason: p.Reason,
		},
	}
	switch status {
	case decisionAnswered:
		d.Answer = p.Answer
		d.AnsweredAt = event.AckedAt
		d.AnsweredBy = decisionByUser
	case decisionWithdrawn:
		d.WithdrawnBy = withdrawnBy
	}
	return d
}

// listActionAskDecisions 是「等你决定」里还在等你的老行动提问。
//
// 口径与行动中心的「等你」计数同一条（CountPendingActionDecisions）：已结束与用户自己按停的行动不列；
// 所属那一步已经有了结论、或执行体已经不等了的提问也不列——它们会在下一次重算里被结清，卡不必等那一轮。
// 所有查询都带 owner：别人的行动不会出现在这里。
func (a *App) listActionAskDecisions(ctx context.Context, owner string, limit int) ([]decisionView, error) {
	if a.actionRuntime == nil || owner == "" {
		return nil, nil
	}
	if limit <= 0 || limit > actionAskListMax {
		limit = actionAskListMax
	}
	rows, err := a.actionRuntime.CountPendingActionDecisions(ctx, owner, 200)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := []decisionView{}
	for _, row := range rows {
		if row.Pending <= 0 || actionProjectTerminal(row.State) || row.State == ActionProjectPaused {
			continue
		}
		project, found, err := a.actionRuntime.GetProject(ctx, owner, row.ProjectID)
		if err != nil {
			return nil, err
		}
		if !found || project.Owner != owner || !actionProjectVisibleInCenter(project) {
			continue
		}
		events, err := a.actionRuntime.ListDecisionInboxByType(ctx, owner, project.ID, InboxDecisionRequested, false, limit)
		if err != nil {
			return nil, err
		}
		for _, event := range events {
			if event.Owner != owner || event.AckedAt != nil {
				continue
			}
			if event.WorkOrderID != "" && a.actionWorkOrderSettledNow(ctx, owner, event.WorkOrderID) {
				continue
			}
			if a.workerQuestionAbandoned(ctx, owner, event, now) {
				continue
			}
			out = append(out, actionAskDecisionOf(project, event))
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	return out, nil
}

// loadActionAskDecision 按卡号点查一条提问与它所属的行动（都带 owner）。
func (a *App) loadActionAskDecision(ctx context.Context, owner, id string) (ActionProject, DecisionInboxEvent, bool, error) {
	projectID, seq, ok := parseActionAskRef(id)
	if !ok || a.actionRuntime == nil {
		return ActionProject{}, DecisionInboxEvent{}, false, nil
	}
	project, found, err := a.actionRuntime.GetProject(ctx, owner, projectID)
	if err != nil || !found || project.Owner != owner || !actionProjectVisibleInCenter(project) {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	event, found, err := a.actionRuntime.GetDecisionInboxEvent(ctx, owner, projectID, seq)
	if err != nil || !found || event.Owner != owner || event.Type != InboxDecisionRequested {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	return project, event, true, nil
}

// answerActionAskDecision 是 POST /v1/decisions/:id/answer 对 aq_ 的分派：只有本人网页或精确手机应用用户委托身份能答
// 卡号、归属与结清仍由同一业务路径校验。
func (a *App) answerActionAskDecision(c *gin.Context, actor, id string) {
	if !a.requireDecisionUser(c) {
		return
	}
	// 与原页面那条答复接口同一种解析：严格 JSON（未知字段、尾随内容都拒）+ 体积上限。
	var req actionDecisionAnswerRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	answer := strings.TrimSpace(req.Answer)
	if answer == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "answer_required"})
		return
	}
	if !validActionText(answer, 4096, true) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "answer_too_long"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	project, event, found, err := a.loadActionAskDecision(ctx, actor, id)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if current := actionAskDecisionOf(project, event); current.Status != decisionPending {
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": current})
		return
	}
	settlement, err := a.settleActionDecisionAnswer(ctx, actor, project, event, answer)
	if errors.Is(err, errActionDecisionLeadUnreachable) {
		// 这一刻送不到提问的人手上：一个字都没改，卡仍在等你，稍后再答。
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "lead_unreachable"})
		return
	}
	if errors.Is(err, errActionDecisionNotPending) {
		// 并发里被别处先答 / 正在投递 / 作废了：如实回现状。
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": actionAskDecisionOf(settlement.Project, settlement.Event)})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"decision": actionAskDecisionOf(settlement.Project, settlement.Event)})
}

// actionAskToolGet 是 get_decision 对 aq_ 的分派：骨架，不含行动里的机器、目录与过程。
// 带机器范围的远程凭据看不到（与外部待决同一口径：行动不挂在某一台电脑上）。
func (a *App) actionAskToolGet(ctx context.Context, c agentCredential, id string) (any, error) {
	if !externalToolAllowed(c) {
		return nil, errors.New("not_found")
	}
	project, event, found, err := a.loadActionAskDecision(ctx, c.Owner, id)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found {
		return nil, errors.New("not_found")
	}
	return actionAskToolView(actionAskDecisionOf(project, event)), nil
}

// actionAskToolList 是 list_decisions(kind=action_ask)：还在等用户答复的老行动提问（只列还在等的）。
func (a *App) actionAskToolList(ctx context.Context, c agentCredential, limit int) ([]map[string]any, error) {
	if !externalToolAllowed(c) {
		return nil, nil
	}
	list, err := a.listActionAskDecisions(ctx, c.Owner, limit)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	out := make([]map[string]any, 0, len(list))
	for _, d := range list {
		out = append(out, actionAskToolView(d))
	}
	return out, nil
}

// actionAskToolView 给智能体的骨架：哪场行动、问了什么、现在是什么状态，外加一句可以照着告诉用户的话。
// 答复只在用户本人的「等你决定」里做，智能体没有答复工具。
func actionAskToolView(d decisionView) map[string]any {
	v := map[string]any{
		"id": d.ID, "kind": d.Kind, "status": d.Status, "createdAt": d.CreatedAt,
		"meaning": actionAskToolMeaning(d.Status),
	}
	if x := d.ActionAsk; x != nil {
		v["actionId"] = x.ProjectID
		if x.ProjectTitle != "" {
			v["actionTitle"] = x.ProjectTitle
		}
		if x.QuestionCode != "" {
			v["questionCode"] = x.QuestionCode
		}
	}
	if d.Question != "" {
		v["question"] = d.Question
	}
	if len(d.Options) > 0 {
		v["options"] = d.Options
	}
	if d.Status == decisionAnswered {
		v["answer"] = d.Answer
		v["answeredAt"] = d.AnsweredAt
	}
	return v
}

func actionAskToolMeaning(status string) string {
	switch status {
	case decisionPending:
		return "这场会话在等用户答复，卡在用户的「等你决定」里；只有用户本人能答。"
	case decisionAnswered:
		return "用户已经答复，会话会按答复继续。"
	}
	return "这个问题不用再答了（会话已结束，或问题的前提已不成立）。"
}

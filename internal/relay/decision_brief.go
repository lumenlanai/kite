package relay

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// decision_brief.go —— 提问卡落库：「要定的点」存成结构，另存一份扁平全文给推送、智能体读回与旧客户端；
// 用户点「都按推荐」时把回码换成逐条写明的原文再落库。

// recordReviewDecision 把一条评审请求落成待决项（daemon 上行与远程凭据两条入口共用）。
// 行动执行体的一次性调用（hl_…）不走这里：它们的提问进行动收件箱，那是另一份持久状态。
func (a *App) recordReviewDecision(ctx context.Context, owner string, req wire.ReviewRequest, askerCredential, askerName string) (AgentDecision, bool, error) {
	now := time.Now().UTC()
	d := AgentDecision{
		ID: req.ReqID, Owner: owner, MachineID: req.MachineID, SessionID: req.SessionID,
		AskerCredential: askerCredential, AskerName: textx.TruncRunes(askerName, 60),
		Question: strings.TrimSpace(req.Question), Context: flattenBrief(req),
		Options: req.Options, Persistent: req.Persistent, CreatedAt: now,
	}
	if req.Brief != nil {
		d.Brief = &ext.DecisionBrief{Points: req.Brief.Points, Note: strings.TrimSpace(req.Context)}
	}
	// 发问的是某条代号行动的主持时记下行动号（牵线 J2）：主持换人 / 没人主持时，用户的答复按它找到此刻的主对话。
	// 成员（任务对话）的提问不记——那是成员自己的事，答复一律原路送回它自己，不能被改投给主持。
	if s, ok := a.sessions.Get(req.SessionID); ok && s.TaskID != "" {
		if t, ok := a.taskOf(s.TaskID); ok && t.hasCodename() && t.Owner == owner && t.MainSessionID == s.ID {
			d.TaskID = s.TaskID
		}
	}
	if req.Persistent && req.ExpireAfterMs > 0 {
		exp := now.Add(time.Duration(req.ExpireAfterMs) * time.Millisecond)
		d.ExpiresAt = &exp
	}
	created, inserted, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return AgentDecision{}, false, err
	}
	if inserted {
		a.broadcastDecision(owner, created)
		a.emitDecisionEvent(owner, created, sessiontools.EventDecisionRequested)
	}
	return created, inserted, nil
}

func flattenBrief(req wire.ReviewRequest) string {
	note := strings.TrimSpace(req.Context)
	if req.Brief == nil {
		return note
	}
	var lines []string
	for i, point := range req.Brief.Points {
		lines = append(lines, agenttext.T(agenttext.ZH, "decision.brief.line", agenttext.P{
			"n": strconv.Itoa(i + 1), "point": point.Point, "recommend": point.Recommend, "basis": strings.Join(point.Basis, "；"),
		}))
	}
	if note != "" {
		lines = append(lines, agenttext.T(agenttext.ZH, "decision.brief.note", agenttext.P{"note": note}))
	}
	return strings.Join(lines, "\n")
}

func normalizeBriefAnswer(brief *ext.DecisionBrief, answer string) string {
	if brief == nil || answer != "brief.accept" || len(brief.Points) == 0 {
		return answer
	}
	var recommendations []string
	for i, point := range brief.Points {
		recommendations = append(recommendations, strconv.Itoa(i+1)+". "+point.Point+"："+point.Recommend)
	}
	key := "answer.brief.accept"
	if len(recommendations) == 1 {
		key = "answer.brief.accept_one"
	}
	return agenttext.T(agenttext.ZH, key, agenttext.P{"recommendations": strings.Join(recommendations, "；")})
}

package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// agent_review.go —— 远程智能体凭据经 MCP 请用户决定一件事（request_review）。
//
// F13：与会话里的智能体发问落在同一张待决项表里（AgentDecisionStore）。此前这里只有一张
// 10 分钟过期的内存表，过期后用户的答复无处可去；现在待决项挂到用户答复、发问方撤回或显式期限为止，
// 发问方凭 decisionId 用 get_decision / wait_events 取结果。

func (a *App) agentRequestReviewTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	if err := sessiontools.CheckReviewBrief(raw); err != nil {
		return nil, err
	}
	var p struct {
		Machine     string             `json:"machineId"`
		Session     string             `json:"sessionId"`
		Question    string             `json:"question"`
		Points      []wire.ReviewPoint `json:"points"`
		Context     string             `json:"context"`
		Options     []string           `json:"options"`
		WaitSeconds *int               `json:"wait_seconds"`
		ExpireAfter *int               `json:"expire_after_seconds"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 32768 || d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid_arguments")
	}
	if p.Machine != "" && !a.agentMachineAllowed(c, p.Machine) {
		return nil, errors.New("machine_denied")
	}
	if p.Machine == "" && len(c.Machines) > 0 {
		// 限定了机器的凭据只能就这些机器上的事问人。
		return nil, errors.New("machine_denied")
	}
	var sess *Session
	if p.Session != "" {
		s, ok := a.sessions.Get(p.Session)
		if !ok || (p.Machine != "" && s.MachineID != p.Machine) || !a.sessionAccessibleTo(c.Owner, p.Session) || !a.agentMachineAllowed(c, s.MachineID) {
			return nil, errors.New("not_found")
		}
		sess = &s
		if p.Machine == "" {
			p.Machine = s.MachineID
		}
	}
	id, err := ids.Random("av_")
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	req := wire.ReviewRequest{
		ReqID: id, MachineID: p.Machine, SessionID: p.Session, Question: strings.TrimSpace(p.Question),
		Context: strings.TrimSpace(p.Context), Options: p.Options, Persistent: true,
		Brief: &wire.ReviewBrief{Points: p.Points},
	}
	if p.ExpireAfter != nil && *p.ExpireAfter > 0 {
		req.ExpireAfterMs = clampDecisionExpiry(time.Duration(*p.ExpireAfter) * time.Second).Milliseconds()
	}
	now := time.Now().UTC()
	req.CreatedAt = &now
	if sid := callerSessionOf(c); sid != "" {
		if source, ok := a.sessions.Get(sid); ok && source.TaskRole == taskRoleMember {
			if p.Session != "" && p.Session != sid {
				return nil, errors.New("session_denied")
			}
			if routed, handled, routeErr := a.routeMemberReview(ctx, c.Owner, source, req); handled {
				if routeErr != nil {
					return nil, routeErr
				}
				return map[string]any{"status": routed.Status, "submissionId": routed.SubmissionID}, nil
			}
		}
	}
	decision, _, err := a.recordReviewDecision(ctx, c.Owner, req, c.ID, c.Name)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	agent := strings.TrimSpace(c.Name)
	if sess != nil {
		agent = sess.Agent
	}
	a.reviews.Add(req, agent)
	if p.Session != "" {
		req.Context = decision.Context
		a.streamToWeb(p.Session, wire.TypeReviewRequest, req)
	}
	// 推到用户的通知中心与手机锁屏：说得清是哪个会话就说会话，否则说是哪个智能体在问。
	target := Session{ID: p.Session, MachineID: p.Machine, Title: strings.TrimSpace(c.Name)}
	if sess != nil {
		target = *sess
	}
	a.emitAttention(attentionEmission{accountID: c.Owner, session: target, kind: AttentionReview, notifType: "review.request", eventID: id})
	a.broadcastFleet()
	a.audit.Log(AuditEntry{Kind: AuditReviewRequest, Actor: c.Owner, MachineID: p.Machine, SessionID: p.Session, Target: c.ID, Result: "pending"})

	// 可选的同步等待：远程 MCP 走公网反向代理（读超时 60 秒），单次最多等 50 秒，到点返回 pending。
	wait := time.Duration(0)
	if p.WaitSeconds != nil && *p.WaitSeconds > 0 {
		wait = time.Duration(*p.WaitSeconds) * time.Second
		if wait > sessiontools.WaitEventsRemoteMax {
			wait = sessiontools.WaitEventsRemoteMax
		}
	}
	if wait > 0 {
		decision = a.waitDecisionSettled(ctx, c.Owner, decision, wait)
	}
	return a.agentReviewView(decision), nil
}

// agentReviewView 保留旧字段 reviewId（老调用方按它取结果），另给 decisionId 与新语义。
func (a *App) agentReviewView(d AgentDecision) map[string]any {
	out := a.decisionToolView(d)
	out["reviewId"] = d.ID
	return out
}

// waitDecisionSettled 在上限内等一条待决项结束；到点返回它此刻的状态（仍是 pending，不是拒绝）。
func (a *App) waitDecisionSettled(ctx context.Context, owner string, d AgentDecision, wait time.Duration) AgentDecision {
	waiter := &agentEventWaiter{owner: owner, decisions: map[string]bool{d.ID: true}, kick: make(chan struct{}, 1)}
	a.agentEventWaiters.add(waiter)
	defer a.agentEventWaiters.remove(waiter)
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		if current, found, err := a.decisions.GetDecision(ctx, owner, d.ID); err == nil && found {
			d = current
			if !d.pending() {
				return d
			}
		}
		select {
		case <-waiter.kick:
		case <-deadline.C:
			return d
		case <-ctx.Done():
			return d
		}
	}
}

// clampDecisionExpiry 把发问方给的期限收在 [1 分钟, 30 天]。
func clampDecisionExpiry(d time.Duration) time.Duration {
	if d < time.Minute {
		return time.Minute
	}
	if d > 30*24*time.Hour {
		return 30 * 24 * time.Hour
	}
	return d
}

// getAgentReviews 是授权中心「智能体请你评审」的列表：远程凭据发问、仍在等的待决项。
func (a *App) getAgentReviews(c *gin.Context) {
	owner, ok := a.agentAuthOwner(c)
	if !ok {
		return
	}
	list, err := a.decisions.ListDecisions(c.Request.Context(), owner, true, 200)
	if err != nil {
		agentErr(c, errors.New("request_unavailable"))
		return
	}
	out := []wire.ReviewRequest{}
	for _, d := range list {
		if d.AskerCredential == "" {
			continue
		}
		created := d.CreatedAt
		out = append(out, wire.ReviewRequest{
			ReqID: d.ID, MachineID: d.MachineID, SessionID: d.SessionID, Question: d.Question,
			Options: d.Options, Context: d.Context, Persistent: true, ExpiresAt: d.ExpiresAt, CreatedAt: &created,
		})
	}
	c.JSON(200, gin.H{"reviews": out})
}

func (a *App) postAgentReviewAnswer(c *gin.Context) {
	owner, ok := a.agentAuthOwner(c)
	if !ok {
		return
	}
	var req struct {
		Answer string `json:"answer"`
	}
	if !agentDecode(c, &req) {
		return
	}
	if isProposalRef(c.Param("id")) || isExternalRef(c.Param("id")) {
		// 远程凭据不能替用户同意改条件、也不能替用户确认外部产品的事：只有用户本人的网页能答复。
		c.JSON(409, gin.H{"error": "decision_kind_mismatch"})
		return
	}
	f, _ := wire.NewFrame(wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: c.Param("id"), Answer: req.Answer})
	if !a.resolveSessionReview(owner, f, decisionViaAgent) {
		agentErr(c, errors.New("not_found"))
		return
	}
	c.Status(204)
}

package relay

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// 手机应用里办不了、只能去网页办的几类卡：本人带 caps=web_handoff 时列出，让人知道有事在等。
// 这里只决定列不列；答复仍只认各自原来的入口。
const capWebHandoff = "web_handoff"

// webHandoffCard 是给手机应用的全部字段。按字段挑着填：完整投影以后加字段不会跟着带出去。
type webHandoffCard struct {
	ID           string         `json:"id"`
	Kind         string         `json:"kind"`
	Status       string         `json:"status"`
	Question     string         `json:"question"`
	CreatedAt    time.Time      `json:"createdAt"`
	ExpiresAt    *time.Time     `json:"expiresAt,omitempty"`
	SessionID    string         `json:"sessionId,omitempty"`
	SessionTitle string         `json:"sessionTitle,omitempty"`
	Asker        *decisionAsker `json:"asker,omitempty"`
	Handoff      string         `json:"handoff"`
	WebEntry     *bool          `json:"webEntry,omitempty"`
}

// wantsWebHandoff：手机应用里的账号本人，且声明认得这些卡。智能体的远程凭据先排除。
func (a *App) wantsWebHandoff(c *gin.Context) bool {
	if _, agent := c.Get("agentCredential"); agent || !webWantsCap(c, capWebHandoff) {
		return false
	}
	id, ok := webIdentityOf(c)
	return ok && id.IsDelegated() && a.appDecisionIdentity(id, scopeApprovalsRead)
}

// webHandoffViews 把完整投影换成只含约定字段的卡。question 只用按账号语言写好的话，不取卡上任何原文。
func (a *App) webHandoffViews(ctx context.Context, owner string, views []decisionView) []decisionView {
	if len(views) == 0 {
		return views
	}
	locale := a.accountAgentLocaleCtx(ctx, owner)
	out := make([]decisionView, 0, len(views))
	for _, v := range views {
		a.markWebEntry(&v)
		card := webHandoffCard{
			ID: v.ID, Kind: v.Kind, Status: v.Status, CreatedAt: v.CreatedAt, ExpiresAt: v.ExpiresAt,
			SessionID: v.SessionID, Handoff: "web", WebEntry: v.WebEntry,
		}
		switch v.Kind {
		case decisionKindAcceptancePlan:
			card.Question = agenttext.T(locale, "decision.handoff.acceptance_plan", nil)
		case "agent_key.fill":
			card.Question = agenttext.T(locale, "decision.handoff.agent_key_fill", nil)
		case "agent_key.stop":
			card.Question = agenttext.T(locale, "decision.handoff.agent_key_stop", nil)
		case decisionKindAccess:
			card.Question = agenttext.T(locale, "decision.handoff.admin_run", nil)
		case decisionKindFlowRun:
			card.Question = agenttext.T(locale, "decision.handoff.flow_run", nil)
		}
		if s, ok := a.decisionSession(owner, v.SessionID); ok {
			card.SessionTitle = strings.TrimSpace(s.Title)
		}
		if v.Asker.Kind != "" {
			asker := v.Asker
			card.Asker = &asker
		}
		raw, err := json.Marshal(card)
		if err != nil {
			continue
		}
		// CreatedAt、Status 留在外层给合并排序与授权卡计数用；序列化只出 raw。
		out = append(out, decisionView{CreatedAt: v.CreatedAt, Status: v.Status, ProjectionJSON: raw})
	}
	return out
}

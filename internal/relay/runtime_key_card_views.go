package relay

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func agentKeyDecisionView(op agentKeyCardRecord) decisionView {
	card := op.Card
	status := decisionPending
	switch card.Status {
	case "completed", "declined":
		status = decisionAnswered
	case "expired":
		status = decisionExpired
	case "superseded":
		status = decisionWithdrawn
	}
	expires := card.ExpiresAt
	return decisionView{ID: card.ID, Kind: card.Kind, Status: status, AgentKey: card, CreatedAt: card.CreatedAt, ExpiresAt: &expires, Asker: decisionAsker{Kind: "agent"}}
}
func (a *App) publishAgentKeyDecision(owner, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), runtimeTicketTimeout)
	defer cancel()
	o, err := a.agentKeys.repo.View(ctx, owner)
	if err != nil {
		return
	}
	op, ok := o.Operations[id]
	if !ok || op.Card == nil {
		return
	}
	view := agentKeyDecisionView(op)
	if !a.broadcastAgentKeyDecision(ctx, owner, view) {
		return
	}
	if op.Card.Status == "pending" && op.Caller != "" {
		card := AgentDecision{ID: id, Owner: owner, Status: decisionPending, CreatedAt: op.Card.CreatedAt}
		if sid, ok := strings.CutPrefix(op.Caller, "session:"); ok {
			card.SessionID = sid
		} else {
			card.AskerCredential = op.Caller
		}
		go a.emitDecisionNotice(card) // 送达回执那条路的外层还拿着对话的送达锁，不能等通知写库
	}
	if op.Card.Status != "pending" {
		callers := map[string]bool{op.Caller: true}
		for _, invocation := range o.Operations {
			if v := invocation.Invocation; v != nil && v.Reply.DecisionID == id {
				callers[v.Caller] = true
			}
		}
		for caller := range callers {
			if caller == "" {
				continue
			}
			var sess *Session
			credential := caller
			if strings.HasPrefix(credential, "session:") {
				found, ok := a.sessions.Get(strings.TrimPrefix(credential, "session:"))
				if !ok {
					continue
				}
				sess = &found
				credential = ""
			}
			a.emitLoopEvent(owner, sessiontools.EventAgentKeyDecision, sess, id, credential, map[string]any{"decisionId": id, "status": op.Card.Status}, "agent-key-decision:"+agentKeyHash([]string{id, op.Card.Status, caller}))
		}
	}
}

// broadcastAgentKeyDecision 网页本人收完整卡；手机应用那份与列表接口一样只带约定字段。
func (a *App) broadcastAgentKeyDecision(ctx context.Context, owner string, view decisionView) bool {
	full, err := wire.NewFrame(wire.TypeDecisionUpdated, view)
	if err != nil {
		return false
	}
	// 认得逐笔确认的应用在卡上就能办，和网页本人一样收完整卡。
	a.hub.BroadcastFilteredConn(full, func(c *wsConn) bool {
		return c.decisionKinds && (c.userWeb || c.decisionApp && c.deviceConfirmCap) && c.actor == owner
	})
	for _, card := range a.webHandoffViews(ctx, owner, []decisionView{view}) {
		slim, err := wire.NewFrame(wire.TypeDecisionUpdated, card)
		if err != nil {
			return false
		}
		a.hub.BroadcastFilteredConn(slim, func(c *wsConn) bool {
			return c.decisionKinds && !c.userWeb && c.decisionApp && !c.deviceConfirmCap && c.actor == owner
		})
	}
	a.announceAppEvent(owner, "decision", view.ID)
	return true
}
func (a *App) getAgentKeyDecisionHTTP(c *gin.Context, owner, id string) {
	if !a.isUserWebSession(c) && !a.appOwner(c, scopeApprovalsRead) {
		c.JSON(http.StatusForbidden, gin.H{"error": "execution_denied"})
		return
	}
	a.writeAgentKeyDecision(c, owner, id)
}

func (a *App) writeAgentKeyDecision(c *gin.Context, owner, id string) {
	op, err := a.agentKeys.Decision(c.Request.Context(), owner, id)
	if err != nil {
		// 应用里 404 只表示没有这张卡；网页沿用原来的回应。
		if !errors.Is(err, errAgentKeyNotFound) && !a.isUserWebSession(c) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"decision": agentKeyDecisionView(op)})
}

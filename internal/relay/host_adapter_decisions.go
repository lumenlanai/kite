package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

func (h hostDecisions) DecisionViaOfRequest(c *gin.Context) string {
	return h.a.decisionViaOfRequest(c)
}

func (hostDecisions) NormalizeRelayChoice(d ext.AgentDecision, raw string, extensions ...ext.DecisionFamily) (string, error) {
	return normalizeRelayChoice(AgentDecision(d), raw, extensions...)
}

func (h hostDecisions) LookupReviewDecision(ctx context.Context, owner, id string) (ext.AgentDecision, bool, error) {
	a := h.a
	decision, found, err := a.decisions.GetDecision(ctx, owner, id)
	return ext.AgentDecision(decision), found, err
}

func (h hostDecisions) UpdatePending(ctx context.Context, owner, id, body string, options []string) (bool, error) {
	updated, err := h.a.decisions.UpdatePending(ctx, owner, id, body, options)
	if err != nil || !updated {
		return updated, err
	}
	row, found, err := h.a.decisions.GetDecision(ctx, owner, id)
	if err == nil && found && row.pending() {
		h.a.broadcastDecision(owner, row)
	}
	return updated, err
}

func (h hostDecisions) UpdatePendingIf(ctx context.Context, owner, id, oldBody, body string, options []string) (bool, error) {
	updated, err := h.a.decisions.UpdatePendingIf(ctx, owner, id, oldBody, body, options)
	if err != nil || !updated {
		return updated, err
	}
	row, found, err := h.a.decisions.GetDecision(ctx, owner, id)
	if err == nil && found && row.pending() {
		h.a.broadcastDecision(owner, row)
	}
	return updated, err
}

func (h hostDecisions) SettleReview(ctx context.Context, owner, id, status, answer, by, via string, audit *ext.AuditEntry, apply func(*sql.Tx, ext.AgentDecision) error) (ext.AgentDecision, bool, error) {
	a := h.a
	store, ok := a.decisions.(*mysqlAgentDecisionStore)
	if !ok {
		return ext.AgentDecision{}, false, errors.New("store_unavailable")
	}
	var decision AgentDecision
	changed := false
	settled := errors.New("container decision already settled")
	mutate := func(tx *sql.Tx) error {
		var err error
		decision, changed, err = store.resolveDecisionTx(ctx, tx, owner, id, status, answer, by, via, time.Now(), func(d AgentDecision) error {
			return apply(tx, ext.AgentDecision(d))
		})
		if err == nil && !changed && audit != nil {
			return settled
		}
		return err
	}
	var err error
	if audit != nil {
		err = identityAuditWithTransaction(ctx, a.audit, *audit, mutate)
	} else {
		var tx *sql.Tx
		tx, err = store.pg.db.BeginTx(ctx, nil)
		if err == nil {
			defer rollbackServerTx(tx)
			err = mutate(tx)
			if err == nil {
				err = tx.Commit()
			}
		}
	}
	if errors.Is(err, settled) {
		err = nil
	}
	return ext.AgentDecision(decision), changed, err
}

func (h hostDecisions) PendingOwnerDecisions(ctx context.Context, owner string) ([]ext.AgentDecision, error) {
	a := h.a
	if store, ok := a.decisions.(*mysqlAgentDecisionStore); ok {
		decisions, err := store.queryDecisions(ctx, "SELECT "+agentDecisionColumns+" FROM agent_decisions WHERE owner=? AND status=? ORDER BY created_at,id", owner, decisionPending)
		if err != nil || decisions == nil {
			return nil, err
		}
		out := make([]ext.AgentDecision, len(decisions))
		for i, decision := range decisions {
			out[i] = ext.AgentDecision(decision)
		}
		return out, nil
	}
	all, e := a.decisions.ListPendingDecisions(ctx, 0)
	if e != nil {
		return nil, e
	}
	out := []ext.AgentDecision{}
	for _, d := range all {
		if d.Owner == owner {
			out = append(out, ext.AgentDecision(d))
		}
	}
	return out, nil
}

func (h hostDecisions) DecisionViewOf(record ext.AgentDecision) (ext.DecisionProjection, error) {
	view := h.a.decisionViewOf(AgentDecision(record))
	payload, err := json.Marshal(view)
	if err != nil {
		return ext.DecisionProjection{}, err
	}
	return ext.DecisionProjection{ID: view.ID, CreatedAt: view.CreatedAt, Payload: payload}, nil
}

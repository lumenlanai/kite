package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Operation cards are ordinary decision cards; the operation call that owns
// them is linked through ops_call_decisions. Statements on the decision and
// session tables stay with the lane that owns those tables.

// lockOpsSessionTx serializes the per-session pending-card limit. A session
// that is not recorded yet has nothing to lock.
func lockOpsSessionTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE id=? FOR UPDATE", sessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func insertOpsDecisionCardTx(ctx context.Context, tx *sql.Tx, d AgentDecision) error {
	options, _ := json.Marshal(d.Options)
	_, err := tx.ExecContext(ctx, `INSERT INTO agent_decisions
		(id,owner,machine_id,session_id,asker_credential,asker_name,question,context_text,options_json,persistent,status,created_at,expires_at,task_id,intake_id)
		VALUES (?,?,'',?,?,'',?,?,?,?,?,?,?,?, '')`,
		d.ID, d.Owner, d.SessionID, d.AskerCredential, d.Question, d.Context, options, d.Persistent, d.Status, d.CreatedAt, d.ExpiresAt, d.TaskID)
	return err
}

const opsHasNoPendingCards = `EXISTS (SELECT 1 FROM ops_call_decisions WHERE call_id=ops_calls.id)
	AND NOT EXISTS (SELECT 1 FROM agent_decisions
		WHERE id IN (SELECT decision_id FROM ops_call_decisions WHERE call_id=ops_calls.id) AND status='pending')`

func pendingOpsApprovalTx(ctx context.Context, tx *sql.Tx, callID, actor string, now time.Time) (bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM agent_decisions
		WHERE id=(SELECT decision_id FROM ops_call_decisions WHERE call_id=? AND approver=?)
		AND owner=? AND status='pending' AND (expires_at IS NULL OR expires_at>?) FOR UPDATE`,
		callID, actor, actor, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// A card request supplies decisionID. The sweeper supplies callID and can
// settle the call only if it still has links and no pending cards.
func (a *App) withdrawOpsDecisionTx(ctx context.Context, decisionID, callID, actor, via string, asker *agentCredential) (AgentDecision, bool, error) {
	var decision AgentDecision
	if a.mcp == nil || a.mcp.store.db == nil {
		return decision, false, nil
	}
	var call opsCall
	var changed []string
	var linked, settled bool
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		if decisionID != "" {
			err := tx.QueryRowContext(ctx, "SELECT call_id FROM ops_call_decisions WHERE decision_id=?", decisionID).Scan(&callID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		linked = true
		var err error
		call, err = scanOpsCall(tx.QueryRowContext(ctx, "SELECT "+opsCallColumns+" FROM ops_calls WHERE id=? FOR UPDATE", callID))
		if err != nil {
			return err
		}
		ids, err := opsDecisionIDs(ctx, tx, callID)
		if err != nil || len(ids) == 0 {
			return err
		}
		cards, err := scanDecisionQuery(ctx, tx, "SELECT "+agentDecisionColumns+
			" FROM agent_decisions WHERE id IN ("+mcpSQLSlots(len(ids))+") ORDER BY id FOR UPDATE", opsDecisionArgs(ids)...)
		if err != nil {
			return err
		}
		if decisionID != "" {
			for _, card := range cards {
				if card.ID == decisionID {
					decision = card
					break
				}
			}
			if asker != nil {
				if decision.ID == "" || asker.ID == "" || call.Member != actor || !decisionAskedBy(*asker, decision) {
					return mcpFailure("not_asker", "")
				}
				if asker.Source == "lumenlanmcp" && !hasScope(asker.Scopes, "kite:mcp.operate") {
					return mcpFailure("not_asker", "")
				}
			} else if decision.ID == "" || decision.Owner != actor {
				return mcpFailure("ops_not_approver", "")
			}
		}
		if call.Status != "awaiting_confirmation" {
			return nil
		}
		now := time.Now().UTC()
		if call.ExpiresAt <= now.UnixMilli() {
			if decisionID != "" {
				return mcpFailure("ops_call_expired", "")
			}
			return nil
		}
		by := decisionByUser
		if asker != nil {
			by = decisionByAsker
		}
		var pending bool
		for _, card := range cards {
			if !card.pending() {
				continue
			}
			if decisionID == "" || asker == nil && card.ID != decisionID {
				pending = true
				continue
			}
			if card.ExpiresAt != nil && !card.ExpiresAt.After(now) {
				return mcpFailure("ops_call_expired", "")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET status=?, answer=NULL, resolved_by=?, resolved_via=?, resolved_at=?
				WHERE id=? AND status='pending'`, decisionWithdrawn, by, via, now, card.ID); err != nil {
				return err
			}
			changed = append(changed, card.ID)
			if card.ID == decisionID {
				decision.Status, decision.Answer = decisionWithdrawn, ""
				decision.ResolvedBy, decision.ResolvedVia, decision.ResolvedAt = by, via, &now
			}
		}
		if pending {
			return nil
		}
		call.Status, call.Code, call.FinishedAt = "rejected", "ops_call_withdrawn", now.UnixMilli()
		settled = true
		return settleOpsCall(ctx, tx, call, "awaiting_confirmation")
	})
	if err != nil {
		return AgentDecision{}, linked, err
	}
	ctx = context.WithoutCancel(ctx)
	if settled {
		a.logOpsCallToAction(ctx, call)
	}
	if len(changed) != 0 {
		a.emitOpsSettlement(ctx, call.ID, changed...)
	}
	return decision, linked, nil
}

// answerOpsDecisionCardsTx settles the pending cards of one call in the
// claiming transaction: the actor's card carries the answer, the other
// approvers' cards read "settled".
func answerOpsDecisionCardsTx(ctx context.Context, tx *sql.Tx, ids []string, actor, answer string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	args := append([]any{actor, answer, at}, opsDecisionArgs(ids)...)
	_, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET status='answered', answer=IF(owner=?,?,'settled'),
		resolved_by='user', resolved_via='web', resolved_at=?
		WHERE status='pending' AND id IN (`+mcpSQLSlots(len(ids))+`)`, args...)
	return err
}

func expireOpsDecisionCards(ctx context.Context, db *sql.DB, ids []string, at time.Time) {
	if len(ids) == 0 {
		return
	}
	args := append([]any{at}, opsDecisionArgs(ids)...)
	_, _ = db.ExecContext(ctx, `UPDATE agent_decisions SET status='expired', resolved_at=?
		WHERE status='pending' AND id IN (`+mcpSQLSlots(len(ids))+`)`, args...)
}

func opsDecisionArgs(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

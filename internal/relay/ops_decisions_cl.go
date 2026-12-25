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
		VALUES (?,?,'',?,?,?,?,?,?,?,?,?,?,?, '')`,
		d.ID, d.Owner, d.SessionID, d.AskerCredential, d.AskerName, d.Question, d.Context, options, d.Persistent, d.Status, d.CreatedAt, d.ExpiresAt, d.TaskID)
	return err
}

const opsHasNoPendingCards = "EXISTS (" + opsLinkedDecisionIDsSQL + ")" +
	" AND NOT EXISTS (SELECT 1 FROM agent_decisions WHERE id IN (" + opsLinkedDecisionIDsSQL + ") AND status='pending')"

func pendingOpsApprovalTx(ctx context.Context, tx *sql.Tx, decisionID, actor string, now time.Time) (bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM agent_decisions
		WHERE id=? AND owner=? AND status='pending' AND (expires_at IS NULL OR expires_at>?) FOR UPDATE`,
		decisionID, actor, now).Scan(&id)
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
		var err error
		if decisionID != "" {
			callID, err = opsCallForDecisionTx(ctx, tx, decisionID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		linked = true
		call, err = lockOpsCallTx(ctx, tx, callID)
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
		a.warnFlowWake(ctx, call)
	}
	if len(changed) != 0 {
		a.emitOpsSettlement(ctx, call.ID, changed...)
	}
	return decision, linked, nil
}

// withdrawOpsDecisionsInTx runs after the installation and service rows are
// locked. The caller posts the receipts after commit.
func withdrawOpsDecisionsInTx(ctx context.Context, tx *sql.Tx, serviceID, actor, via string) ([]opsCall, error) {
	calls, err := lockPendingOpsCallsTx(ctx, tx, serviceID)
	if err != nil {
		return nil, err
	}
	return withdrawOpsCallsTx(ctx, tx, calls, actor, via)
}

// withdrawAppOpsCallsTx does the same for what one application is waiting on,
// whichever service it asked.
func withdrawAppOpsCallsTx(ctx context.Context, tx *sql.Tx, installID, member, actor, via string) ([]opsCall, error) {
	calls, err := lockPendingAppOpsCallsTx(ctx, tx, installID, member)
	if err != nil {
		return nil, err
	}
	return withdrawOpsCallsTx(ctx, tx, calls, actor, via)
}

// withdrawOpsCallsTx rejects locked waiting calls and settles their cards.
func withdrawOpsCallsTx(ctx context.Context, tx *sql.Tx, calls []opsCall, actor, via string) ([]opsCall, error) {
	now := time.Now().UTC()
	for i := range calls {
		call := &calls[i]
		ids, err := opsDecisionIDs(ctx, tx, call.ID)
		if err != nil {
			return nil, err
		}
		if len(ids) != 0 {
			args := append([]any{decisionWithdrawn, decisionByUser, via, now}, opsDecisionArgs(ids)...)
			if _, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET status=?, answer=NULL,
				resolved_by=?, resolved_via=?, resolved_at=? WHERE status='pending' AND id IN (`+mcpSQLSlots(len(ids))+`)`, args...); err != nil {
				return nil, err
			}
		}
		call.Status, call.Code, call.FinishedAt = "rejected", "ops_call_withdrawn", now.UnixMilli()
		call.DecidedAt, call.DecidedBy = now.UnixMilli(), actor
		if err := settleOpsCall(ctx, tx, *call, "awaiting_confirmation"); err != nil {
			return nil, err
		}
	}
	return calls, nil
}

// postWithdrawnOpsCalls sends the receipts of withdrawn calls after commit.
func (a *App) postWithdrawnOpsCalls(ctx context.Context, calls []opsCall) {
	ctx = context.WithoutCancel(ctx)
	for _, call := range calls {
		a.logOpsCallToAction(ctx, call)
		a.emitOpsSettlement(ctx, call.ID)
		a.warnFlowWake(ctx, call)
	}
}

// withdrawFlowCardsTx takes back the cards still asking about a run's call that
// will not be sent.
func withdrawFlowCardsTx(ctx context.Context, tx *sql.Tx, callID string, at time.Time) error {
	ids, err := opsDecisionIDs(ctx, tx, callID)
	if err != nil || len(ids) == 0 {
		return err
	}
	args := append([]any{decisionWithdrawn, decisionByHost, "web", at}, opsDecisionArgs(ids)...)
	_, err = tx.ExecContext(ctx, `UPDATE agent_decisions SET status=?, answer=NULL, resolved_by=?, resolved_via=?, resolved_at=?
		WHERE status='pending' AND id IN (`+mcpSQLSlots(len(ids))+`)`, args...)
	return err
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

// resolveFlowCardTx ends a run's card if it is still open.
func resolveFlowCardTx(ctx context.Context, tx *sql.Tx, id, status, answer, by, via string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET status=?, answer=?, resolved_by=?, resolved_via=?, resolved_at=?
		WHERE id=? AND status='pending'`, status, sql.NullString{String: answer, Valid: answer != ""}, by, via, at, id)
	return err
}

// purgeFlowCardsTx drops the run cards of a user whose runs are being removed.
func purgeFlowCardsTx(ctx context.Context, tx *sql.Tx, owner string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM agent_decisions WHERE owner=? AND id LIKE 'fr\_%'`, owner)
	return err
}

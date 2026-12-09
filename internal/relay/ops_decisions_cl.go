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
		VALUES (?,?,'',?,'','',?,?,?,?,?,?,?,?, '')`,
		d.ID, d.Owner, d.SessionID, d.Question, d.Context, options, d.Persistent, d.Status, d.CreatedAt, d.ExpiresAt, d.TaskID)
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

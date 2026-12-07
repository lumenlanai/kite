package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var errMachineDecisionInvalid = errors.New(MachineIdentityInvalidConfirmation)

// lockedMachineDecision holds the frozen preview and persisted execution receipt.
type lockedMachineDecision struct {
	preview  string
	result   string
	executed bool
}

// lockMachineDecisionTx must be called in the same transaction as the
// operation and before any irreversible mutation. It serializes concurrent
// confirmations and checks the owner, expected kind, state, and expiry.
func lockMachineDecisionTx(ctx context.Context, tx *sql.Tx, owner, id, prefix string, now time.Time) (lockedMachineDecision, error) {
	if (prefix != "mr_" && prefix != "mg_") || !strings.HasPrefix(id, prefix) || len(id) == len(prefix) {
		return lockedMachineDecision{}, errMachineDecisionInvalid
	}
	var cardOwner, status string
	var preview, result sql.NullString
	var expiry sql.NullTime
	err := tx.QueryRowContext(ctx, "SELECT owner,status,context_text,answer,expires_at FROM agent_decisions WHERE id=? FOR UPDATE", id).Scan(&cardOwner, &status, &preview, &result, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedMachineDecision{}, errMachineDecisionInvalid
	}
	if err != nil {
		return lockedMachineDecision{}, err
	}
	if cardOwner != owner {
		return lockedMachineDecision{}, errMachineDecisionInvalid
	}
	// 卡的状态沿用待决项自己的取值：pending 在等本人，answered 已结清（执行或拒绝）。
	if status == decisionAnswered {
		var receipt struct {
			Rejected bool `json:"rejected"`
		}
		if !result.Valid || result.String == "" || json.Unmarshal([]byte(result.String), &receipt) != nil || receipt.Rejected {
			return lockedMachineDecision{}, errMachineDecisionInvalid
		}
		return lockedMachineDecision{preview: preview.String, result: result.String, executed: true}, nil
	}
	if status != decisionPending || !preview.Valid || preview.String == "" || !expiry.Valid || !now.Before(expiry.Time) {
		return lockedMachineDecision{}, errMachineDecisionInvalid
	}
	return lockedMachineDecision{preview: preview.String}, nil
}

func executeMachineDecisionTx(ctx context.Context, tx *sql.Tx, owner, id, result string, now time.Time) error {
	if result == "" {
		return errMachineDecisionInvalid
	}
	r, err := tx.ExecContext(ctx, "UPDATE agent_decisions SET status='answered',answer=?,resolved_by='user',resolved_via='machine_identity',resolved_at=? WHERE owner=? AND id=? AND status='pending' AND expires_at>?", result, now.UTC(), owner, id, now.UTC())
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errMachineDecisionInvalid
	}
	return nil
}

package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/kit/digest"
)

type actionCriteriaSnapshot struct{ GovernanceJSON, CriteriaHash string }

// Criteria writers lock the task before changing rows. Recheck the captured
// local criteria under that same lock so a concurrent edit cannot slip between
// the service-level closure check and the terminal update.
func (s *mysqlAgentTaskStore) endTaskWithCriteriaSnapshot(ctx context.Context, owner, id string, end AgentTaskEnd) (AgentTask, bool, error) {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentTask{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	t, err := s.readTaskTransactionCA2(ctx, tx, owner, id, true, false)
	if err != nil {
		return AgentTask{}, false, err
	}
	if t.Owner != owner {
		return AgentTask{}, false, sql.ErrNoRows
	}
	if t.EndedAt != nil {
		return t, false, nil
	}
	if t.GovernanceJSON != end.CriteriaSnapshot.GovernanceJSON {
		return t, false, errDossierConflict
	}
	cs, err := listCriteriaQ(ctx, tx, owner, id, " FOR UPDATE")
	if err != nil {
		return t, false, err
	}
	if digest.JSON(cs) != end.CriteriaSnapshot.CriteriaHash {
		return t, false, errDossierConflict
	}
	err = s.updateCriteriaEndedTaskCA2(ctx, tx, owner, id, end)
	if err != nil {
		return t, false, err
	}
	t, err = s.readTaskTransactionCA2(ctx, tx, owner, id, false, false)
	if err != nil {
		return t, false, err
	}
	if err = tx.Commit(); err != nil {
		return t, false, err
	}
	return t, true, nil
}

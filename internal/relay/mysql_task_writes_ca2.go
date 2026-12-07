package relay

import (
	"context"
	"database/sql"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func (s *mysqlActionDossierStore) putDocWriteCA2(ctx context.Context, p ActionDocPut) (ActionDoc, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, p.TaskID, func(ctx context.Context) (ActionDoc, error) { return s.rawPutDocCA2(ctx, p) })
}
func (s *mysqlActionDossierStore) upsertRefWriteCA2(ctx context.Context, r ActionRef) error {
	return s.writeCA2(ctx, r.TaskID, func(ctx context.Context) error { return s.rawUpsertRefCA2(ctx, r) })
}
func (s *mysqlActionDossierStore) upsertLaneWriteCA2(ctx context.Context, l ActionLane) (ActionLane, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, l.TaskID, func(ctx context.Context) (ActionLane, error) { return s.rawUpsertLaneCA2(ctx, l) })
}
func (s *mysqlActionDossierStore) applyCriteriaWriteCA2(ctx context.Context, in CriteriaApply) (CriteriaApplyResult, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, in.TaskID, func(ctx context.Context) (CriteriaApplyResult, error) { return s.rawApplyCriteriaCA2(ctx, in) })
}
func (s *mysqlActionDossierStore) setTodoStateWriteCA2(ctx context.Context, in TodoStateChange) (TodoStateResult, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, in.TaskID, func(ctx context.Context) (TodoStateResult, error) { return s.rawSetTodoStateCA2(ctx, in) })
}
func (s *mysqlActionDossierStore) addTodoReplyWriteCA2(ctx context.Context, in TodoReplyAdd) (TodoReplyResult, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, in.TaskID, func(ctx context.Context) (TodoReplyResult, error) { return s.rawAddTodoReplyCA2(ctx, in) })
}
func (s *mysqlActionDossierStore) setTodoReplyDeliveryWriteCA2(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) error {
	return s.writeCA2(ctx, taskID, func(ctx context.Context) error {
		return s.rawSetTodoReplyDeliveryCA2(ctx, owner, taskID, replyID, delivery, noticeID)
	})
}
func (s *mysqlActionDossierStore) writeActionRecordWriteCA2(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, in.Record.TaskID, func(ctx context.Context) (ActionWorkRecord, error) { return s.rawWriteActionRecordCA2(ctx, in) })
}
func (s *mysqlActionDossierStore) createCriteriaProposalWriteCA2(ctx context.Context, in CriteriaProposalCreate) (CriteriaProposalCreateResult, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, in.TaskID, func(ctx context.Context) (CriteriaProposalCreateResult, error) {
		return s.rawCreateCriteriaProposalCA2(ctx, in)
	})
}
func (s *mysqlActionDossierStore) recordLaneFactWriteCA2(ctx context.Context, f LaneFact) (ActionLane, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, f.TaskID, func(ctx context.Context) (ActionLane, error) { return s.rawRecordLaneFactCA2(ctx, f) })
}
func (s *mysqlActionDossierStore) ensureActionTodoWriteCA2(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (ActionTodo, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, todo.TaskID, func(ctx context.Context) (ActionTodo, error) { return s.rawEnsureActionTodoCA2(ctx, todo, key) })
}
func (s *mysqlActionDossierStore) removeDependencyWriteCA2(ctx context.Context, owner, taskID, depID string) (bool, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, taskID, func(ctx context.Context) (bool, error) { return s.rawRemoveDependencyCA2(ctx, owner, taskID, depID) })
}
func (s *mysqlActionDossierStore) addDependencyWriteCA2(ctx context.Context, d ActionDependency) (row ActionDependency, changed bool, err error) {
	err = s.writeCA2(ctx, d.TaskID, func(ctx context.Context) error { row, changed, err = s.rawAddDependencyCA2(ctx, d); return err })
	return
}
func (s *mysqlActionDossierStore) resolveCriteriaProposalWriteCA2(ctx context.Context, in CriteriaProposalResolve, peek CriteriaProposal) (CriteriaProposalResolveResult, error) {
	return writeTaskResultCA2(ctx, &s.ca2TaskBinding, peek.TaskID, func(ctx context.Context) (CriteriaProposalResolveResult, error) {
		return s.rawResolveCriteriaProposalCA2(ctx, in, peek)
	})
}
func writeTaskResultCA2[V any](ctx context.Context, b *ca2TaskBinding, id string, fn func(context.Context) (V, error)) (out V, err error) {
	err = b.writeCA2(ctx, id, func(ctx context.Context) error { out, err = fn(ctx); return err })
	return
}
func newMysqlDossierStoreCA2(pg *MySQLStore) *mysqlActionDossierStore {
	tasks := newMysqlAgentTaskStoreCA2(pg)
	return &mysqlActionDossierStore{
		pg:             pg,
		ca2TaskBinding: tasks.ca2TaskBinding,
		robinSyncLabel: (sessiontools.TextOverlay{}).Unit("eco.rt.robin_sync.log", nil),
	}
}
func (a *App) bindDossierTaskCA2() {
	if d, ok := a.dossier.(*memActionDossierStore); ok {
		d.decisions, d.views = a.decisions, a.views
	}
	if d, ok := a.dossier.(*mysqlActionDossierStore); ok {
		if tasks, ok := a.tasks.(*mysqlAgentTaskStore); ok {
			d.ca2TaskBinding = tasks.ca2TaskBinding
		} else {
			d.bindTaskQueriesCA2(a.cache, d.pg.db)
			d.entity = a.taskEntity
		}
	}
}
func readTaskFreshCA2(ctx context.Context, tx *sql.Tx, owner, id string, lock, codename bool) (AgentTask, error) {
	binding := taskQueryBindingCA2(ctx)
	return binding.readTaskTransactionCA2(ctx, tx, owner, id, lock, codename)
}

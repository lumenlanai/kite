package relay

import (
	"context"

	"github.com/lumenlanai/kite/relay/cache"
)

type infCA2State struct {
	trafficBook *ca2TrafficLedgers
	auditMerged *auditMergedCache
	taskEntity  *cache.Entity[string, agentTaskView]
}

func (s *infCA2State) init(a *App) error {
	a.TaskEntity()
	a.actionGrants.bindApprovalsCA2(a.cache)
	bindPurposeRepoCA2(a.purposes.repo, a.cache)
	bindRuleRepoCA2(a.rules, a.cache)
	return nil
}

type agentTaskView = AgentTask

// TaskEntity is the frozen read facade used by SAQ and the task store writers.
func (a *App) TaskEntity() *cache.Entity[string, agentTaskView] {
	a.infMu.Lock()
	defer a.infMu.Unlock()
	if a.taskEntity == nil {
		load := func(ctx context.Context, id string) (AgentTask, bool, error) {
			if source, ok := ctx.Value(ca2TaskReadSourceKey{}).(ca2TaskLoader); ok {
				return source(ctx, id)
			}
			switch st := a.tasks.(type) {
			case *mysqlAgentTaskStore:
				return st.loadTaskCA2(ctx, id)
			case *memAgentTaskStore:
				return st.loadTaskCA2(ctx, id)
			default:
				if a.tasks == nil {
					return AgentTask{}, false, nil
				}
				return a.tasks.GetTask(context.WithValue(ctx, ca2TaskSourceKey{}, true), id)
			}
		}
		a.taskEntity = cache.NewEntity(a.cache, cache.EntitySpec[string, agentTaskView]{
			Name: "agent.tasks", Table: "agent_tasks", MaxEntries: 4096,
			Owner: ca2OwnerLookup(a.cache, "agent.tasks.owner", "agent_tasks", load, func(row AgentTask) string { return row.Owner }), Load: load,
		})
		switch st := a.tasks.(type) {
		case *mysqlAgentTaskStore:
			st.bindTaskQueriesCA2(a.cache, st.pg.db)
			st.entity = a.taskEntity
			st.bindOwnerIDsCA2(a.cache, st.ownerTaskIDsCA2)
		case *memAgentTaskStore:
			st.entity = a.taskEntity
			st.bindOwnerIDsCA2(a.cache, st.ownerTaskIDsCA2)
		}
		a.bindSessionTaskEntityCA2()
		a.bindDossierTaskCA2()
	}
	return a.taskEntity
}

func (a *App) invalidateTaskCA2(id string) { a.TaskEntity().Invalidate(id) }

func newInfCA2State() infCA2State {
	return infCA2State{auditMerged: newAuditMergedCache()}
}

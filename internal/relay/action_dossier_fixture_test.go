package relay

import (
	"context"
	"errors"
	"strconv"
	"time"
)

// Legacy fixtures exercise the same batch transaction as production writes.
func dossierFixtureTasks(s ActionDossierStore) AgentTaskStore {
	switch d := s.(type) {
	case *memActionDossierStore:
		return d.tasks
	case *mysqlActionDossierStore:
		return newMysqlAgentTaskStoreCA2(d.pg)
	default:
		panic("fixture dossier store must expose its task store")
	}
}
func upsertTodoForTest(ctx context.Context, s ActionDossierStore, td ActionTodo) (ActionTodo, bool, error) {
	out, err := s.ApplyDossierBatch(ctx, dossierFixtureTasks(s), td.Owner, td.TaskID, dossierBatch{Todos: []ActionTodo{td}, Now: time.Now(), Writer: "test"})
	if err != nil {
		if errors.Is(err, errTodoNotFound) {
			return ActionTodo{}, false, nil
		}
		return ActionTodo{}, false, err
	}
	if td.ID == 0 {
		for _, object := range out.Objects {
			if object.Object != "todo" {
				continue
			}
			td.ID, err = strconv.ParseInt(object.Key, 10, 64)
			if err != nil || td.ID <= 0 {
				return ActionTodo{}, false, errors.New("invalid created todo ID in batch result")
			}
			break
		}
		if td.ID == 0 {
			return ActionTodo{}, false, errors.New("created todo missing from batch result")
		}
	}
	return s.GetTodo(ctx, td.Owner, td.TaskID, td.ID)
}

package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

func (a *App) trashJobSB() schedule.Job {
	return sbSpec("sb.storage.files", 5*time.Second, schedule.Budget{Reads: 2000, Writes: 6000, Tx: 1200, RowsWritten: 24000}, func(ctx context.Context) (bool, error) {
		if a.storage == nil {
			return false, nil
		}
		ready, err := sbExists(ctx, a.storage.db, `SELECT EXISTS(SELECT 1 FROM storage_cleanup_tickets WHERE confirmed_by=owner AND state IN ('confirmed','executing','partially_failed','failed') AND updated_at<=? LIMIT 1)`, time.Now().UTC())
		if err != nil || ready {
			return ready, err
		}
		for _, table := range a.storage.expiryTables() {
			ready, err = sbExists(ctx, a.storage.db, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE state IN ('trashed','purging') AND purge_after<=? LIMIT 1)", time.Now().UTC())
			if err != nil || ready {
				return ready, err
			}
		}
		return false, nil
	}, sbErrorRun(func(ctx context.Context) error { return a.storage.storageFilesRound(ctx, time.Now().UTC()) }))
}

type referenceTaskSB struct{ owner, id string }

func (a *App) loadReferenceCandidatesSB(ctx context.Context, _ struct{}) ([]referenceTaskSB, bool, error) {
	if a.storage == nil {
		return nil, false, nil
	}
	refs, err := storageReferenceCandidatesCA2(ctx, a.storage.connection(ctx))
	if err != nil {
		return nil, false, err
	}
	var tasks []referenceTaskSB
	for _, ref := range refs {
		tasks = append(tasks, referenceTaskSB{owner: ref.Owner, id: ref.ID})
	}
	return tasks, len(tasks) > 0, nil
}
func (a *App) backfillStorageRefsSB(ctx context.Context) error {
	tasks, _, err := a.refsCandidatesSB.Get(ctx, struct{}{})
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if err = a.storage.backfillStorageTaskRefs(ctx, t.owner, t.id); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) trashRefsJobSB() schedule.Job {
	return sbSpec("sb.storage.refs", 5*time.Second, schedule.Budget{Reads: 600, Writes: 6000, Tx: 1200, RowsWritten: 12000}, func(ctx context.Context) (bool, error) {
		if a.storage == nil {
			return false, nil
		}
		_, found, err := a.refsCandidatesSB.Get(ctx, struct{}{})
		return found, err
	}, sbErrorRun(a.backfillStorageRefsSB))
}

package relay

import (
	"context"
	"database/sql"
	"time"

	"go.uber.org/zap"
)

func (a *App) retainBots(ctx context.Context) {
	if a.bots == nil {
		return
	}
	now := a.botNow()
	runsBefore, botsBefore := now.AddDate(0, 0, -90), now.AddDate(0, 0, -30)
	if a.bots.db == nil {
		a.bots.mu.Lock()
		defer a.bots.mu.Unlock()
		for id, run := range a.bots.runs {
			b := a.bots.bots[run.BotID]
			if run.CreatedAt.Before(runsBefore) || b.DeletedAt != nil && b.DeletedAt.Before(botsBefore) {
				delete(a.bots.runs, id)
			}
		}
		for id, b := range a.bots.bots {
			if b.DeletedAt != nil && b.DeletedAt.Before(botsBefore) {
				delete(a.bots.bots, id)
				for key := range a.bots.months {
					if key[0] == id {
						delete(a.bots.months, key)
					}
				}
			}
		}
		return
	}
	for {
		rows, err := groupSQLRows(a.bots.db, ctx, scanBotRun, "SELECT "+botRunColumns+
			" FROM kite_bot_runs WHERE state IN ('done','failed','skipped','missed') AND "+
			"(created_at<? OR EXISTS (SELECT 1 FROM kite_bots AS b WHERE b.owner=kite_bot_runs.owner AND b.bot_id=kite_bot_runs.bot_id AND b.deleted_at<?)) "+
			"ORDER BY created_at,run_id LIMIT 100", runsBefore, botsBefore)
		if err != nil {
			a.log.Warn("automation run retention failed", zap.Error(err))
			return
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			if r.ResultRef != "" && a.groupObjects != nil && a.groupObjects.store != nil {
				if err := a.groupObjects.store.Delete(ctx, botResultKey(r)); err != nil {
					a.log.Warn("automation result retention failed", zap.Error(err))
					return
				}
			}
			if _, err := a.bots.db.ExecContext(ctx, "DELETE FROM kite_bot_runs WHERE owner=? AND run_id=?", r.Owner, r.RunID); err != nil {
				a.log.Warn("automation run deletion failed", zap.Error(err))
				return
			}
		}
	}
	rows, err := groupSQLRows(a.bots.db, ctx, scanBot, "SELECT "+botColumns+
		" FROM kite_bots WHERE deleted_at<? AND NOT EXISTS (SELECT 1 FROM kite_bot_runs AS r WHERE r.owner=kite_bots.owner AND r.bot_id=kite_bots.bot_id)"+
		" ORDER BY deleted_at,bot_id LIMIT 100", botsBefore)
	if err != nil {
		a.log.Warn("automation retention failed", zap.Error(err))
		return
	}
	for _, b := range rows {
		if err := a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
			if _, err := a.bots.bot(ctx, tx, b.Owner, b.BotID, true); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM kite_bot_months WHERE owner=? AND bot_id=?", b.Owner, b.BotID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "DELETE FROM kite_bots WHERE owner=? AND bot_id=? AND deleted_at<?", b.Owner, b.BotID, botsBefore)
			return err
		}); err != nil {
			a.log.Warn("automation deletion failed", zap.Error(err))
			return
		}
	}
	_, _ = a.bots.db.ExecContext(ctx, "DELETE FROM direct_resource_claims WHERE LEFT(delegated_task_id,4)='bot:' AND lease_until<=? LIMIT 100", now)
}

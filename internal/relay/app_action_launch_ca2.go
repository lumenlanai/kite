package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lumenlanai/kite/ext"
)

// activateAppLaunchDraftCA2 runs under the preview repository's transaction.
func activateAppLaunchDraftCA2(ctx context.Context, tx *sql.Tx, owner, client, taskID string) error {
	var drafts int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_tasks WHERE owner=? AND state='draft' AND deleted_at IS NULL AND ended_at IS NULL AND launch_pending=FALSE FOR UPDATE`, owner).Scan(&drafts); err != nil {
		return err
	}
	if drafts >= ext.ActionDraftLimit {
		return ext.ErrDraftLimit
	}
	res, err := tx.ExecContext(ctx, `UPDATE agent_tasks SET launch_pending=FALSE WHERE id=? AND owner=? AND BINARY owner=BINARY ? AND launch_client=? AND BINARY launch_client=BINARY ? AND launch_pending=TRUE AND state='draft' AND deleted_at IS NULL`, taskID, owner, owner, client, client)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("preview_unavailable")
	}
	return nil
}

package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/relay/schedule"
)

func sbExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error) {
	return schedule.ProbeExists(ctx, db, query, args...)
}

func sbErrorRun(fn func(context.Context) error) schedule.RunFunc {
	return schedule.RunError(fn)
}

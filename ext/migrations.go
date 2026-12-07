package ext

import (
	"context"
	"database/sql"

	"go.uber.org/zap"
)

type MigrationCallback func(ctx context.Context, db *sql.DB, log *zap.Logger) error

type MigrationCallbackProvider interface {
	MigrationCallbacks() map[string]MigrationCallback
}

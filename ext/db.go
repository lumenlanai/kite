package ext

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"
)

// RollbackServerTx releases a transaction and records unexpected rollback errors.
func RollbackServerTx(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		zap.L().Warn("server transaction rollback failed", zap.Error(err))
	}
}

type DBPool struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// OpenedDatabase owns the opened database pool and its migration lock connection.
type OpenedDatabase interface {
	SQLConnection
	Close()
}

// DB exposes relay database operations to plugins.
type DB interface {
	SQLConnection
	WithCacheFill(ctx context.Context, entity string) context.Context
	WithCacheAudit(ctx context.Context, entity string) context.Context
	WithCrossCut(ctx context.Context, file string, kind DBPolicyCrossKind) context.Context
	RollbackServerTx(*sql.Tx)
	WorkspaceRepoFingerprint(ctx context.Context, owner, machineID, workspace string) (string, error)
}

type DBPolicyCrossKind string

const (
	DBPolicyCrossPurge       DBPolicyCrossKind = "purge"
	DBPolicyCrossMerge       DBPolicyCrossKind = "merge"
	DBPolicyCrossMigration   DBPolicyCrossKind = "migration"
	DBPolicyCrossSchemaCheck DBPolicyCrossKind = "schema-check"
	DBPolicyCrossRead        DBPolicyCrossKind = "read"
)

// SQLConnection supplies the pool shared by a plugin's repositories.
type SQLConnection interface {
	SqlDB() *sql.DB
}

type SQLRowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type SQLQueryer interface {
	SQLRowQueryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

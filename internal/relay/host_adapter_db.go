package relay

import (
	"context"
	"database/sql"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type hostDB struct{ a *App }

func (hostDB) WithCacheFill(ctx context.Context, entity string) context.Context {
	return dbpolicy.WithCacheFill(ctx, entity)
}

func (hostDB) WithCacheAudit(ctx context.Context, entity string) context.Context {
	return dbpolicy.WithCacheAudit(ctx, entity)
}

func (hostDB) WithCrossCut(ctx context.Context, file string, kind ext.DBPolicyCrossKind) context.Context {
	return dbpolicy.WithCrossCut(ctx, file, dbpolicy.CrossKind(kind))
}

func (hostDB) RollbackServerTx(tx *sql.Tx) {
	rollbackServerTx(tx)
}

func (h hostDB) SqlDB() *sql.DB {
	return h.a.sqlDB()
}

func (h hostDB) WorkspaceRepoFingerprint(ctx context.Context, owner, machineID, workspace string) (string, error) {
	return h.a.workspaceRepoFingerprint(ctx, owner, machineID, workspace)
}

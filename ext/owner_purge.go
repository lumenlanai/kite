package ext

import (
	"context"
	"database/sql"
)

type AccountCacheWriter func(context.Context, string, func(context.Context) error) error

// OwnerPurge applies the existing relay cleanup operations during account deletion.
type OwnerPurge interface {
	PurgeAccountStorage(ctx context.Context, db *sql.DB, owner string) (images, documents int, err error)
	SendAuditAlert(AuditEntry, string)
	DisconnectOwnerStreams(owner string)
	DisconnectMachineStreams(id string)
	PreserveAccountRestartAudits(ctx context.Context, db *sql.DB, owner string, machines []string) error
	DeleteOwnerRuntime(ctx context.Context, actor string) error
	DeleteMemoryMachines(ids []string) (machines, sessions int, err error)
	DeleteOwnerArchives(ctx context.Context, actor string) (archives int, err error)
	DeleteOwnerActions(ctx context.Context, actor string) error
	DeleteOwnerEventSeals(ctx context.Context, actor string) error
	MachineSessionIDs(ids []string) []string
	PurgeResidentOwner(ctx context.Context, owner string, machines []string) error
	OwnerSessionIDs(owner string) []string
	OwnerArchives(ctx context.Context, owner string) ([]SessionArchive, error)
	ArchiveBackend() string
	DeleteArchiveObject(ctx context.Context, key string) error
	RemoveOwnerMachineTokens(id string) (bool, error)
	LockRestartResultCtx(ctx context.Context, id string) (func(), error)
	PurgeTrafficMachinesCA2(ids []string)
	WriteAccountCachesCA2(ctx context.Context, owner string, ownerWriters []AccountCacheWriter, fn func(context.Context) error) error
	WriteAccountAuthorizationCA1(ctx context.Context, owner string, fn func(context.Context) error) error
	WriteSharesSB(ctx context.Context, fn func(context.Context) error) error
	PrepareDurableOwnerPurge(ctx context.Context, db *sql.DB, machines, sessionIDs []string) error
	DeleteRevokedOwnerState(owner string, machineIDs, sessionIDs []string) (machines, sessions int, err error)
}

package ext

import (
	"context"
	"database/sql"
	"time"
)

type QueryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type Queryer interface {
	QueryRower
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type StorageConnection interface {
	Queryer
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

type StorageHead struct {
	Bytes   int64
	ETag    string
	Present bool
}

// TrashStore binds producer work to the core ticket store and its lock scopes.
type TrashStore struct {
	StorageUtilities
	ObserveProbeAttempt func(context.Context) (context.Context, func(string))
	ReadCache           Store
	DB                  *sql.DB
	Archive             ArchiveStore
	Bucket              string
	Connection          func(context.Context) StorageConnection
	MaintenanceLock     func(context.Context, string, func(context.Context) error) (bool, error)
	WithObjectLock      func(context.Context, string, func(context.Context) error) error
	FileAudit           func(context.Context, *sql.Tx, string, string, string, string, string) error
	ArchiveItems        func(context.Context, Queryer, string, string, ...any) ([]StorageFileItem, error)
	ArchiveFile         func(context.Context, string, string) (string, string, error)
	ReadObject          func(context.Context, string, string, StorageArgs) (any, error)
	ExecuteTicket       func(context.Context, string, string, time.Time) error
	SaveResults         func(context.Context, StorageCleanup, []StorageCleanupResult, time.Time) error
	DeleteClaimedObject func(context.Context, string, string, ...StorageHead) error
	PurgeDBImages       func(context.Context, string, string) (int, error)
	InstallKinds        func(*TrashExtensions, map[string]TrashKind)
	InstallExtras       func(StorageExtras)
}

// StorageUtilities are shared storage operations that also work before App startup.
type StorageUtilities interface {
	ArchiveUserID(owner string) string
	EnsureStorageAccountTx(ctx context.Context, tx *sql.Tx, owner string) error
	RecordStorageTx(ctx context.Context, tx *sql.Tx, event StorageEvent) error
	StorageActualDeletedTx(ctx context.Context, tx *sql.Tx, registry, owner string, earliestDeleted time.Time) error
	StorageCleanupRetryDelay(attempt int) time.Duration
	StorageDocEvent(doc ActionDocPut, version int) StorageEvent
	StorageEventForKey(bucket, key string) (StorageEvent, error)
	StorageFailResult(*StorageCleanupResult, time.Time, error)
	StorageFileCode(err error) string
	StorageFileLock(ctx context.Context, tx *sql.Tx, owner string) error
	StorageImageEvent(image ActionImage) StorageEvent
	StorageItemKey(StorageFileItem) string
	StorageKeyReplay(ctx context.Context, tx *sql.Tx, owner, op, key string, args any, out any) (bool, error)
	StorageKeySave(ctx context.Context, tx *sql.Tx, owner, op, key string, args, out any) error
	StorageNewID(prefix string) string
	StoragePlatformData(raw []byte) []byte
	StoragePurgeHash(owner, key string) string
	StorageRetryNever() time.Time
	StorageTaskVersions(ctx context.Context, query Queryer, owner string, sizes bool) ([]StorageTaskVersionCA2, error)
	ReviewReadURL(ctx context.Context, store ArchiveStore, key string, until time.Time) (string, error)
	ReviewWriteURL(ctx context.Context, store ArchiveStore, key, contentType string, until time.Time) (string, error)
}

type TrashExtensions struct {
	FreedBytes        func(context.Context, QueryRower, StorageCleanup, StorageFileItem) (int64, error)
	DeerlightUploads  func(context.Context, string) ([]StorageFileItem, error)
	ArchiveInventory  func(context.Context, Queryer, string, []string) (map[string]StorageObjectPreview, error)
	ArchiveRetired    func(context.Context, *sql.Tx, string, string) (bool, error)
	PurgeObject       func(context.Context, string, string, ...StorageHead) error
	DocumentRemoved   func(context.Context, *sql.Tx, ActionDocPut, int, time.Time) error
	ListSystemObjects func(context.Context, string, string, string) ([]StorageListFile, error)
	ListCustom        func(context.Context, string, StorageListRequest, string, string, *StorageFilePage, *[]StorageListFile) error
}

type TrashKind struct {
	SelectItems       func(context.Context, *sql.Tx, string, StorageSelection, string, map[string]StorageFileItem) ([]StorageFileItem, error)
	Stage             func(context.Context, *sql.Tx, string, string, StorageFileItem) error
	Trash             func(context.Context, *sql.Tx, string, string, StorageFileItem) error
	Restore           func(context.Context, *sql.Tx, string, string, map[string]bool) error
	PurgeLocked       func(context.Context, *sql.Tx, string, string, StorageFileItem) error
	PurgeExternal     func(context.Context, StorageCleanup, StorageFileItem) error
	ReconcileExternal func(context.Context, StorageCleanup, StorageFileItem, *StorageCleanupResult) error
	Execute           func(context.Context, StorageCleanup, StorageFileItem, []StorageCleanupResult, int, time.Time) (StorageCleanupResult, error)
	Schedule          func(context.Context, string, string, string, StorageCleanupResult) error
}

type StorageExtras struct {
	ExternalRefs      func(context.Context, string, []StorageSelection) (map[string][]StorageFileRef, bool)
	PlatformOperation func(context.Context, string, string, StorageArgs) (any, error)
	StartJobs         func(context.Context)
}

type ArchiveStorageInstaller interface {
	InstallArchiveStorage(Host, TrashStore) ArchiveStore
}

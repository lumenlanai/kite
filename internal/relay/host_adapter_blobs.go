package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

func (p *trashStore) StorageBindings() ext.TrashStore {
	return ext.TrashStore{
		StorageUtilities:    hostBlobs{},
		ObserveProbeAttempt: observeStorageProbeAttempt,
		ReadCache:           hostStore{},
		DB:                  p.db, Archive: p.store, Bucket: p.bucket,
		Connection: p.connection, MaintenanceLock: p.maintenanceLock, WithObjectLock: p.withObjectLock,
		FileAudit: p.fileAudit, ArchiveItems: p.storageArchiveItems, ArchiveFile: p.archiveFile, ReadObject: p.readObject,
		ExecuteTicket: p.executeStorageTicketAt, SaveResults: p.storageSaveResults,
		DeleteClaimedObject: func(ctx context.Context, hash, key string, expected ...ext.StorageHead) error {
			heads := make([]storageHead, len(expected))
			for i, head := range expected {
				heads[i] = storageHead(head)
			}
			return p.deleteClaimedObject(ctx, hash, key, heads...)
		},
		PurgeDBImages: p.purgeDBImages,
		InstallKinds: func(extensions *ext.TrashExtensions, handlers map[string]ext.TrashKind) {
			p.kinds, p.handlers = extensions, handlers
		},
		InstallExtras: func(extras ext.StorageExtras) {
			p.externalRefs, p.platformOperation, p.startExtraJobs = extras.ExternalRefs, extras.PlatformOperation, extras.StartJobs
		},
	}
}

func (hostBlobs) StorageFailResult(result *ext.StorageCleanupResult, now time.Time, err error) {
	storageFailResult(result, now, err)
}

func (hostBlobs) StorageRetryNever() time.Time { return storageRetryNever }

func (hostBlobs) StorageTaskVersions(ctx context.Context, query ext.Queryer, owner string, sizes bool) ([]ext.StorageTaskVersionCA2, error) {
	return storageTaskVersionsCA2(ctx, query, owner, sizes)
}

func (*App) PurgeAccountStorage(ctx context.Context, db *sql.DB, owner string) (int, int, error) {
	store := &trashStore{db: db}
	images, err := store.purgeDBImages(ctx, owner, "")
	if err != nil {
		return 0, 0, err
	}
	documents, err := store.purgeDBDocs(ctx, owner)
	return images, documents, err
}

func extStorageHeads(expected []storageHead) []ext.StorageHead {
	heads := make([]ext.StorageHead, len(expected))
	for i, head := range expected {
		heads[i] = ext.StorageHead(head)
	}
	return heads
}

func (h hostBlobs) ActorRateLimit() gin.HandlerFunc { return rateLimitByActor(h.a.blobActorLimiter) }

func (h hostBlobs) ArchiveStore() ext.ArchiveStore { return h.a.archiveStore }

func (h hostBlobs) GetStorageCleanupJob(ctx context.Context, owner, id string) (string, *ext.StorageCleanupJob, error) {
	if err := h.a.storageReady(); err != nil {
		return "", nil, err
	}
	ticket, err := h.a.storage.getStorageCleanup(ctx, owner, id)
	return ticket.ID, ticket.Job, err
}

func (hostBlobs) ReviewReadURL(ctx context.Context, store ext.ArchiveStore, key string, until time.Time) (string, error) {
	return reviewReadURL(ctx, store, key, until)
}

func (hostBlobs) ReviewWriteURL(ctx context.Context, store ext.ArchiveStore, key, contentType string, until time.Time) (string, error) {
	return reviewWriteURL(ctx, store, key, contentType, until)
}

func (h hostBlobs) QueryTrafficByOwner(ctx context.Context, period, owner string) ([]ext.TrafficUsageRow, error) {
	return h.a.queryTrafficByOwner(ctx, period, owner)
}

func (h hostBlobs) AnswerStorageDecision(c *gin.Context) {
	h.a.answerStorageDecision(c)
}

func (h hostBlobs) OwnsMachineStrictChecked(actor, machineID string) (bool, error) {
	return h.a.ownsMachineStrictChecked(actor, machineID)
}

func (h hostBlobs) PrepareSessionsForPurgeLocked(ctx context.Context, machineID, code string) error {
	return h.a.prepareSessionsForPurgeLocked(ctx, machineID, code)
}

func (h hostBlobs) StorageReady() error {
	return h.a.storageReady()
}

func (h hostBlobs) ArchiveUserID(owner string) string {
	return archiveUserID(owner)
}

func (h hostBlobs) EnsureStorageAccountTx(ctx context.Context, tx *sql.Tx, owner string) error {
	return ensureStorageAccountTx(ctx, tx, owner)
}

func (h hostBlobs) FileXferKey(userID, nonce string) string {
	return fileXferKey(userID, nonce)
}

func (h hostBlobs) IsCodexSyntheticUser(text string) bool {
	return isCodexSyntheticUser(text)
}

func (h hostBlobs) ItoaSmall(n int) string {
	return itoaSmall(n)
}

func (h hostBlobs) RawString(raw json.RawMessage) string {
	return rawString(raw)
}

func (h hostBlobs) RecordStorageTx(ctx context.Context, tx *sql.Tx, e ext.StorageEvent) error {
	return recordStorageTx(ctx, tx, e)
}

func (h hostBlobs) StorageActualDeletedTx(ctx context.Context, tx *sql.Tx, registry, owner string, earliestDeleted time.Time) error {
	return storageActualDeletedTx(ctx, tx, registry, owner, earliestDeleted)
}

func (h hostBlobs) StorageCleanupRetryDelay(attempt int) time.Duration {
	return storageCleanupRetryDelay(attempt)
}

func (h hostBlobs) StorageErr(code string, fields ...map[string]any) error {
	return storageErr(code, fields...)
}

func (h hostBlobs) StorageEventForKey(bucket, key string) (ext.StorageEvent, error) {
	return storageEventForKey(bucket, key)
}

func (h hostBlobs) StorageFileCode(err error) string {
	return storageFileCode(err)
}

func (h hostBlobs) StorageFileLock(ctx context.Context, tx *sql.Tx, owner string) error {
	return storageFileLock(ctx, tx, owner)
}

func (h hostBlobs) StorageHash(v any) string {
	return storageHash(v)
}

func (h hostBlobs) StorageKeyReplay(ctx context.Context, tx *sql.Tx, owner, op, key string, args any, out any) (bool, error) {
	return storageKeyReplay(ctx, tx, owner, op, key, args, out)
}

func (h hostBlobs) StorageKeySave(ctx context.Context, tx *sql.Tx, owner, op, key string, args, out any) error {
	return storageKeySave(ctx, tx, owner, op, key, args, out)
}

func (h hostBlobs) StorageLinks(text string) []string {
	return storageLinks(text)
}

func (h hostBlobs) StorageNewID(prefix string) string {
	return storageNewID(prefix)
}

func (h hostBlobs) StoragePlatformData(raw []byte) []byte {
	return storagePlatformData(raw)
}

func (h hostBlobs) StoragePurgeHash(owner, key string) string {
	return storagePurgeHash(owner, key)
}

func (h hostBlobs) StorageWriteError(c *gin.Context, err error) {
	storageWriteError(c, err)
}

func (h hostBlobs) TitleTextOf(text string) string {
	return titleTextOf(text)
}

func (h hostBlobs) TruncateOneLine(s string, n int) string {
	return truncateOneLine(s, n)
}

func (h hostBlobs) ValidFileXferObjectKey(key, ref string) bool {
	return validFileXferObjectKey(key, ref)
}

func (h hostBlobs) JsonlToMarkdown(jsonl []byte, sessionID string, redacted bool, rawBytes int) (md []byte, meta ext.ArchiveMeta) {
	return jsonlToMarkdown(jsonl, sessionID, redacted, rawBytes)
}

func (h hostBlobs) StorageDocEvent(p ext.ActionDocPut, version int) ext.StorageEvent {
	return storageDocEvent(p, version)
}

func (h hostBlobs) StorageImageEvent(i ext.ActionImage) ext.StorageEvent {
	return storageImageEvent(i)
}

func (h hostBlobs) StorageItemKey(i ext.StorageFileItem) string {
	return storageItemKey(i)
}

func (h hostBlobs) StorageOperation(ctx context.Context, owner, actorKind, actorID, method string, in ext.StorageArgs) (any, error) {
	return h.a.storageOperation(ctx, owner, actorKind, actorID, method, in)
}

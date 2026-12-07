package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// A ticket and its frozen per-item results use the same store in every edition.
type trashStore struct {
	db                *sql.DB
	store             archiveStore
	bucket            string
	handlers          map[string]ext.TrashKind
	kinds             *ext.TrashExtensions
	platformOperation func(context.Context, string, string, storageArgs) (any, error)
	startExtraJobs    func(context.Context)
	externalRefs      func(context.Context, string, []storageSelection) (map[string][]storageFileRef, bool)
	cleanupCursors    map[string]storageCleanupCursor
	onArchivePurged   func(sessionID string)
}

func (p *trashStore) expiryTables() []string {
	tables := []string{"agent_task_docs", "session_archives"}
	if p.kinds != nil {
		tables = append(tables, "storage_custom_nodes")
	}
	return tables
}

func (p *trashStore) checkKinds(t storageCleanup) error {
	for _, item := range t.Items {
		switch item.Kind {
		case "archive", "action_file", "action_file_versions":
		default:
			if _, ok := p.handlers[item.Kind]; !ok {
				return storageErr("storage_invalid_request")
			}
		}
	}
	return nil
}

type storageConnectionKey struct{}
type storageSQLConnection = ext.StorageConnection

func (p *trashStore) connection(ctx context.Context) storageSQLConnection {
	if conn, ok := ctx.Value(storageConnectionKey{}).(*sql.Conn); ok {
		return conn
	}
	return p.db
}

// A nonblocking connection-scoped advisory lock never locks source business rows.
// Child operations use this same connection, including when the pool has size one.
func (p *trashStore) maintenanceLock(ctx context.Context, name string, fn func(context.Context) error) (bool, error) {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var acquired int
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", "ksm_"+name).Scan(&acquired); err != nil {
		return false, err
	}
	if acquired != 1 {
		return false, nil
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if _, e := conn.ExecContext(c, "DO RELEASE_LOCK(?)", "ksm_"+name); e != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return true, fn(context.WithValue(ctx, storageConnectionKey{}, conn))
}

// One cross-process key lock covers physical mutation, HEAD and its inventory commit.
// This prevents a delayed HEAD from overwriting a newer physical state in the journal.
func (p *trashStore) withObjectLock(ctx context.Context, key string, fn func(context.Context) error) error {
	var err error
	conn, ok := ctx.Value(storageConnectionKey{}).(*sql.Conn)
	if !ok {
		var err error
		conn, err = p.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
	}
	name := "ks_" + storageHash(storageObject{Bucket: p.bucket, Key: key})[:60]
	var acquired int
	if err = conn.QueryRowContext(ctx, `SELECT GET_LOCK(?,5)`, name).Scan(&acquired); err != nil {
		return err
	}
	if acquired != 1 {
		return errors.New("storage_object_busy")
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(release, `DO RELEASE_LOCK(?)`, name); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn(context.WithValue(ctx, storageConnectionKey{}, conn))
}

func (p *trashStore) deleteClaimedObject(ctx context.Context, hash, key string, expected ...storageHead) error {
	if p.kinds != nil {
		return p.kinds.PurgeObject(ctx, hash, key, extStorageHeads(expected)...)
	}
	return p.withObjectLock(ctx, key, func(ctx context.Context) error {
		backend, ok := p.store.(storageHeadStore)
		if !ok {
			return errors.New("storage_head_unavailable")
		}
		before, err := backend.Head(ctx, key)
		if err != nil {
			return err
		}
		if before.Present {
			if len(expected) > 0 && (before.Bytes != expected[0].Bytes || before.ETag != expected[0].ETag) {
				return storageErr("storage_preview_stale")
			}
			confirmed, err := backend.Head(ctx, key)
			if err != nil {
				return err
			}
			if confirmed != before {
				return errors.New("storage_purge_etag_changed")
			}
			if err = p.store.Delete(ctx, key); err != nil {
				return err
			}
		}
		after, err := backend.Head(ctx, key)
		if err != nil {
			return err
		}
		if after.Present {
			return errors.New("storage_purge_object_present")
		}
		_, err = p.connection(ctx).ExecContext(ctx, "UPDATE storage_purge_objects SET state='done',last_error=NULL WHERE object_hash=?", hash)
		return err
	})
}

func (p *trashStore) freedBytes(ctx context.Context, q queryRower, t storageCleanup, i storageFileItem, state string) (int64, error) {
	if p.kinds != nil {
		return p.kinds.FreedBytes(ctx, q, t, i)
	}
	if i.Kind == "archive" {
		// A live sibling may retain a shared key. Only a completed object claim
		// accounts for its frozen bytes, including after an interrupted purge.
		var freed int64
		for _, key := range i.Keys {
			hash := storageHash(storageObject{Bucket: p.bucket, Key: key})
			for _, o := range i.Objects {
				if o.ID != hash {
					continue
				}
				var done bool
				if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM storage_purge_objects WHERE object_hash=? AND state='done')", storagePurgeHash(t.Owner, key)).Scan(&done); err != nil {
					return 0, err
				}
				if done {
					freed += o.Bytes
				}
				break
			}
		}
		return freed, nil
	}
	if state == "purged" {
		return i.Bytes, nil
	}
	return 0, nil
}

type storageObject = ext.StorageObject

func storageHash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type storageHeadStore interface {
	Head(context.Context, string) (storageHead, error)
}

func storagePurgeHash(owner, key string) string { return storageHash([]string{owner, key}) }

func (p *trashStore) references(ctx context.Context, owner string, items []storageSelection) (map[string][]storageFileRef, bool) {
	if p.externalRefs == nil {
		return nil, false
	}
	return p.externalRefs(ctx, owner, items)
}

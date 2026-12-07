package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// The platform forbids resurrecting a physical key. Keep a durable generation per
// business session, so ordinary retries reuse it and a deleted archive gets new keys.
func (p *trashStore) archiveObjectSession(ctx context.Context, owner, machine, session string) (string, error) {
	current := session
	err := p.withObjectLock(ctx, archiveKey(owner, machine, session, archiveExtJSONL), func(ctx context.Context) error {
		tx, e := p.connection(ctx).BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer func() { _ = tx.Rollback() }()
		e = tx.QueryRowContext(ctx, "SELECT object_session FROM storage_archive_generations WHERE owner=? AND machine_id=? AND session_id=? FOR UPDATE", owner, machine, session).Scan(&current)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var trashed bool
		if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM session_archives WHERE account_id=? AND machine_id=? AND session_id=? AND state IN ('trashed','purging'))", owner, machine, session).Scan(&trashed); e != nil {
			return e
		}
		if trashed {
			return storageErr("storage_archive_in_trash")
		}
		var deleted bool
		for _, ext := range []string{archiveExtJSONL, archiveExtMD, archiveExtMeta, archiveExtConvRecord} {
			key := archiveKey(owner, machine, current, ext)
			var retired bool
			if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM storage_purge_objects WHERE owner=? AND object_key=?)", owner, key).Scan(&retired); e != nil {
				return e
			}
			if !retired && p.kinds != nil {
				retired, e = p.kinds.ArchiveRetired(ctx, tx, owner, key)
				if e != nil {
					return e
				}
			}
			deleted = deleted || retired
		}
		if deleted {
			current = session + "-g-" + uuid.NewString()
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO storage_archive_generations(owner,machine_id,session_id,object_session) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE object_session=VALUES(object_session)", owner, machine, session, current); e != nil {
			return e
		}
		return tx.Commit()
	})
	return current, err
}

package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
)

func TestCoreArchiveCleanupFindsTicketBehindUninstalledKinds(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	const owner = "xkg-core-shared-archive-keys"
	store := &localArchiveStore{base: t.TempDir()}
	current := ext.SessionArchive{ID: "arch_core_xkg_shared", AccountID: owner, MachineID: "m1", SessionID: "s1-core-shared-keys",
		Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	current.KeyJSONL = archiveKey(owner, "m1", "s1-core-shared-keys", archiveExtJSONL)
	current.KeyMD = archiveKey(owner, "m1", "s1-core-shared-keys", archiveExtMD)
	current.KeyMeta = archiveKey(owner, "m1", "s1-core-shared-keys", archiveExtMeta)
	if err := NewMysqlArchiveRepo(pg).Save(ctx, current); err != nil {
		t.Fatal(err)
	}
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM session_archives WHERE id=?", current.ID)
	keys := []string{current.KeyJSONL, current.KeyMD, current.KeyMeta, recordKeyOf(current)}
	for _, key := range keys {
		if err := store.Put(ctx, key, []byte("shared native history"), "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
	}
	// The stored conversation body is removed with the ticket.
	relaytest.CleanupSQL(t, pg.db, "DELETE FROM conv_streams WHERE session_id='s1-core-shared-keys' AND owner=?", owner)
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM conv_blobs WHERE session_id='s1-core-shared-keys'")
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM conv_streams WHERE session_id='s1-core-shared-keys' AND owner=?", owner)
	blobKey := convBlobKey(convStoredStream{ID: "s1-core-shared-keys", Owner: owner, Machine: "m1"}, "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "")
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_streams (session_id,owner,machine_id,state,updated_at) VALUES ('s1-core-shared-keys',?,'m1','archived',NOW(6))`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_blobs (session_id,blob_id,bytes,created_at) VALUES ('s1-core-shared-keys',?,4,NOW(6))`, "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, blobKey, []byte("body"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	// A pre-split store may have a full page of confirmed tickets with uninstalled kinds.
	// Every object delete probes the archive row: a purge must not hold its lock meanwhile.
	var lockedDeletes []string
	probe := &lockProbeStore{localArchiveStore: store, probe: func(key string) {
		var id string
		if err := pg.db.QueryRowContext(ctx, "SELECT id FROM session_archives WHERE id=? FOR UPDATE NOWAIT", current.ID).Scan(&id); err != nil {
			lockedDeletes = append(lockedDeletes, key)
		}
	}}
	core := &trashStore{db: pg.db, store: probe, bucket: "kite-db"}
	items, err := core.storageArchiveItems(ctx, pg.db, owner, "id=?", current.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("core archive selection: %v, %v", items, err)
	}
	if _, err := pg.db.ExecContext(ctx, "UPDATE session_archives SET state='purging' WHERE id=?", current.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relaytest.CleanupSQL(t, pg.db, "DELETE FROM storage_cleanup_tickets WHERE owner=?", owner) })
	now := time.Now().UTC()
	due := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	var last string
	for n := 0; n <= 10; n++ {
		selected := items
		if n < 10 {
			selected = append([]ext.StorageFileItem{items[0]}, ext.StorageFileItem{Kind: "custom", ID: "uninstalled"})
		}
		last = storageNewID("sc_")
		raw, err := json.Marshal(selected)
		if err != nil {
			t.Fatal(err)
		}
		_, err = pg.db.ExecContext(ctx, `INSERT INTO storage_cleanup_tickets
       (id,owner,actor_kind,actor_id,mode,selections,items,items_hash,refs,state,decision_id,confirmed_by,job,confirmed_at,created_at,updated_at,expires_at)
       VALUES (?,?,'user',?,'purge',JSON_ARRAY(),?,?,JSON_ARRAY(),'confirmed',?,?,JSON_ARRAY(),?,?,?,?)`,
			last, owner, owner, raw, storageHash(selected), last, owner, due, due, due.Add(time.Duration(n)*time.Second), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := core.storageFilesRound(ctx, now); err == nil {
		t.Fatal("mixed tickets should reject an uninstalled kind")
	}
	var untouched int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_cleanup_tickets WHERE owner=? AND state='confirmed' AND JSON_LENGTH(job)=0`, owner).Scan(&untouched); err != nil || untouched != 11 {
		t.Fatalf("mixed batch changed a ticket: count=%d err=%v", untouched, err)
	}
	if head, err := store.Head(ctx, current.KeyMD); err != nil || !head.Present {
		t.Fatalf("mixed batch removed the core object: present=%v err=%v", head.Present, err)
	}
	if err := core.storageFilesRound(ctx, now); err != nil {
		t.Fatalf("core ticket behind mixed tickets: %v", err)
	}
	var state string
	if err := pg.db.QueryRowContext(ctx, "SELECT state FROM storage_cleanup_tickets WHERE id=?", last).Scan(&state); err != nil || state != "done" {
		t.Fatalf("next core ticket state=%s err=%v", state, err)
	}
	var status string
	if err := pg.db.QueryRowContext(ctx, "SELECT status,state FROM session_archives WHERE id=?", current.ID).Scan(&status, &state); err != nil || status != ext.ArchiveStatusDeleted || state != "purged" {
		t.Fatalf("last row status=%s/%s %v", status, state, err)
	}
	for _, key := range keys {
		head, err := store.Head(ctx, key)
		if err != nil || head.Present {
			t.Fatalf("last row failed to remove object: key=%s head=%+v err=%v", key, head, err)
		}
	}
	if len(lockedDeletes) != 0 {
		t.Fatalf("archive objects deleted while the purge held the row lock: %v", lockedDeletes)
	}
	if head, err := store.Head(ctx, blobKey); err != nil || head.Present {
		t.Fatalf("ticket kept its conversation body: %+v %v", head, err)
	}
	var blobs int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conv_blobs WHERE session_id='s1-core-shared-keys'`).Scan(&blobs); err != nil || blobs != 0 {
		t.Fatalf("ticket left %d conversation body rows: %v", blobs, err)
	}
}

// lockProbeStore runs probe before each object delete.
type lockProbeStore struct {
	*localArchiveStore
	probe func(key string)
}

func (s *lockProbeStore) Delete(ctx context.Context, key string) error {
	s.probe(key)
	return s.localArchiveStore.Delete(ctx, key)
}

package relay

import (
	"testing"
	"time"
)

func TestPurgeArchiveDeletesRecordText(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	repo := NewMysqlArchiveRepo(pg)
	row := SessionArchive{ID: "arch_xkg_purge", SessionID: "s-xkg-purge", AccountID: "u-xkg-purge", MachineID: "m1", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := replaceRecordText(ctx, pg.db, row.AccountID, row.ID, row.SessionID, "", "删除归档同时删除正文"); err != nil {
		t.Fatal(err)
	}
	if found, err := repo.ArchiveDeletedBySession(ctx, row.SessionID); err != nil || found {
		t.Fatalf("before deletion: found=%v err=%v", found, err)
	}
	row.Status = archiveStatusDeleted
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		id   string
		want bool
	}{{row.SessionID, true}, {"other-session", false}} {
		if found, err := repo.ArchiveDeletedBySession(ctx, check.id); err != nil || found != check.want {
			t.Fatalf("session %s: found=%v err=%v", check.id, found, err)
		}
	}
	var count int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, row.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan record text=%d %v", count, err)
	}
}

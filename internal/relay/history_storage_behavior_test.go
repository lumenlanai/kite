package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestReadConversationContinueField(t *testing.T) {
	a, token := historyRecordApp(t)
	if response := historyUpload(t, a, token, "s-record", "", "结束后还能继续"); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	if _, _, err := a.sessions.DoneDurable("s-record", "", true); err != nil {
		t.Fatal(err)
	}
	value, err := a.navToolRead(context.Background(), "u-record", sessionToolArgs{SessionID: "s-record"})
	if err != nil {
		t.Fatal(err)
	}
	read, ok := value.(wire.ConversationRead)
	if !ok || read.Continue == nil || !read.Continue.Available || read.Source != "record" {
		t.Fatalf("continue field=%+v", value)
	}
	raw, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields["continue"]) == 0 {
		t.Fatal("serialized read_conversation omitted continue")
	}
}
func TestRecordWriteRejectsPurgedArchive(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	repo := NewMysqlArchiveRepo(pg)
	row := SessionArchive{ID: "arch_xkg_purged_write", AccountID: "u-xkg-purged-write", MachineID: "m1", SessionID: "s1", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE session_archives SET state='purging' WHERE id=?`, row.ID); err != nil {
		t.Fatal(err)
	}
	wrote := false
	err := repo.WithRecordWrite(ctx, row, nil, func(context.Context) error { wrote = true; return nil })
	if err == nil || wrote {
		t.Fatalf("record write recreated purging data: wrote=%v err=%v", wrote, err)
	}
}

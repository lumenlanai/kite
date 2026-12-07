package relay

import (
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestClearArchiveRecordForRescrub(t *testing.T) {
	ctx := t.Context()
	repo := newMemArchiveRepo()
	row := SessionArchive{
		ID: "arch_rescrub_1", SessionID: "s-rescrub", AccountID: "u1", MachineID: "m1",
		Vendor: "claude-code", Status: archiveStatusArchived, StorageStatus: archiveStored,
		ArchivedAt: time.Now().UTC(),
	}
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceLegacy, Version: 1, Items: 1, Digest: "d", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ClearArchiveRecord(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, st, found, _ := repo.CurrentRecordArchive(ctx, "u1", "s-rescrub"); !found || st.State != "" {
		t.Fatalf("记录状态应被置回「还没整理」，实际 %+v（found=%v）", st, found)
	}
}

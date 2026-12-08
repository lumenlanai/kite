package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 同一组条目，走 daemon 的 store.window（进行中快照）与走记录视图（serveRecordSnapshot /
// read_conversation 共用的那一份）在三种取法下逐字段相同。
func TestRecordSnapshotWindowMatchesLive(t *testing.T) {
	p := convproj.New(convproj.Options{SessionID: "s-window", Vendor: convproj.VendorDSH})
	for i := 0; i < 6; i++ {
		p.DSHUser("u"+string(rune('0'+i)), "第 "+string(rune('0'+i))+" 句", int64(1000+i), "", "kite", nil, nil)
	}
	live := p.Snapshot(wire.ConvSnapshotRequest{Limit: 3})
	rec := p.Record(convproj.RecordOptions{MachineID: "m1", Vendor: convproj.VendorDSH, EndedAt: 5000, Complete: true})

	// 把记录按真实落点放好（gzip + 归档行的 record_* 索引）。
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	store := &localArchiveStore{base: t.TempDir()}
	ctx := context.Background()
	row := SessionArchive{
		ID: "arch_win", SessionID: "s-window", AccountID: "u1", MachineID: "m1",
		Vendor: convproj.VendorDSH, Status: archiveStatusArchived, StorageStatus: archiveStored,
		ArchivedAt: time.Now().UTC(),
	}
	row.KeyJSONL = archiveKey("u1", "m1", "s-window", archiveExtJSONL)
	if err := store.Put(ctx, recordKeyOf(row), buf.Bytes(), "application/gzip"); err != nil {
		t.Fatal(err)
	}
	repo := newMemArchiveRepo()
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, Version: 1, Items: len(rec.Items), Digest: "digest-window", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	a := newTestApp()
	a.archiveRepo = repo
	a.archiveStore = store
	snap, code := a.recordSnapshotForTool(ctx, "u1", wire.ConvSnapshotRequest{SessionID: "s-window", BeforeSeq: 0, Limit: 3})
	if code != "" {
		t.Fatalf("记录视图取窗失败：%s", code)
	}
	if len(snap.Items) != len(live.Items) {
		t.Fatalf("条目数 %d != %d", len(snap.Items), len(live.Items))
	}
	for i := range snap.Items {
		if snap.Items[i].ID != live.Items[i].ID || snap.Items[i].Seq != live.Items[i].Seq || snap.Items[i].Text != live.Items[i].Text {
			t.Fatalf("第 %d 条不一致：%+v != %+v", i, snap.Items[i], live.Items[i])
		}
	}
	if snap.OlderSeq != live.OlderSeq {
		t.Fatalf("olderSeq %d != %d", snap.OlderSeq, live.OlderSeq)
	}
	// beforeSeq 取法同样对齐。
	live2 := p.Snapshot(wire.ConvSnapshotRequest{BeforeSeq: live.OlderSeq, Limit: 2})
	snap2, code := a.recordSnapshotForTool(ctx, "u1", wire.ConvSnapshotRequest{SessionID: "s-window", BeforeSeq: live.OlderSeq, Limit: 2})
	if code != "" {
		t.Fatalf("记录视图 beforeSeq 取窗失败：%s", code)
	}
	if len(snap2.Items) != len(live2.Items) {
		t.Fatalf("beforeSeq 条目数 %d != %d", len(snap2.Items), len(live2.Items))
	}
	for i := range snap2.Items {
		if snap2.Items[i].ID != live2.Items[i].ID {
			t.Fatalf("beforeSeq 第 %d 条不一致：%s != %s", i, snap2.Items[i].ID, live2.Items[i].ID)
		}
	}
}

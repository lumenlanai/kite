package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func historyUpload(t *testing.T, a *App, token, sid, archive, text string) *httptest.ResponseRecorder {
	t.Helper()
	router := gin.New()
	router.POST("/v1/sessions/record", a.postSessionRecord)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, historyUploadRequest(t, token, sid, archive, text))
	return w
}

func historyUploadRequest(t *testing.T, token, sid, archive, text string) *http.Request {
	t.Helper()
	p := convproj.New(convproj.Options{SessionID: sid, Vendor: convproj.VendorDSH})
	p.DSHUser("user", text, 1000, "", "kite", nil, nil)
	rec := p.Record(convproj.RecordOptions{MachineID: "m-record", Vendor: convproj.VendorDSH, Complete: true, EndedAt: 2000})
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if _, err = z.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/record?sessionId="+sid+"&archiveId="+archive, &b)
	request.Header.Set("Authorization", "Bearer "+token)
	return request
}

func historyRecordApp(t *testing.T) (*App, string) {
	t.Helper()
	a := newTestApp()
	a.cfg.SessionArchiveEnable = true
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	seedOwnedMachine(a, "u-record", "m-record", "s-record")
	token, err := a.authn.(*memAuthn).IssueOwnedChecked("m-record", "u-record", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	return a, token.Token
}

func TestPostSessionRecordWithoutArchive(t *testing.T) {
	a, token := historyRecordApp(t)
	w := historyUpload(t, a, token, "s-record", "", "ACP 原生正文")
	if w.Code != http.StatusOK {
		t.Fatalf("upload %d: %s", w.Code, w.Body.String())
	}
	row, st, ok := a.currentRecord(context.Background(), "u-record", "s-record")
	if !ok || st.State != wire.ConvRecordStateReady || row.KeyJSONL != "" {
		t.Fatalf("record-only row: %+v %+v", row, st)
	}
	snapshot, code := a.recordSnapshotForTool(context.Background(), "u-record", wire.ConvSnapshotRequest{SessionID: "s-record", BeforeSeq: 0, Limit: 20})
	if code != "" || len(snapshot.Items) != 1 || snapshot.Items[0].Text != "ACP 原生正文" {
		t.Fatalf("read %s %+v", code, snapshot)
	}
	foreign, err := a.authn.(*memAuthn).IssueOwnedChecked("m-foreign", "u-foreign", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	if w = historyUpload(t, a, foreign.Token, "s-record", "", "foreign"); w.Code != http.StatusNotFound {
		t.Fatalf("foreign upload=%d %s", w.Code, w.Body.String())
	}
	t.Run("empty codex record", func(t *testing.T) {
		a, token := historyRecordApp(t)
		seedTUISession(t, a, "m-record", "codex-new-empty", "codex")
		gz, err := os.ReadFile("../../web/src/components/chat/__fixtures__/codex-new-empty-record.json.gz")
		if err != nil {
			t.Fatal(err)
		}
		router := gin.New()
		router.POST("/v1/sessions/record", a.postSessionRecord)
		request := httptest.NewRequest(http.MethodPost, "/v1/sessions/record?sessionId=codex-new-empty", bytes.NewReader(gz))
		request.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		if w.Code != 200 {
			t.Fatalf("empty upload=%d %s", w.Code, w.Body.String())
		}
		if _, _, err := a.sessions.DoneDurable("codex-new-empty", "", true); err != nil {
			t.Fatal(err)
		}
		snap, code := a.recordSnapshotForTool(context.Background(), "u-record", wire.ConvSnapshotRequest{SessionID: "codex-new-empty"})
		if code != "" || len(snap.Items) != 0 || snap.Record == nil || snap.Record.Counts != (wire.ConvRecordCounts{}) {
			t.Fatalf("empty record became failure: %s %+v", code, snap)
		}
		if _, err := a.navToolRead(context.Background(), "u-record", sessionToolArgs{SessionID: "codex-new-empty"}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRecordUploadIdempotent(t *testing.T) {
	a, token := historyRecordApp(t)
	ctx := context.Background()
	row := SessionArchive{ID: "arch_record", SessionID: "s-record", AccountID: "u-record", MachineID: "m-record", Vendor: convproj.VendorDSH, Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	if err := a.archiveRepo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	rs := a.archiveRepo.(archiveRecordStore)
	if err := rs.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceLegacy, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if w := historyUpload(t, a, token, row.SessionID, row.ID, "native wins"); w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte(wire.ConvRecordErrExists)) {
		t.Fatalf("native cannot replace legacy: %d %s", w.Code, w.Body.String())
	}
	if w := historyUpload(t, a, token, row.SessionID, row.ID, "must not overwrite"); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(wire.ConvRecordErrExists)) {
		t.Fatalf("native repeat not idempotent: %d %s", w.Code, w.Body.String())
	}
	a.backfillOneRecord(ctx, row)
	rec, err := a.loadSessionRecord(ctx, row)
	if err != nil || rec.Source != wire.ConvRecordSourceNative || len(rec.Items) != 1 || rec.Items[0].Text != "native wins" {
		t.Fatalf("native overwritten: %+v %v", rec, err)
	}
	// State is read by archive ID: the latest generation must not block an old
	// generation's first native upload.
	older := row
	older.ID = "arch_older"
	older.ArchivedAt = older.ArchivedAt.Add(-time.Hour)
	older.KeyJSONL = "sessions/u-record/m-record/s-record/generation-old.jsonl.gz"
	if err = a.archiveRepo.Save(ctx, older); err != nil {
		t.Fatal(err)
	}
	if w := historyUpload(t, a, token, older.SessionID, older.ID, "old generation native"); w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte(wire.ConvRecordErrExists)) {
		t.Fatalf("wrong row state: %d %s", w.Code, w.Body.String())
	}
	st, _, err := rs.ArchiveRecordState(ctx, older.ID)
	if err != nil || st.State != wire.ConvRecordStateSuperseded {
		t.Fatalf("old generation state=%+v %v", st, err)
	}
}

func TestBackfillOlderRowKeepsCurrentRecord(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	a := newTestApp()
	a.db = pg
	a.archiveRepo = NewMysqlArchiveRepo(pg)
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	rs := a.archiveRepo.(archiveRecordStore)
	old := SessionArchive{ID: "arch_xkg_old", SessionID: "s-xkg-old", AccountID: "u-xkg-old", MachineID: "m1", Vendor: "claude-code", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().Add(-time.Hour).UTC(), KeyJSONL: "sessions/u-xkg-old/m1/s-xkg-old/old.jsonl.gz"}
	newer := old
	newer.ID = "arch_xkg_new"
	newer.ArchivedAt = newer.ArchivedAt.Add(time.Hour)
	newer.KeyJSONL = "sessions/u-xkg-old/m1/s-xkg-old/new.jsonl.gz"
	for _, row := range []SessionArchive{old, newer} {
		if err := a.archiveRepo.Save(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	if err := rs.SetArchiveRecord(ctx, newer, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := replaceRecordText(ctx, pg.db, newer.AccountID, newer.ID, newer.SessionID, "", "最新记录检索正文"); err != nil {
		t.Fatal(err)
	}
	if err := a.archiveStore.Put(ctx, old.KeyJSONL, []byte(`{"type":"user","message":{"role":"user","content":"旧会话正文"}}`+"\n"), "application/jsonl"); err != nil {
		t.Fatal(err)
	}
	a.cfg.HistoryBackfillEnable = true
	if n, err := a.runHistoryBackfill(ctx, historyBackfillBatch); err != nil || n != 1 {
		t.Fatalf("后台补算应捡起那条没有记录的旧归档：n=%d err=%v", n, err)
	}
	row, st, ok := a.currentRecord(ctx, newer.AccountID, newer.SessionID)
	if !ok || row.ID != newer.ID || st.State != wire.ConvRecordStateReady {
		t.Fatalf("newer record superseded: %+v %+v", row, st)
	}
	var count int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, newer.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("newer text lost: %d %v", count, err)
	}
	st, _, err := rs.ArchiveRecordState(ctx, old.ID)
	if err != nil || st.State != wire.ConvRecordStateSuperseded {
		t.Fatalf("old state=%+v %v", st, err)
	}
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, old.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("old text indexed: %d %v", count, err)
	}
}

// 旧归档（记录功能上线前归档的，没有结构化记录）的核心路径：后台补算按公共调度那样先探、再跑一批 →
// 用户打开这段已结束的对话能读到正文，而不是一直停在「正在整理」。补算捡活的查询只在 MySQL 上有，
// 内存仓储测不出它与行扫描的列数是否对得上。
func TestBackfillMakesOldArchiveReadable(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	// This existing backfill scenario is also rerun after source backouts in CI.
	// Rebuild only its fixture owner's archive state, including derived indexes.
	for _, stmt := range []string{`DELETE FROM session_record_text WHERE owner='u-record'`, `DELETE FROM session_archives WHERE account_id='u-record'`} {
		if _, err := pg.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	a, _ := historyRecordApp(t)
	a.db = pg
	a.archiveRepo = NewMysqlArchiveRepo(pg)
	rs := a.archiveRepo.(archiveRecordStore)
	a.cfg.HistoryBackfillEnable = true
	// 更早的一份已进回收站：补不了，也不能挡在队头让后面的永远轮不到（生产 实撞：36 份回收站归档卡住 2170 份）。
	trashed := SessionArchive{ID: "arch_older_trashed", SessionID: "s-trashed", AccountID: "u-record", MachineID: "m-record", Vendor: "claude-code", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().Add(-72 * time.Hour).UTC(), KeyJSONL: archiveKey("u-record", "m-record", "s-trashed", archiveExtJSONL)}
	if err := a.archiveRepo.Save(ctx, trashed); err != nil {
		t.Fatal(err)
	}
	tx, err := pg.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := storageTrashItemTx(ctx, tx, "u-record", "ticket-trash", storageFileItem{Kind: "archive", ID: trashed.ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	row := SessionArchive{ID: "arch_old_unrecorded", SessionID: "s-record", AccountID: "u-record", MachineID: "m-record", Vendor: "claude-code", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().Add(-48 * time.Hour).UTC(), KeyJSONL: archiveKey("u-record", "m-record", "s-record", archiveExtJSONL)}
	if err := a.archiveRepo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"user","message":{"role":"user","content":"复现提问卡停在正在读取题目"}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"已复现：面板顶部没有渲染出来。"}]}}` + "\n"
	if err := a.archiveStore.Put(ctx, row.KeyJSONL, []byte(body), "application/jsonl"); err != nil {
		t.Fatal(err)
	}
	// 队头再放一行补算时写不进索引的（生产上是 30s 时限 / 库报错）：它保持未整理，后面的行不能被它挡住。
	poison := SessionArchive{ID: "arch_backfill_poison", SessionID: "s-poison", AccountID: "u-record", MachineID: "m-record", Vendor: "claude-code", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: row.ArchivedAt.Add(-time.Hour), KeyJSONL: archiveKey("u-record", "m-record", "s-poison", archiveExtJSONL)}
	if err := a.archiveRepo.Save(ctx, poison); err != nil {
		t.Fatal(err)
	}
	if err := a.archiveStore.Put(ctx, poison.KeyJSONL, []byte(body), "application/jsonl"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS kf9_poison`); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `CREATE TRIGGER kf9_poison BEFORE UPDATE ON session_archives FOR EACH ROW BEGIN
		IF OLD.id='arch_backfill_poison' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='poison'; END IF; END`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS kf9_poison`) })
	req := wire.ConvSnapshotRequest{SessionID: "s-record", Limit: 20}
	if _, code := a.recordSnapshotForTool(ctx, "u-record", req); code != wire.ConvSnapshotDeniedRecordPending {
		t.Fatalf("补算前应是「正在整理」：%q", code)
	}
	due, err := a.historyBackfillDue(ctx)
	if err != nil || !due {
		t.Fatalf("有没整理过的旧归档，补算应判为有活：due=%v err=%v", due, err)
	}
	if n, err := a.runHistoryBackfill(ctx, historyBackfillBatch); err != nil || n != 1 {
		t.Fatalf("补算一批：n=%d err=%v", n, err)
	}
	// 第一轮捡到毒行、写失败被跳过；第二轮必须往后走到真正的旧归档，而不是每轮原地重捡毒行。
	if st, _, err := rs.ArchiveRecordState(ctx, poison.ID); err != nil || st.State != "" {
		t.Fatalf("毒行应保持未整理：%+v %v", st, err)
	}
	if n, err := a.runHistoryBackfill(ctx, historyBackfillBatch); err != nil || n != 1 {
		t.Fatalf("毒行之后的一批：n=%d err=%v", n, err)
	}
	snap, code := a.recordSnapshotForTool(ctx, "u-record", req)
	var texts []string
	for _, it := range snap.Items {
		if it.Text != "" {
			texts = append(texts, it.Text)
		}
	}
	if code != "" || strings.Join(texts, "|") != "复现提问卡停在正在读取题目|已复现：面板顶部没有渲染出来。" {
		t.Fatalf("补算后应读到正文：code=%q items=%+v", code, snap.Items)
	}
	// 清掉毒行（模拟人工处置），其余都已整理完：补算不该再判为有活。
	if _, err := pg.db.ExecContext(ctx, `DELETE FROM session_archives WHERE record_state IS NULL AND status='archived' AND state='active'`); err != nil {
		t.Fatal(err)
	}
	if due, err := a.historyBackfillDue(ctx); err != nil || due {
		t.Fatalf("补完不该再判为有活：due=%v err=%v", due, err)
	}
	// YR C4: old failed records become eligible once, then either preserve all
	// body facts or remain explicitly failed. No damaged line may be skipped.
	for _, name := range []string{"frame-link", "agent-name", "artifact-comment-monitor", "artifact-autoreact-ledger", "damaged", "damaged-codex"} {
		t.Run(name, func(t *testing.T) {
			fixture := name
			if name == "damaged-codex" {
				fixture = "damaged"
			}
			body, err := os.ReadFile("testdata/yr/" + fixture + ".jsonl")
			if err != nil {
				t.Fatal(err)
			}
			row := SessionArchive{ID: "arch_yr_" + name, SessionID: "s-yr-" + name, AccountID: "u-record", MachineID: "m-record", Vendor: "claude-code", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC(), KeyJSONL: archiveKey("u-record", "m-record", "s-yr-"+name, archiveExtJSONL)}
			if name == "damaged-codex" {
				row.Vendor = "codex"
			}
			if err = a.archiveRepo.Save(ctx, row); err != nil {
				t.Fatal(err)
			}
			// Each scenario replays the one-time retry migration. Remove its own
			// fixture afterward so a later replay cannot requeue a previous bad row.
			t.Cleanup(func() {
				if _, err := pg.db.ExecContext(ctx, `DELETE FROM session_record_text WHERE archive_id=?`, row.ID); err != nil {
					t.Error(err)
				}
				if _, err := pg.db.ExecContext(ctx, `DELETE FROM session_archives WHERE id=?`, row.ID); err != nil {
					t.Error(err)
				}
			})

			if err = a.archiveStore.Put(ctx, row.KeyJSONL, body, "application/jsonl"); err != nil {
				t.Fatal(err)
			}
			if err = rs.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateFailed, Failure: wire.ConvRecordFailureMessageLoss, At: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			retry, err := migrationFS.ReadFile("migrations/0287_retry_legacy_records.sql")
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range splitSQLStatements(string(retry)) {
				if _, err = pg.execSchemaMigrationStatement(ctx, "0287_retry_legacy_records.sql", stmt); err != nil {
					t.Fatal(err)
				}
			}
			st, _, err := rs.ArchiveRecordState(ctx, row.ID)
			if err != nil || st.State != "" {
				t.Fatalf("retry was not queued: %+v %v", st, err)
			}
			if n, err := a.runHistoryBackfill(ctx, 1); err != nil || n != 1 {
				t.Fatalf("retry n=%d err=%v", n, err)
			}
			st, _, err = rs.ArchiveRecordState(ctx, row.ID)
			if err != nil {
				t.Fatal(err)
			}
			snap, code := a.recordSnapshotForTool(ctx, "u-record", wire.ConvSnapshotRequest{SessionID: row.SessionID, Limit: 20})
			if strings.HasPrefix(name, "damaged") {
				if st.State != wire.ConvRecordStateFailed || st.Failure != wire.ConvRecordFailureSchemaInvalid || code != wire.ConvSnapshotDeniedRecordFailed {
					t.Fatalf("damaged body silently lost: %+v %s", st, code)
				}
			} else if st.State != wire.ConvRecordStateReady || code != "" || len(snap.Items) != 2 || snap.Items[0].Text != "redacted" || snap.Items[1].Text != "redacted" {
				t.Fatalf("legacy backfill: %+v code=%s items=%+v", st, code, snap.Items)
			}
			if due, err := a.historyBackfillDue(ctx); err != nil || due {
				t.Fatalf("record should not be retried forever: %v %v", due, err)
			}
		})
	}

}

// 正文超限的归档只落了一行索引（没有 jsonl 对象），但那一行是真实存在的归档：
// 结构化记录仍要挂回它，而不是按 ACP 的「只有记录」另建一行 rec_。
func TestRecordAttachesToTooLargeArchive(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	a, token := historyRecordApp(t)
	a.db = pg
	a.archiveRepo = NewMysqlArchiveRepo(pg)
	a.cfg.HistoryBackfillEnable = true
	// 同包共用一个库：先清掉上一轮遗留的未整理行，这一轮捡到的必须是本条超限归档。
	if _, err := pg.db.ExecContext(ctx, `DELETE FROM session_archives WHERE record_state IS NULL AND status='archived' AND state='active'`); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.POST("/v1/sessions/archive", a.postSessionArchive)
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/archive?sessionId=s-record", http.NoBody)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Kite-Archive-Skipped", "too_large")
	request.Header.Set("X-Kite-Archive-Raw-Size", "26214401")
	request.Header.Set("X-Kite-Archive-Vendor", "claude-code")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, request)
	if w.Code != http.StatusOK {
		t.Fatalf("跳过正文的归档：%d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("归档回执：%+v %v", created, err)
	}
	// 补算可能先到，把超限行写成 none；原生记录必须还能覆盖它。
	if n, err := a.runHistoryBackfill(ctx, 1); err != nil || n != 1 {
		t.Fatalf("补算超限行：n=%d err=%v", n, err)
	}
	rs := a.archiveRepo.(archiveRecordStore)
	if st, _, err := rs.ArchiveRecordState(ctx, created.ID); err != nil || st.State != wire.ConvRecordStateNone {
		t.Fatalf("超限行应已被补算写成 none：%+v %v", st, err)
	}
	if w := historyUpload(t, a, token, "s-record", "", "超限归档的结构化正文"); w.Code != http.StatusOK {
		t.Fatalf("交记录：%d %s", w.Code, w.Body.String())
	}
	row, st, ok := a.currentRecord(ctx, "u-record", "s-record")
	if !ok || row.ID != created.ID || st.State != wire.ConvRecordStateReady || st.Source != wire.ConvRecordSourceNative {
		t.Fatalf("记录应挂回超限归档行：%+v %+v", row, st)
	}
	snapshot, code := a.recordSnapshotForTool(ctx, "u-record", wire.ConvSnapshotRequest{SessionID: "s-record", Limit: 20})
	if code != "" || len(snapshot.Items) != 1 || snapshot.Items[0].Text != "超限归档的结构化正文" {
		t.Fatalf("读回超限归档正文：%q %+v", code, snapshot)
	}
}

func TestArchiveUploadRedactionAndBackfill(t *testing.T) {
	fixture, err := os.ReadFile("../../kit/redact/testdata/archive.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]string
	if err := json.Unmarshal(fixture, &samples); err != nil {
		t.Fatal(err)
	}
	for _, vendor := range []string{"claude-code", "codex"} {
		t.Run(vendor, func(t *testing.T) {
			a, token := historyRecordApp(t)
			var body bytes.Buffer
			z := gzip.NewWriter(&body)
			if _, err := z.Write([]byte(samples[vendor])); err != nil {
				t.Fatal(err)
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.POST("/v1/sessions/archive", a.postSessionArchive)
			req := httptest.NewRequest(http.MethodPost, "/v1/sessions/archive?sessionId=s-record", &body)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Kite-Archive-Vendor", vendor)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("upload: %d %s", w.Code, w.Body.String())
			}
			ctx := context.Background()
			row, ok, err := a.archiveRepo.(archiveRecordStore).LatestArchiveBySession(ctx, "s-record")
			if err != nil || !ok {
				t.Fatalf("archive missing: %v", err)
			}
			stored, err := a.archiveStore.Get(ctx, row.KeyJSONL)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range bytes.Split(bytes.TrimSuffix(stored, []byte("\n")), []byte("\n")) {
				if !json.Valid(line) {
					t.Fatalf("invalid JSONL: %s", line)
				}
			}
			if bytes.Contains(stored, []byte("ordinary9876")) || bytes.Contains(stored, []byte("abcd1234")) {
				t.Fatal("secret remained")
			}
			a.backfillOneRecord(ctx, row)
			state, found, err := a.archiveRepo.(archiveRecordStore).ArchiveRecordState(ctx, row.ID)
			if err != nil || !found || state.State != wire.ConvRecordStateReady || state.Failure != "" {
				t.Fatalf("backfill: %+v found=%v err=%v", state, found, err)
			}
		})
	}
}

func TestDiscoveredPTYAgentArchivesAfterEnding(t *testing.T) {
	agents := loadCapabilityFixture(t)
	index := slices.IndexFunc(agents, func(info wire.AgentInfo) bool { return info.Name == "qwen-code" })
	mcpCheck.True(t, index >= 0 && agents[index].Installed, "fixture must contain discovered Qwen")
	qwen := agents[index]
	const sid, text = "s-qwen-archive", "终端会话的回放正文"
	app, token := historyRecordApp(t)
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: sid, MachineID: "m-record", Agent: qwen.Name, Vendor: qwen.Vendor, TUI: true, StartedBy: "u-record",
	})
	app.handleDaemonFrame("m-record", mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid}))
	var body bytes.Buffer
	zip := gzip.NewWriter(&body)
	_, _ = zip.Write([]byte(text))
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.POST("/v1/sessions/archive", app.postSessionArchive)
	request := httptest.NewRequest(http.MethodPost, "/v1/sessions/archive?sessionId="+sid, &body)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Kite-Archive-Vendor", qwen.Vendor)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	row, found, err := app.archiveRepo.(archiveRecordStore).LatestArchiveBySession(t.Context(), sid)
	stored, readErr := app.archiveStore.Get(t.Context(), row.KeyJSONL)
	if session, _ := app.sessions.Get(sid); session.EndedAt == nil || !found || err != nil || readErr != nil || response.Code != http.StatusOK ||
		!bytes.Contains(stored, []byte(text)) || !bytes.Contains(stored, []byte(`"assistant"`)) {
		t.Fatalf("missing replayable archive: end=%v upload=%s archive=%v / %v body=%q", session.EndedAt, response.Body.String(), err, readErr, stored)
	}
}

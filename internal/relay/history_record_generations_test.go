package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

type generationStore struct {
	archiveStore
	mu   sync.Mutex
	puts int
	fail bool
}

func (s *generationStore) Put(ctx context.Context, key string, body []byte, mime string) error {
	s.mu.Lock()
	s.puts++
	fail := s.fail
	s.mu.Unlock()
	if fail {
		return errors.New("injected object failure")
	}
	return s.archiveStore.Put(ctx, key, body, mime)
}
func (s *generationStore) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.puts }
func generationApp(t *testing.T, mysql bool) (*App, string, *generationStore) {
	t.Helper()
	a, token := historyRecordApp(t)
	if mysql {
		pg, ctx := historyTestMySQL(t)
		for _, query := range []string{`DELETE FROM session_record_text WHERE owner='u-record'`, `DELETE FROM session_archives WHERE account_id='u-record'`, `DELETE FROM storage_inventory WHERE owner='u-record'`} {
			if _, err := pg.db.ExecContext(ctx, query); err != nil {
				t.Fatal(err)
			}
		}
		repo := NewMysqlSessionRepo(pg)
		session, _ := a.sessions.Get("s-record")
		mcpCheck.NoError(t, repo.SaveSession(session))
		a.db, a.archiveRepo, a.sessions.repo = pg, NewMysqlArchiveRepo(pg), repo
	}
	store := &generationStore{archiveStore: a.archiveStore}
	a.archiveStore = store
	return a, token, store
}
func generationRecord(ended int64, texts ...string) wire.ConvRecord {
	p := convproj.New(convproj.Options{SessionID: "s-record", Vendor: convproj.VendorDSH})
	for i, text := range texts {
		p.DSHUser(string(rune('a'+i)), text, 1000+int64(i)*1000, "", "kite", nil, nil)
	}
	rec := p.Record(convproj.RecordOptions{MachineID: "m-record", EndedAt: ended, Complete: true})
	rec.EndedAt = ended
	return rec
}
func uploadGeneration(a *App, token, archive string, rec wire.ConvRecord) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(rec)
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	_, _ = z.Write(raw)
	_ = z.Close()
	r := gin.New()
	r.POST("/record", a.postSessionRecord)
	req := httptest.NewRequest(http.MethodPost, "/record?sessionId=s-record&archiveId="+archive, &body)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
func generationBackends(t *testing.T, fn func(*testing.T, bool)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { fn(t, false) })
	t.Run("mysql", func(t *testing.T) { fn(t, true) })
}
func TestRecordOnlyContinuedLifecycleKeepsNativeHistory(t *testing.T) {
	generationBackends(t, func(t *testing.T, mysql bool) {
		a, token, _ := generationApp(t, mysql)
		ctx := context.Background()
		if _, _, err := a.sessions.DoneDurable("s-record", "", true); err != nil {
			t.Fatal(err)
		}
		if w := uploadGeneration(a, token, "", generationRecord(2000, "first lifecycle")); w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte("record_exists")) {
			t.Fatal(w.Body.String())
		}
		if _, ok := a.sessions.Reopen("s-record", true); !ok {
			t.Fatal("reopen")
		}
		if _, _, err := a.sessions.DoneDurable("s-record", "", true); err != nil {
			t.Fatal(err)
		}
		if w := uploadGeneration(a, token, "", generationRecord(4000, "first lifecycle", "second lifecycle")); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"state":"ready"`)) || bytes.Contains(w.Body.Bytes(), []byte("record_exists")) {
			t.Fatal(w.Body.String())
		}
		snap, code := a.recordSnapshotForTool(ctx, "u-record", wire.ConvSnapshotRequest{SessionID: "s-record", BeforeSeq: 0, Limit: 20})
		if code != "" || len(snap.Items) != 2 || snap.Items[1].Text != "second lifecycle" {
			t.Fatalf("history %s %+v", code, snap.Items)
		}
		old := recordOnlyArchiveID("u-record", "m-record", "s-record", 2000)
		st, _, err := a.archiveRepo.(archiveRecordStore).ArchiveRecordState(ctx, old)
		if err != nil || st.State != wire.ConvRecordStateSuperseded {
			t.Fatalf("old=%+v %v", st, err)
		}
		if mysql {
			var oldN, newN int
			_ = a.sqlDB().QueryRow(`SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, old).Scan(&oldN)
			_ = a.sqlDB().QueryRow(`SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, recordOnlyArchiveID("u-record", "m-record", "s-record", 4000)).Scan(&newN)
			if oldN != 0 || newN != 1 {
				t.Fatalf("search generations old=%d new=%d", oldN, newN)
			}
		}
	})
}
func TestRecordOnlySameLifecycleRetryIsIdempotent(t *testing.T) {
	generationBackends(t, func(t *testing.T, mysql bool) {
		a, token, store := generationApp(t, mysql)
		rec := generationRecord(2000, "once")
		// Race the initial missing-row case, then retry after commit as well.
		// MySQL rolls back gap-lock deadlocks; eight racers must still all succeed.
		racers := 2
		if mysql {
			racers = 8
		}
		start := make(chan struct{})
		out := make(chan *httptest.ResponseRecorder, racers)
		for i := 0; i < racers; i++ {
			go func() { <-start; out <- uploadGeneration(a, token, "", rec) }()
		}
		close(start)
		exists := 0
		for i := 0; i < racers; i++ {
			w := <-out
			if w.Code != 200 {
				t.Fatalf("concurrent=%d %s", w.Code, w.Body.String())
			}
			if bytes.Contains(w.Body.Bytes(), []byte("record_exists")) {
				exists++
			}
		}
		if exists != racers-1 {
			t.Fatalf("concurrent retries=%d", exists)
		}
		if w := uploadGeneration(a, token, "", rec); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("record_exists")) {
			t.Fatal(w.Body.String())
		}
		rows, err := a.archiveRepo.ListByAccount(context.Background(), "u-record", 0)
		if err != nil || len(rows) != 1 || store.count() != 1 {
			t.Fatalf("rows=%d puts=%d err=%v", len(rows), store.count(), err)
		}
	})
}
func TestRecordOnlyLateOlderGenerationStaysSuperseded(t *testing.T) {
	generationBackends(t, func(t *testing.T, mysql bool) {
		a, token, store := generationApp(t, mysql)
		for _, e := range []int64{4000, 2000} {
			w := uploadGeneration(a, token, "", generationRecord(e, "generation"))
			want := "ready"
			if e == 2000 {
				want = "superseded"
			}
			if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"state":"`+want+`"`)) {
				t.Fatal(w.Body.String())
			}
		}
		ctx := context.Background()
		row, _, ok := a.currentRecord(ctx, "u-record", "s-record")
		if !ok || !row.ArchivedAt.Equal(time.UnixMilli(4000)) {
			t.Fatalf("current=%+v", row)
		}
		oldID := recordOnlyArchiveID("u-record", "m-record", "s-record", 2000)
		st, _, err := a.archiveRepo.(archiveRecordStore).ArchiveRecordState(ctx, oldID)
		if err != nil || st.State != "superseded" {
			t.Fatalf("old=%+v %v", st, err)
		}
		// A superseded native retry must not rewrite its immutable object.
		w := uploadGeneration(a, token, "", generationRecord(2000, "generation"))
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"error":"record_exists"`)) || !bytes.Contains(w.Body.Bytes(), []byte(`"state":"superseded"`)) || store.count() != 2 {
			t.Fatalf("retry=%s puts=%d", w.Body.String(), store.count())
		}
		if mysql {
			var n int
			if err := a.sqlDB().QueryRow(`SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, oldID).Scan(&n); err != nil || n != 0 {
				t.Fatalf("old indexed=%d %v", n, err)
			}
		}
	})
}
func TestRecordOnlyDeletedGenerationNotResurrected(t *testing.T) {
	generationBackends(t, func(t *testing.T, mysql bool) {
		a, token, store := generationApp(t, mysql)
		rec := generationRecord(2000, "private")
		if w := uploadGeneration(a, token, "", rec); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		id := recordOnlyArchiveID("u-record", "m-record", "s-record", 2000)
		if mysql {
			if _, err := a.sqlDB().Exec(`UPDATE session_archives SET state='trashed' WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
		} else {
			row, _, _ := a.archiveRepo.Get(context.Background(), id)
			row.Status = archiveStatusDeleted
			if err := a.archiveRepo.Save(context.Background(), row); err != nil {
				t.Fatal(err)
			}
		}
		if w := uploadGeneration(a, token, "", rec); w.Code != 404 || !bytes.Contains(w.Body.Bytes(), []byte("archive_not_found")) || store.count() != 1 {
			t.Fatalf("deleted=%d %s puts=%d", w.Code, w.Body.String(), store.count())
		}
		if mysql {
			var state string
			_ = a.sqlDB().QueryRow(`SELECT state FROM session_archives WHERE id=?`, id).Scan(&state)
			if state != "trashed" {
				t.Fatal(state)
			}
		} else {
			row := a.archiveRepo.(*memArchiveRepo).rows[id]
			if row.Status != archiveStatusDeleted {
				t.Fatal(row)
			}
		}
	})
}
func TestRecordUploadRejectsImplausibleEndedAt(t *testing.T) {
	generationBackends(t, func(t *testing.T, mysql bool) {
		a, token, store := generationApp(t, mysql)
		for _, archive := range []string{"", "file-archive"} {
			if archive != "" {
				if err := a.archiveRepo.Save(context.Background(), SessionArchive{ID: archive, AccountID: "u-record", MachineID: "m-record", SessionID: "s-record", KeyJSONL: "sessions/file.jsonl.gz", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			for _, ended := range []int64{0, time.Now().Add(time.Hour).UnixMilli(), 500} {
				rec := generationRecord(ended, "invalid")
				rec.StartedAt = 1000
				w := uploadGeneration(a, token, archive, rec)
				if w.Code != 400 || !bytes.Contains(w.Body.Bytes(), []byte("record_invalid")) {
					t.Fatalf("invalid=%d %s", w.Code, w.Body.String())
				}
			}
		}
		if store.count() != 0 {
			t.Fatal("invalid upload wrote object")
		}
	})
}
func TestRecordOnlyFailedWriteLeavesNoPendingRow(t *testing.T) {
	generationBackends(t, func(t *testing.T, mysql bool) {
		a, token, store := generationApp(t, mysql)
		store.fail = true
		if w := uploadGeneration(a, token, "", generationRecord(2000, "fail")); w.Code != 500 {
			t.Fatal(w.Body.String())
		}
		rows, err := a.archiveRepo.ListByAccount(context.Background(), "u-record", 0)
		if err != nil || len(rows) != 0 {
			t.Fatalf("pending rows=%v %v", rows, err)
		}
	})
}

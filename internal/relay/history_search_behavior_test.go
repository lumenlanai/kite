package relay

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type historySearchTestRig struct {
	app   *App
	db    *sql.DB
	ctx   context.Context
	owner string
}

func newHistorySearchTestRig(t *testing.T) historySearchTestRig {
	t.Helper()
	pg, ctx := historyTestMySQL(t)
	const owner = "xkg-search-behavior"
	for _, statement := range []string{`DELETE FROM session_record_text WHERE owner=?`, `DELETE FROM session_archives WHERE account_id=?`, `DELETE FROM agent_tasks WHERE owner=?`} {
		if _, err := pg.db.ExecContext(ctx, statement, owner); err != nil {
			t.Fatal(err)
		}
	}
	a := newTestApp()
	a.db = pg
	a.archiveRepo = NewMysqlArchiveRepo(pg)
	return historySearchTestRig{app: a, db: pg.db, ctx: ctx, owner: owner}
}
func (r historySearchTestRig) add(t *testing.T, id, title, note, body string, deleted bool) SessionArchive {
	t.Helper()
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	task := "tk_xkg_search_" + id
	sid := "s-xkg-search-" + id
	var deletion any
	if deleted {
		deletion = at
	}
	if _, err := r.db.ExecContext(r.ctx, `INSERT INTO agent_tasks(id,owner,main_session_id,title,end_note,created_at,updated_at,ended_at,history_at,deleted_at,state) VALUES (?,?,?,?,?,?,?,?,?,?,'ended')`, task, r.owner, sid, title, note, at.Add(-time.Hour), at, at, at, deletion); err != nil {
		t.Fatal(err)
	}
	row := SessionArchive{ID: "arch_xkg_search_" + id, SessionID: sid, AccountID: r.owner, MachineID: "m1", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: at}
	if err := r.app.archiveRepo.Save(r.ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := r.app.archiveRepo.(archiveRecordStore).SetArchiveRecord(r.ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, At: at}); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if err := replaceRecordText(r.ctx, r.db, r.owner, row.ID, sid, task, body); err != nil {
			t.Fatal(err)
		}
	}
	return row
}
func (r historySearchTestRig) search(t *testing.T, q string) wire.HistorySearchPage {
	t.Helper()
	page, err := r.app.searchHistory(r.ctx, r.owner, q, 20, "")
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	return page
}

func TestHistorySearchRanking(t *testing.T) {
	r := newHistorySearchTestRig(t)
	r.add(t, "title", "发布标题", "", "其他正文", false)
	r.add(t, "outcome", "其他标题", "发布结局", "其他正文", false)
	r.add(t, "content", "其他标题", "", "发布正文", false)
	// Ranking must win over recency; equal dates and correlated IDs can hide a
	// missing rank comparator by accidentally producing the expected order.
	if _, err := r.db.ExecContext(r.ctx, `UPDATE agent_tasks SET history_at=DATE_SUB(history_at, INTERVAL 1 HOUR) WHERE owner=? AND id=?`, r.owner, "tk_xkg_search_title"); err != nil {
		t.Fatal(err)
	}
	page := r.search(t, "发布")
	want := []string{wire.HistoryHitTitle, wire.HistoryHitOutcome, wire.HistoryHitContent}
	if len(page.Items) != len(want) {
		t.Fatalf("hits=%+v", page.Items)
	}
	for i, item := range page.Items {
		if item.Hit.Field != want[i] {
			t.Fatalf("ranking=%+v", page.Items)
		}
	}
}
func TestHistorySearchOneChar(t *testing.T) {
	r := newHistorySearchTestRig(t)
	r.add(t, "one", "中间的标题", "", "中文正文", false)
	// Title/outcome lookup must remain usable even while the fulltext table is
	// unavailable. This detects an accidental body lookup for one-character q.
	if _, err := r.db.ExecContext(r.ctx, `RENAME TABLE session_record_text TO xkg_record_text_one_char_hold`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := r.db.ExecContext(r.ctx, `RENAME TABLE xkg_record_text_one_char_hold TO session_record_text`); err != nil {
			t.Fatal(err)
		}
	}()
	page := r.search(t, "中")
	if len(page.Items) != 1 || page.Items[0].Hit.Field != wire.HistoryHitTitle {
		t.Fatalf("one-char hits=%+v", page.Items)
	}
}
func TestHistorySearchEscapesOperators(t *testing.T) {
	r := newHistorySearchTestRig(t)
	r.add(t, "ops", "标题", "", "发布 脚本说明", false)
	page := r.search(t, "+发布 -脚本")
	if len(page.Items) != 1 || page.Items[0].Hit.Field != wire.HistoryHitContent {
		t.Fatalf("operators became boolean query: %+v", page.Items)
	}
	if page = r.search(t, "***\"\"@@"); len(page.Items) != 0 {
		t.Fatalf("operator-only query broadened: %+v", page.Items)
	}
}
func TestHistorySearchEscapesWildcards(t *testing.T) {
	r := newHistorySearchTestRig(t)
	for _, row := range []struct{ id, title string }{{"percent", "完成 50%"}, {"percent_false", "完成 500"}, {"underscore", "名称 a_b"}, {"underscore_false", "名称 axb"}, {"slash", `路径 c:\x`}, {"slash_false", `路径 c:x`}} {
		r.add(t, row.id, row.title, "", "", false)
	}
	for _, q := range []string{"50%", "a_b", `c:\x`} {
		page := r.search(t, q)
		if len(page.Items) != 1 || page.Items[0].Hit.Field != wire.HistoryHitTitle {
			t.Fatalf("literal %q hits=%+v", q, page.Items)
		}
	}
}
func TestHistorySearchSkipsDeletedTask(t *testing.T) {
	r := newHistorySearchTestRig(t)
	r.add(t, "deleted", "无匹配标题", "", "只属于删除会话的机密正文", true)
	if page := r.search(t, "机密正文"); len(page.Items) != 0 {
		t.Fatalf("deleted task leaked: %+v", page.Items)
	}
}
func TestRecordTextReplacedOnSupersede(t *testing.T) {
	r := newHistorySearchTestRig(t)
	old := r.add(t, "superseded", "普通标题", "", "同一句正文", false)
	next := old
	next.ID += "_new"
	next.ArchivedAt = next.ArchivedAt.Add(time.Hour)
	if err := r.app.archiveRepo.Save(r.ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := r.app.archiveRepo.(archiveRecordStore).SetArchiveRecord(r.ctx, next, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := replaceRecordText(r.ctx, r.db, r.owner, next.ID, next.SessionID, "tk_xkg_search_superseded", "同一句正文"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := r.db.QueryRowContext(r.ctx, `SELECT COUNT(*) FROM session_record_text WHERE archive_id=?`, old.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("superseded text remains: %d %v", count, err)
	}
	page := r.search(t, "同一句")
	if len(page.Items) != 1 || page.Items[0].ArchiveID != next.ID {
		t.Fatalf("current text search=%+v", page.Items)
	}
}

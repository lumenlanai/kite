package relay

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
)

func historyTestMySQL(t *testing.T) (*MySQLStore, context.Context) {
	t.Helper()
	pg, done := openTestMySQL(t, mysqlDSN(t))
	t.Cleanup(done)
	ctx := dbpolicytest.FixtureContext(context.Background())
	var version string
	if err := pg.db.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	t.Logf("SELECT VERSION() = %s", version)
	if version != "8.0.13" {
		t.Fatalf("expected MySQL 8.0.13, got %s", version)
	}
	return pg, ctx
}

func TestHistoryAtBackfillJobIdempotent(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	store := newMysqlAgentTaskStoreCA2(pg)
	a := newTestApp()
	a.tasks = store
	a.cfg.HistoryBackfillEnable = true
	const owner = "xkg-history-at"
	if _, err := pg.db.ExecContext(ctx, `DELETE FROM agent_tasks WHERE owner=?`, owner); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	insert := func(id string, ended, history any) {
		t.Helper()
		if _, err := pg.db.ExecContext(ctx, `INSERT INTO agent_tasks(id,owner,title,created_at,updated_at,ended_at,history_at) VALUES (?,?,?,?,?,?,?)`, id, owner, id, base, base, ended, history); err != nil {
			t.Fatal(err)
		}
	}
	insert("tk_xkg_history_missing", base, nil)
	insert("tk_xkg_history_opened", base, base.Add(time.Hour))
	insert("tk_xkg_history_active", nil, nil)
	insert("tk_xkg_history_new_end", nil, nil)
	if _, _, err := store.EndTask(ctx, owner, "tk_xkg_history_new_end", AgentTaskEnd{At: base.Add(2 * time.Hour), Reason: taskEndSessionsEnded, By: "system"}); err != nil {
		t.Fatal(err)
	}
	snapshot := func() []AgentTask {
		t.Helper()
		rows, err := store.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE owner=? ORDER BY id`, owner, false, owner)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before := snapshot()
	n, err := a.runHistoryAtBackfill(ctx)
	if err != nil || n != 1 {
		t.Fatalf("first batch=%d/%v", n, err)
	}
	after := snapshot()
	for i, row := range after {
		if row.ID == "tk_xkg_history_missing" {
			if row.HistoryAt == nil || !row.HistoryAt.Equal(base) {
				t.Fatal("missing history_at not backfilled from ended_at")
			}
			before[i].HistoryAt = &base
		}
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("backfill changed a non-NULL history, active task, newly ended task, or unrelated columns")
	}
	n, err = a.runHistoryAtBackfill(ctx)
	if err != nil || n != 0 || !reflect.DeepEqual(after, snapshot()) {
		t.Fatalf("second run was not idempotent: %d/%v", n, err)
	}
	// Opening after discovery wins over the job's conditional update.
	insert("tk_xkg_history_race", base, nil)
	if _, _, err := store.TouchTaskHistory(ctx, owner, "tk_xkg_history_race", base.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := store.backfillTaskHistoryAt(ctx, "tk_xkg_history_race"); err != nil || n != 0 {
		t.Fatalf("overwrote a concurrently opened history: %d/%v", n, err)
	}
	// The scheduler batch is bounded even when many old rows remain.
	for i := 0; i < 501; i++ {
		insert(fmt.Sprintf("tk_xkg_history_batch_%03d", i), base, nil)
	}
	if n, err := a.runHistoryAtBackfill(ctx); err != nil || n != 500 {
		t.Fatalf("batch must update exactly 500: %d/%v", n, err)
	}
	if n, err := a.runHistoryAtBackfill(ctx); err != nil || n != 1 {
		t.Fatalf("reentrant remaining batch: %d/%v", n, err)
	}
	a.cfg.HistoryBackfillEnable = false
	insert("tk_xkg_history_disabled", base, nil)
	if n, err := a.runHistoryAtBackfill(ctx); err != nil || n != 0 {
		t.Fatalf("disabled job wrote rows: %d/%v", n, err)
	}
}

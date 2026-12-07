package relay

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
)

// 打开一条已结束会话只写 history_at，历史分组随之把它排到最前；起止时间一个字不动，
// 翻页游标跨过并列的 history_at 不丢行。真库（mysql:8.0.13）。
func TestTaskOpenedMovesToHistoryTop(t *testing.T) {
	dsn := mysqlDSN(t)
	pg, done := openTestMySQL(t, dsn)
	defer done()
	ctx := dbpolicytest.FixtureContext(context.Background())
	if _, err := pg.db.ExecContext(ctx, "DELETE FROM agent_tasks WHERE owner='xkh-hist'"); err != nil {
		t.Fatalf("清表: %v", err)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	insert := func(id string, ended, history time.Time) {
		t.Helper()
		if _, err := pg.db.ExecContext(ctx, `INSERT INTO agent_tasks
			(id, owner, title, created_at, updated_at, ended_at, history_at, state, end_note)
			VALUES (?, 'xkh-hist', ?, ?, ?, ?, ?, 'ended', '')`,
			id, "会话 "+id, ended.Add(-time.Hour), ended, ended, history); err != nil {
			t.Fatalf("插入 %s: %v", id, err)
		}
	}
	insert("tk_hist_0", base, base)
	insert("tk_hist_1", base.Add(time.Hour), base.Add(time.Hour))
	insert("tk_hist_2", base.Add(2*time.Hour), base.Add(2*time.Hour))

	store := newMysqlAgentTaskStoreCA2(pg)
	page, err := store.ListTasksPage(ctx, "xkh-hist", AgentTaskPageQuery{Ended: true, Limit: 10})
	if err != nil {
		t.Fatalf("列表: %v", err)
	}
	if len(page) != 3 || page[0].ID != "tk_hist_2" {
		t.Fatalf("初始顺序 = %v", idsOf(page))
	}
	// 打开最旧的一条：它移到最前，起止时间不变。
	openedAt := base.Add(10 * time.Hour)
	gotAt, changed, err := store.TouchTaskHistory(ctx, "xkh-hist", "tk_hist_0", openedAt)
	if err != nil || !changed {
		t.Fatalf("TouchTaskHistory = %v/%v", changed, err)
	}
	if !gotAt.Equal(openedAt) {
		t.Fatalf("historyAt = %v，期望 %v", gotAt, openedAt)
	}
	got, found, err := store.GetTask(ctx, "tk_hist_0")
	if err != nil || !found {
		t.Fatalf("读回失败: %v", err)
	}
	if got.EndedAt == nil || !got.EndedAt.Equal(base) || !got.CreatedAt.Equal(base.Add(-time.Hour)) {
		t.Fatalf("起止时间被改动了：created=%v ended=%v", got.CreatedAt, got.EndedAt)
	}
	page, err = store.ListTasksPage(ctx, "xkh-hist", AgentTaskPageQuery{Ended: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page[0].ID != "tk_hist_0" {
		t.Fatalf("打开后第一条 = %s，期望 tk_hist_0（顺序 %v）", page[0].ID, idsOf(page))
	}

	// 并列 history_at：游标跨页不丢行。
	if _, err := pg.db.ExecContext(ctx, "UPDATE agent_tasks SET history_at=? WHERE owner='xkh-hist'", openedAt); err != nil {
		t.Fatal(err)
	}
	first, err := store.ListTasksPage(ctx, "xkh-hist", AgentTaskPageQuery{Ended: true, Limit: 1})
	if err != nil || len(first) == 0 {
		t.Fatalf("第一页: %v %v", idsOf(first), err)
	}
	// 存储层按契约多取一行（Limit+1）让调用方判断有没有下一页；这里自己截断。
	seen := map[string]bool{first[0].ID: true}
	cur := &cursorPos{Key: agentTaskEndedKey(first[0]), ID: first[0].ID}
	for i := 0; i < 5; i++ {
		next, err := store.ListTasksPage(ctx, "xkh-hist", AgentTaskPageQuery{Ended: true, Limit: 1, After: cur})
		if err != nil {
			t.Fatal(err)
		}
		if len(next) == 0 {
			break
		}
		if seen[next[0].ID] {
			t.Fatalf("翻页重复出现 %s", next[0].ID)
		}
		seen[next[0].ID] = true
		cur = &cursorPos{Key: agentTaskEndedKey(next[0]), ID: next[0].ID}
	}
	if len(seen) != 3 {
		t.Fatalf("并列 history_at 翻页只看到 %d 条，期望 3：%v", len(seen), seen)
	}
}

func idsOf(rows []AgentTask) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s@%d", r.ID, agentTaskEndedKey(r)))
	}
	return out
}

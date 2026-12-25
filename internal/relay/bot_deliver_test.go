package relay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func TestBotDeliversToGroupDecideAndNotify(t *testing.T) {
	a, api, clock, _ := botTestApp(t, "2026-12-14T16:00:00Z")
	store, _ := groupFileTestStore(t, "local")
	a.groupObjects.store = store
	seedTUISession(t, a, "m-bot", "s-bot-group-a", "claude-code")
	seedTUISession(t, a, "m-bot", "s-bot-group-b", "claude-code")
	g := api.create("s-bot-group-a", "s-bot-group-b")
	b := botTestCreate(t, api, "deliver", wire.BotTrigger{Kind: "daily", Time: "19:00"}, "skip", wire.BotLimits{},
		wire.BotDelivery{GroupID: g.GroupID, Decide: true, Notify: true})
	state, err := a.groups.store.get(t.Context(), groupTestOwner, g.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	initialAsks, initialRound := len(state.Asks), state.Topic.Round
	paths := "/v1/bots/" + b.BotID
	var try struct{ Run wire.BotRunView }
	api.json(http.MethodPost, paths+"/try", map[string]string{"idemKey": "delivery"}, &try)
	run, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
	if err != nil {
		t.Fatal(err)
	}
	longResult := "## 摘要\n\n**结论**：`go test ./...` 通过，见[发布说明](https://example.com/v1_2_3)。\n\n* 第一项\n1. _第二项_ 与 snake_case_name\n> - [x] 已合入\n\n" +
		"| 项 | 结果 |\n|---|---|\n| 构建 | ~~失败~~ 通过 |\n\n```sh\n# 注释\n```\n" + strings.Repeat("交付内容", 180)
	const plainStart = "摘要\n\n结论：go test ./... 通过，见发布说明 (https://example.com/v1_2_3)。\n\n- 第一项\n1. 第二项 与 snake_case_name\n- ☑ 已合入\n\n项 | 结果\n构建 | 失败 通过\n\n# 注释\n交付内容"
	if err := a.finishBotRun(t.Context(), run, "delivering", "", longResult, nil, nil, clock.now()); err != nil {
		t.Fatal(err)
	}
	run = botWaitForRun(t, a, run.RunID, "done")
	if len(run.Delivered) != 3 || run.ResultRef == "" || !strings.HasPrefix(run.Summary, "## 摘要\n\n**结论**") {
		t.Fatalf("result receipts = %+v, ref = %q", run.Delivered, run.ResultRef)
	}
	if _, _, err := a.bots.casRun(t.Context(), groupTestOwner, run.RunID, "done", "delivering", nil); err != nil {
		t.Fatal(err)
	}
	if err := a.deliverBotRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	state, _ = a.groups.store.get(t.Context(), groupTestOwner, g.GroupID)
	if len(state.Asks) != initialAsks || state.Topic.Round != initialRound {
		t.Fatalf("bot changed ask count %d or round %d", len(state.Asks), state.Topic.Round)
	}
	messages, err := a.groups.store.messages(t.Context(), groupTestOwner, g.GroupID, groupMessageQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, msg := range messages {
		if msg.AuthorKind == "bot" {
			count++
			if state.Members[msg.AuthorMemberID].Kind != "bot" || msg.FullPath == "" || len([]rune(msg.Text)) > 600 || msg.Text != run.Summary {
				t.Fatalf("invalid automation group message: %+v", msg)
			}
		}
	}
	if count != 1 {
		t.Fatalf("automation messages after delivery replay = %d", count)
	}
	decision, ok, err := a.decisions.GetDecision(t.Context(), groupTestOwner, "bk_"+run.RunID)
	if err != nil || !ok || a.decisionViewOf(decision).Kind != "bot_result" || !strings.HasPrefix(decision.Question, plainStart) {
		t.Fatalf("result card = %+v, found=%t, err=%v", decision, ok, err)
	}
	notices, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.result", time.Time{}, 10)
	if err != nil || len(notices) != 1 || !strings.HasPrefix(notices[0].Body, plainStart) {
		t.Fatalf("result notifications after replay = %+v, err=%v", notices, err)
	}
	var listed struct{ Items []wire.BotRunView }
	api.json(http.MethodGet, paths+"/runs", nil, &listed)
	if len(listed.Items) != 1 || listed.Items[0].Summary != run.Summary || !strings.HasPrefix(listed.Items[0].SummaryText, plainStart) {
		t.Fatalf("listed runs = %+v", listed.Items)
	}
	// 全文没存下：群里先说这句，后面仍是原文。
	a.groupObjects.store = &botFailingStore{ObjectStore: store, err: fs.ErrPermission, failures: 9}
	api.json(http.MethodPost, paths+"/try", map[string]string{"idemKey": "unsaved"}, &try)
	run, _, err = a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
	err = errors.Join(err, a.finishBotRun(t.Context(), run, "delivering", "", longResult, nil, nil, clock.now()))
	a.groupObjects.store = store
	messages, listErr := a.groups.store.messages(t.Context(), groupTestOwner, g.GroupID, groupMessageQuery{Limit: 1})
	if errors.Join(err, listErr) != nil || len(messages) != 1 || strings.HasPrefix(messages[0].Text, "##") || !strings.Contains(messages[0].Text, "\n\n## 摘要\n\n**结论**") {
		t.Fatalf("group message without the full text = %+v, err=%v", messages, errors.Join(err, listErr))
	}
	_, err = a.groupMutate(t.Context(), groupTestOwner, g.GroupID, func(tx *groupTransaction) error {
		tx.state.Topic.State = "ended"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	api.json(http.MethodPost, paths+"/try", map[string]string{"idemKey": "closed-topic"}, &try)
	run, _, err = a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.finishBotRun(t.Context(), run, "delivering", "", "Result after topic end", nil, nil, clock.now()); err != nil {
		t.Fatal(err)
	}
	run = botWaitForRun(t, a, run.RunID, "done")
	if len(run.Delivered) != 3 || run.Delivered[0].Error != "bot_group_topic_closed" ||
		run.Delivered[1].Error != "" || run.Delivered[2].Error != "" {
		t.Fatalf("closed topic receipts = %+v", run.Delivered)
	}
	filler := strings.Repeat("字", 590)
	// 通知三档：有没有末行 ALL_OK 各一次。ALL_OK 只在「有异常才」里被摘掉。
	for i, row := range []struct {
		level, text, summary string
		notices              int
	}{
		{"always", "磁盘正常", "磁盘正常", 1},
		{"always", "NO_REPLY", "NO_REPLY", 1},
		{"issues", "磁盘满了", "磁盘满了", 1},
		{"issues", "清理完毕\nALL_OK", "清理完毕", 0},
		{"issues", "NO_REPLY", "NO_REPLY", 1},
		{"never", "磁盘满了", "磁盘满了", 0},
		{"never", "清理完毕\nALL_OK", "清理完毕\nALL_OK", 0},
		// 截到 600 字：切在加粗、代码中间的补上收尾，切在链接、标记本身中间的整段去掉。
		{"never", filler + " **加粗的结论很长很长**", filler + " **加粗的结…**", 0},
		{"never", filler + "`go test ./...`", filler + "`go test…`", 0},
		{"never", filler + "见[发布说明](https://example.com/v1)", filler + "见…", 0},
		{"never", filler + "一二三四五六七**加粗**", filler + "一二三四五六七…", 0},
	} {
		level := botTestCreate(t, api, fmt.Sprint("notify ", i), wire.BotTrigger{Kind: "daily", Time: "19:00"}, "skip",
			wire.BotLimits{}, wire.BotDelivery{NotifyWhen: row.level})
		api.json(http.MethodPost, "/v1/bots/"+level.BotID+"/try", map[string]string{"idemKey": "level"}, &try)
		run, _, err = a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.finishBotRun(t.Context(), run, "delivering", "", row.text, nil, nil, clock.now()); err != nil {
			t.Fatal(err)
		}
		run = botWaitForRun(t, a, run.RunID, "done")
		items, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.result", time.Time{}, 50)
		got := 0
		for _, item := range items {
			if item.DedupeKey == "bot:"+run.RunID {
				got++
			}
		}
		if err != nil || got != row.notices || run.Summary != row.summary {
			t.Fatalf("%s %q: %d notifications (want %d), summary %q, %v", row.level, row.text, got, row.notices, run.Summary, err)
		}
	}
}

// botFailingStore 让前 failures 次写入按对象存储的真实错误形态失败。
type botFailingStore struct {
	ext.ObjectStore
	err            error
	failures, puts int
}

func (s *botFailingStore) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if s.puts++; s.puts <= s.failures {
		return fmt.Errorf("Put %q: %w", key, s.err)
	}
	return s.ObjectStore.Put(ctx, key, data, contentType)
}

func TestBotLongResultSaveFailures(t *testing.T) {
	a, api, clock, _ := botTestApp(t, "2026-12-14T16:00:00Z")
	local, _ := groupFileTestStore(t, "local")
	core, logs := observer.New(zap.WarnLevel)
	a.log = zap.New(core)
	b := botTestCreate(t, api, "long", wire.BotTrigger{Kind: "daily", Time: "19:00"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	long := strings.Repeat("今日要闻摘录。", 1700)
	busy := minio.ErrorResponse{StatusCode: http.StatusServiceUnavailable, Code: "SlowDown", Message: "Please reduce your request rate."}
	denied := minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "Access Denied."}
	closed := &url.Error{Op: "Put", URL: "https://objects.invalid/kite/u/userA/bots/x.md", Err: errors.New("Connection closed by foreign host")}
	full := &fs.PathError{Op: "open", Path: "/data/kite/u/userA/bots/x/.put-1", Err: syscall.ENOSPC}
	stopping, stop := context.WithCancel(t.Context())
	stop()
	for _, tc := range []struct {
		name, text    string
		err           error
		failures      int
		state, reason string
		puts, logged  int
		code, kind    string
		stopped       bool
	}{
		{"recovers", long, busy, 2, "done", "", 3, 2, "SlowDown", "other", false},
		{"stays busy", long, busy, 9, "done", "result_not_saved", 3, 3, "SlowDown", "other", false},
		{"denied", long, denied, 9, "done", "result_not_saved", 1, 1, "AccessDenied", "other", false},
		{"connection closed", long, closed, 2, "done", "", 3, 2, "", "network", false},
		{"disk full", long, full, 9, "done", "result_not_saved", 3, 3, "", "disk", false},
		{"stopping", long, nil, 0, "done", "", 1, 0, "", "", true},
		{"stopping and busy", long, busy, 9, "done", "result_not_saved", 1, 1, "SlowDown", "other", true},
		{"secret", long + "\n密码：Abc12345xyz", nil, 0, "failed", "result_secret_like", 0, 1, "", "other", false},
	} {
		store := &botFailingStore{ObjectStore: local, err: tc.err, failures: tc.failures}
		a.groupObjects.store = store
		var try struct{ Run wire.BotRunView }
		api.json(http.MethodPost, "/v1/bots/"+b.BotID+"/try", map[string]string{"idemKey": tc.name}, &try)
		run, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
		if err != nil {
			t.Fatal(err)
		}
		caller := t.Context()
		if tc.stopped {
			caller = stopping
		} // 服务正在退出：已写完的运行只补交付，不重跑。
		if err := a.finishBotRun(caller, run, "delivering", "", tc.text, nil, nil, clock.now()); err != nil && !tc.stopped {
			t.Fatal(err)
		}
		if err := a.recoverBotRuns(t.Context(), clock.now(), true); err != nil {
			t.Fatal(err)
		}
		run = botWaitForRun(t, a, run.RunID, tc.state)
		if run.Reason != tc.reason || store.puts != tc.puts || run.Attempt != 1 {
			t.Fatalf("%s: reason = %q, writes = %d", tc.name, run.Reason, store.puts)
		}
		entries := logs.TakeAll()
		if len(entries) != tc.logged {
			t.Fatalf("%s: log entries = %+v", tc.name, entries)
		}
		for _, entry := range entries {
			fields := entry.ContextMap()
			line := fmt.Sprint(entry.Message, fields)
			if fields["objects"] != "bots" || fields["code"] != tc.code || fields["kind"] != tc.kind || fields["step"] == "" || strings.Contains(line, "userA") ||
				strings.Contains(line, "今日要闻") || strings.Contains(line, "Abc12345xyz") || strings.Contains(line, "kite/u/") {
				t.Fatalf("%s: log = %s", tc.name, line)
			}
		}
		if tc.state == "failed" {
			continue
		}
		var result struct{ Text string }
		api.json(http.MethodGet, "/v1/bots/"+b.BotID+"/runs/"+run.RunID+"/result", nil, &result)
		want := tc.text
		if tc.reason != "" {
			want = run.Summary
		}
		if result.Text != want || !strings.HasPrefix(run.Summary, "今日要闻") {
			t.Fatalf("%s: result has %d characters, summary %q", tc.name, len([]rune(result.Text)), run.Summary)
		}
		notices, _ := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.result", time.Time{}, 10)
		told := false
		for _, notice := range notices {
			if strings.Contains(string(notice.Payload), run.RunID) {
				told = strings.Contains(notice.Body, "全文没存下") || strings.Contains(notice.Body, "full text could not be saved")
				if told != (tc.reason != "") {
					t.Fatalf("%s: notification body = %q", tc.name, notice.Body)
				}
			}
		}
		if tc.reason != "" && !told { // 查不到通知也走这里
			t.Fatalf("%s: no notification says the text was not saved: %+v", tc.name, notices)
		}
	}
}

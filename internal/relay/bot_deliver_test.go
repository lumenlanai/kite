package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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
	longResult := strings.Repeat("交付内容", 180)
	if err := a.finishBotRun(t.Context(), run, "delivering", "", longResult, nil, nil, clock.now()); err != nil {
		t.Fatal(err)
	}
	run = botWaitForRun(t, a, run.RunID, "done")
	if len(run.Delivered) != 3 || run.ResultRef == "" {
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
			if state.Members[msg.AuthorMemberID].Kind != "bot" || msg.FullPath == "" || len([]rune(msg.Text)) > 600 {
				t.Fatalf("invalid automation group message: %+v", msg)
			}
		}
	}
	if count != 1 {
		t.Fatalf("automation messages after delivery replay = %d", count)
	}
	decision, ok, err := a.decisions.GetDecision(t.Context(), groupTestOwner, "bk_"+run.RunID)
	if err != nil || !ok || a.decisionViewOf(decision).Kind != "bot_result" {
		t.Fatalf("result card = %+v, found=%t, err=%v", decision, ok, err)
	}
	notices, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.result", time.Time{}, 10)
	if err != nil || len(notices) != 1 {
		t.Fatalf("result notifications after replay = %+v, err=%v", notices, err)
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
	for _, tc := range []struct {
		name, text    string
		err           error
		failures      int
		state, reason string
		puts, logged  int
		code          string
	}{
		{"recovers", long, busy, 2, "done", "", 3, 2, "SlowDown"},
		{"stays busy", long, busy, 9, "done", "result_not_saved", 3, 3, "SlowDown"},
		{"denied", long, denied, 9, "done", "result_not_saved", 1, 1, "AccessDenied"},
		{"secret", long + "\n密码：Abc12345xyz", nil, 0, "failed", "result_secret_like", 0, 1, ""},
	} {
		store := &botFailingStore{ObjectStore: local, err: tc.err, failures: tc.failures}
		a.groupObjects.store = store
		var try struct{ Run wire.BotRunView }
		api.json(http.MethodPost, "/v1/bots/"+b.BotID+"/try", map[string]string{"idemKey": tc.name}, &try)
		run, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.finishBotRun(t.Context(), run, "delivering", "", tc.text, nil, nil, clock.now()); err != nil {
			t.Fatal(err)
		}
		run = botWaitForRun(t, a, run.RunID, tc.state)
		if run.Reason != tc.reason || store.puts != tc.puts {
			t.Fatalf("%s: reason = %q, writes = %d", tc.name, run.Reason, store.puts)
		}
		entries := logs.TakeAll()
		if len(entries) != tc.logged {
			t.Fatalf("%s: log entries = %+v", tc.name, entries)
		}
		for _, entry := range entries {
			fields := entry.ContextMap()
			line := fmt.Sprint(entry.Message, fields)
			if fields["objects"] != "bots" || fields["code"] != tc.code || fields["step"] == "" ||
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
		notices, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.result", time.Time{}, 10)
		if err != nil {
			t.Fatal(err)
		}
		told := false
		for _, notice := range notices {
			if strings.Contains(string(notice.Payload), run.RunID) {
				told = strings.Contains(notice.Body, "全文没存下") || strings.Contains(notice.Body, "full text could not be saved")
				if told != (tc.reason != "") {
					t.Fatalf("%s: notification body = %q", tc.name, notice.Body)
				}
			}
		}
		if tc.reason != "" && !told {
			t.Fatalf("%s: no notification says the text was not saved: %+v", tc.name, notices)
		}
	}
}

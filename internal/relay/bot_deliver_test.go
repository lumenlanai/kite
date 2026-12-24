package relay

import (
	"net/http"
	"strings"
	"testing"
	"time"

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
	// 通知三档：有没有末行 ALL_OK 各一次。ALL_OK 只在「有异常才」里被摘掉。
	for _, row := range []struct {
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
	} {
		level := botTestCreate(t, api, "notify "+row.level+" "+row.text, wire.BotTrigger{Kind: "daily", Time: "19:00"}, "skip",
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

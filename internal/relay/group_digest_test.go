package relay

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

func TestMemberGetsOnlyNewMessagesSinceLastAsk(t *testing.T) {
	app := newTestApp()
	var clockShift atomic.Int64
	app.deliveries.now = func() time.Time { return time.Now().Add(time.Duration(clockShift.Load())) }
	go app.runGroupWorker(t.Context())
	const machine = "group-digest"
	dc := seedOwnedMachine(app, groupTestOwner, machine, "")
	seedTUISession(t, app, machine, "group-digest-a", "claude-code")
	seedTUISession(t, app, machine, "group-digest-b", "claude-code")
	seedTUISession(t, app, machine, "group-digest-e", "claude-code")
	store, _ := groupFileTestStore(t, "local")
	app.groupObjects = newObjectStorage(store, "")
	api := groupHTTPFor(t, app)
	group := api.create("group-digest-a", "group-digest-b", "group-digest-e")
	path := "/v1/groups/" + group.GroupID
	first := groupReadDelivery(t, dc)
	_, err := app.groupSetNickname(t.Context(), groupCaller{Owner: groupTestOwner, SessionID: first.SessionID}, group.GroupID, "甲方")
	mcpCheck.NoError(t, err)
	groupFinishDelivery(t, app, dc, machine, first, "上一包的独有正文"+strings.Repeat("长", 220))
	second := groupReadDelivery(t, dc)
	groupFinishDelivery(t, app, dc, machine, second, "第二位回应")
	third := groupReadDelivery(t, dc)
	if !strings.Contains(second.Text, "甲方") || !strings.Contains(second.Text, "发言") ||
		!strings.Contains(third.Text, "上一包的独有正文") || !strings.Contains(third.Text, "第二位回应") ||
		!strings.Contains(third.Text, "回应具体观点") || !strings.Contains(third.Text, "kite-group://") {
		t.Fatalf("earlier replies or response instructions missing: %q %q", second.Text, third.Text)
	}
	groupFinishDelivery(t, app, dc, machine, third, "跳过")
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, m := range view.Members {
			if m.State == "thinking" || m.State == "queued" {
				return false
			}
		}
		return len(view.Members) == 3
	})
	firstID := ""
	for _, m := range group.Members {
		if m.SessionID == first.SessionID {
			firstID = m.MemberID
		}
	}
	api.json(http.MethodPost, path+"/messages", map[string]any{"text": "这一包的新问题", "mentions": []string{firstID}}, nil)
	next := groupReadDelivery(t, dc)
	if next.SessionID != first.SessionID || !strings.Contains(next.Text, "这一包的新问题") || strings.Contains(next.Text, "上一包的独有正文") {
		t.Fatalf("unexpected next digest: %+v", next)
	}

	next = groupReadyDelivery(t, app, dc, machine, next)
	app.noteSessionDelivered(machine, wire.TermDelivered{
		SessionID: next.SessionID, DeliveryID: next.DeliveryID, Generation: next.Generation, Outcome: wire.DeliverWritten,
	})
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, member := range view.Members {
			if member.MemberID == firstID {
				return member.State == "thinking"
			}
		}
		return false
	})
	app.noteSessionDelivered(machine, wire.TermDelivered{
		SessionID: next.SessionID, DeliveryID: next.DeliveryID, Generation: next.Generation,
		Outcome: wire.DeliverFailed, Reason: "submit_not_taken",
	})
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, member := range view.Members {
			if member.MemberID == firstID {
				return member.State == "failed"
			}
		}
		return false
	})
	api.json(http.MethodPost, path+"/messages", map[string]any{"text": "超时重试", "mentions": []string{firstID}}, nil)
	retried := groupReadDelivery(t, dc)
	if retried.SessionID != first.SessionID || !strings.Contains(retried.Text, "这一包的新问题") ||
		!strings.Contains(retried.Text, "超时重试") || strings.Contains(retried.Text, "上一包的独有正文") {
		t.Fatalf("failed delivery advanced the digest cursor: %+v", retried)
	}

	nextFor := func(sid, marker string) wire.TermDeliver {
		t.Helper()
		for {
			if d := groupReadDelivery(t, dc); d.SessionID == sid && strings.Contains(d.Text, marker) {
				return d
			}
		}
	}
	memberFor := func(view wire.GroupView, sid string) string {
		t.Helper()
		for _, m := range view.Members {
			if m.SessionID == sid {
				return m.MemberID
			}
		}
		t.Fatalf("%s is not in %+v", sid, view.Members)
		return ""
	}
	// One busy member sits in two groups; the owner merges both queued group
	// packages into one, so that segment is not sent again.
	const shared = "group-digest-c"
	seedTUISession(t, app, machine, shared, "claude-code")
	seedTUISession(t, app, machine, "group-digest-d", "claude-code")
	var groups [2]wire.GroupView
	for i := range groups {
		api.json(http.MethodPost, "/v1/groups", map[string]any{"name": fmt.Sprintf("合并群%d", i), "topic": "合并与裁剪",
			"maxRounds": 20, "maxChars": 900, "members": map[string]any{"pick": []string{shared, "group-digest-d"}},
			"idempotencyKey": fmt.Sprintf("digest-merge-%d", i)}, &groups[i])
		for _, m := range groups[i].Members {
			_, err := app.groupSetNickname(t.Context(), groupCaller{Owner: groupTestOwner, SessionID: m.SessionID}, groups[i].GroupID, m.SessionID)
			mcpCheck.NoError(t, err)
			groupFinishDelivery(t, app, dc, machine, groupReadDelivery(t, dc), "跳过")
		}
		groupWaitView(t, api, "/v1/groups/"+groups[i].GroupID, func(view wire.GroupView) bool {
			return view.Members[0].State == "skipped" && view.Members[1].State == "skipped"
		})
	}
	if _, _, err := app.sessions.transitionPhase(shared, phaseTurnStarted, "", "turn-digest-c", nil); err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{"合并段正文甲", "合并段正文乙"} {
		api.json(http.MethodPost, "/v1/groups/"+groups[i].GroupID+"/messages", map[string]any{"text": text, "mentions": []string{memberFor(groups[i], shared)}}, nil)
	}
	var queued wire.StagedList
	api.json(http.MethodGet, "/v1/sessions/"+shared+"/staged", nil, &queued)
	if len(queued.Items) != 2 {
		t.Fatalf("busy member staged list = %+v", queued)
	}
	api.json(http.MethodPost, "/v1/sessions/"+shared+"/staged/merge", map[string]any{
		"rev": queued.Rev, "ids": []string{queued.Items[0].ID, queued.Items[1].ID}, "newId": "digest-merged",
	}, nil)
	app.groupReconcile(t.Context())
	for _, view := range groups {
		state, err := app.groups.store.get(t.Context(), groupTestOwner, view.GroupID)
		if err != nil {
			t.Fatal(err)
		}
		member := memberFor(view, shared)
		if ask := state.Asks[member]; ask.State != "withdrawn" || ask.Failure != "merged" || state.Members[member].Cursor != ask.ToSeq {
			t.Fatalf("merged ask = %+v, member %+v", ask, state.Members[member])
		}
	}
	if err := app.phaseTurnDone(wire.TurnDone{SessionID: shared, Generation: "turn-digest-c", Code: "success"}); err != nil {
		t.Fatal(err)
	}
	merged := nextFor(shared, "合并段正文甲")
	if !strings.Contains(merged.Text, "合并段正文乙") {
		t.Fatalf("merged delivery = %+v", merged)
	}
	groupFinishDelivery(t, app, dc, machine, merged, "")

	// A long backlog keeps the newest messages and points at the dropped range.
	path0, member0 := "/v1/groups/"+groups[0].GroupID, memberFor(groups[0], shared)
	api.json(http.MethodPost, path0+"/messages", map[string]any{"text": "裁剪引子", "mentions": []string{member0}}, nil)
	intro := nextFor(shared, "裁剪引子")
	if strings.Contains(intro.Text, "合并段正文甲") {
		t.Fatalf("merged segment was sent again: %+v", intro)
	}
	for i := 1; i <= 24; i++ {
		long := fmt.Sprintf("长段%d：", i) + strings.Repeat("长", 846)
		api.json(http.MethodPost, path0+"/messages", map[string]any{"text": long, "mentions": []string{member0}}, nil)
	}
	groupFinishDelivery(t, app, dc, machine, intro, "跳过")
	trimmed := nextFor(shared, "长段24")
	if !strings.Contains(trimmed.Text, "（前面还有") || !strings.Contains(trimmed.Text, "长段23") ||
		strings.Contains(trimmed.Text, "长段1：") || utf8.RuneCountInString(trimmed.Text) > 16000 || !sessionMessageValid(trimmed.Text) {
		t.Fatalf("long digest was not trimmed (%d runes): %q", utf8.RuneCountInString(trimmed.Text), trimmed.Text)
	}

	// The retried package is still unanswered an hour later: the delivery
	// expires, the ask fails, and the next package carries the segment again.
	clockShift.Store(int64(sessionDeliveryReplayWindow))
	app.retrySessionDeliveryPage(t.Context(), "")
	app.groupReconcile(t.Context())
	expired, err := app.groups.store.get(t.Context(), groupTestOwner, group.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if ask := expired.Asks[firstID]; ask.State != "failed" || ask.Failure != "timeout" {
		t.Fatalf("expired ask = %+v", ask)
	}
	api.json(http.MethodPost, path+"/messages", map[string]any{"text": "过期之后再问", "mentions": []string{firstID}}, nil)
	again := nextFor(first.SessionID, "过期之后再问")
	if !strings.Contains(again.Text, "这一包的新问题") || !strings.Contains(again.Text, "超时重试") || strings.Contains(again.Text, "上一包的独有正文") {
		t.Fatalf("expired ask advanced the digest cursor: %+v", again)
	}
}

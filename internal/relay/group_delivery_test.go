package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

const groupTestOwner = "userA"

type groupHTTPFixture struct {
	t      *testing.T
	router http.Handler
}

func groupHTTPFor(t *testing.T, app *App) groupHTTPFixture {
	t.Helper()
	useTestWebAuthn(app, groupTestWebAuthn{})
	router := gin.New()
	app.RegisterRoutes(router)
	return groupHTTPFixture{t: t, router: router}
}

type groupTestWebAuthn struct{ stubWebAuthn }

func (w groupTestWebAuthn) VerifyIdentity(ctx context.Context, token string) (Identity, error) {
	id, err := w.stubWebAuthn.VerifyIdentity(ctx, token)
	if err == nil {
		id.Actor = strings.TrimPrefix(id.Actor, "user-")
	}
	return id, err
}

func (f groupHTTPFixture) request(actor, method, path string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+actor)
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	f.router.ServeHTTP(res, req)
	return res
}

func (f groupHTTPFixture) json(method, path string, body, out any) {
	f.t.Helper()
	response := f.request(groupTestOwner, method, path, body)
	if response.Code < 200 || response.Code >= 300 {
		f.t.Fatalf("%s %s returned %d: %s", method, path, response.Code, response.Body)
	}
	if out != nil {
		if err := json.Unmarshal(response.Body.Bytes(), out); err != nil {
			f.t.Fatalf("%s %s: %v, body %s", method, path, err, response.Body)
		}
	}
}

func (f groupHTTPFixture) create(sessionIDs ...string) wire.GroupView {
	f.t.Helper()
	var group wire.GroupView
	f.json(http.MethodPost, "/v1/groups", map[string]any{
		"name": "群测试", "topic": "第一个话题", "purpose": "验证群组投递",
		"members": map[string]any{"pick": sessionIDs}, "idempotencyKey": f.t.Name() + ":" + strings.Join(sessionIDs, "/"),
	}, &group)
	if group.GroupID == "" {
		f.t.Fatalf("create group returned %+v", group)
	}
	return group
}

func groupDaemonFrame(t *testing.T, a *App, dc *wsConn, machineID string, typ wire.Type, event any) {
	t.Helper()
	raw, err := json.Marshal(mustFrame(t, typ, event))
	if err != nil {
		t.Fatal(err)
	}
	a.dispatchCurrentDaemonMessage(machineID, dc, websocket.TextMessage, raw)
}

func groupAwaitFrame(t *testing.T, dc *wsConn, typ wire.Type) wire.Frame {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case received := <-dc.send:
			if received.json.Type == typ {
				return received.json
			}
		case <-timeout.C:
			t.Fatalf("never received %s", typ)
		}
	}
}

func TestGroupMessageReachesIdleNowBusyAtTurnEnd(t *testing.T) {
	app, busy := internalDeliveryRig(t)
	app.sessionQuestions.Delete("s-q")
	idle := seedOwnedMachine(app, groupTestOwner, "group-idle", "")
	seedTUISession(t, app, "group-idle", "group-idle-session", "claude-code")

	api := groupHTTPFor(t, app)
	server := httptest.NewServer(api.router)
	defer server.Close()
	webURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/web/connect?caps=decision-kinds," + wire.CapGroupsV1 + "&token=" + groupTestOwner
	web, _, err := websocket.DefaultDialer.Dial(webURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer web.Close()
	readWeb := func(kind wire.Type) wire.Frame {
		t.Helper()
		for {
			var frame wire.Frame
			if err := web.ReadJSON(&frame); err != nil {
				t.Fatalf("waiting for %s: %v", kind, err)
			}
			if frame.Type == kind {
				return frame
			}
		}
	}
	_ = web.SetReadDeadline(time.Now().Add(3 * time.Second))
	readWeb(wire.TypeFleetSnapshot) // The server has registered the connection before sending the snapshot.
	group := api.create("group-idle-session", "s-q")
	_ = web.SetReadDeadline(time.Now().Add(3 * time.Second))
	var messageEvent, memberEvent bool
	for !messageEvent || !memberEvent {
		frame := readWeb(wire.TypeGroupEvent)
		var event wire.GroupEvent
		if err := frame.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event.GroupID == group.GroupID {
			messageEvent = messageEvent || event.Kind == "message"
			memberEvent = memberEvent || event.Kind == "member"
		}
	}
	readDelivery := func(daemon *wsConn, sessionID string) wire.TermDeliver {
		t.Helper()
		var delivery wire.TermDeliver
		frame := groupAwaitFrame(t, daemon, wire.TypeTermDeliver)
		if err := frame.Decode(&delivery); err != nil {
			t.Fatal(err)
		}
		if delivery.SessionID != sessionID || delivery.Source != "group" || delivery.WhenBusy != "queue" ||
			!strings.HasPrefix(delivery.Text, "先为自己取昵称") || !strings.Contains(delivery.Text, "群「群测试」") ||
			!strings.Contains(delivery.Text, `kite_group_set_nickname(groupId="`+group.GroupID+`"`) {
			t.Fatalf("unexpected term.deliver for %s: %+v", sessionID, delivery)
		}
		return delivery
	}
	expectReceipt := func(daemon *wsConn, machineID string, delivery wire.TermDeliver) wire.TermDeliver {
		t.Helper()
		delivery = groupReadyDelivery(t, app, daemon, machineID, delivery)
		groupDaemonFrame(t, app, daemon, machineID, wire.TypeTermDelivered, wire.TermDelivered{
			SessionID: delivery.SessionID, DeliveryID: delivery.DeliveryID,
			Generation: delivery.Generation, Outcome: wire.DeliverWritten,
		})
		_ = web.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			frame := readWeb(wire.TypeTermDelivered)
			var receipt wire.TermDelivered
			if err := frame.Decode(&receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.SessionID != delivery.SessionID {
				continue
			}
			if receipt.Origin == nil || receipt.Origin.Kind != wire.OriginGroup ||
				!strings.HasPrefix(receipt.DeliveryID, "group:") {
				t.Fatalf("unexpected group receipt: %+v", receipt)
			}
			return delivery
		}
	}
	const reconciledReply = "轮末群答复由对账认领"
	var idleMember groupMember
	for _, member := range group.Members {
		if member.SessionID == "s-q" {
			if deliveries := termDelivers(busy); len(deliveries) != 0 {
				t.Fatalf("busy member received a delivery before turn completion: %+v", deliveries)
			}
			var staged wire.StagedList
			api.json(http.MethodGet, "/v1/sessions/s-q/staged", nil, &staged)
			if len(staged.Items) != 1 || !strings.HasPrefix(staged.Items[0].ID, "group:") ||
				staged.Items[0].From != "" || staged.Items[0].FromName != "群测试" {
				t.Fatalf("busy member staged list = %+v", staged)
			}
			if err := app.phaseTurnDone(wire.TurnDone{SessionID: "s-q", Generation: "turn-q", Code: "success"}); err != nil {
				t.Fatal(err)
			}
			delivery := expectReceipt(busy, "m-q", readDelivery(busy, "s-q"))
			groupFinishDelivery(t, app, busy, "m-q", delivery, reconciledReply)
		} else {
			delivery := expectReceipt(idle, "group-idle", readDelivery(idle, "group-idle-session"))
			before, err := app.groups.store.get(t.Context(), groupTestOwner, group.GroupID)
			if err != nil {
				t.Fatal(err)
			}
			idleMember = groupMemberBySession(before, delivery.SessionID)
			app.noteSessionDelivered("group-idle", wire.TermDelivered{
				SessionID: delivery.SessionID, DeliveryID: delivery.DeliveryID,
				Generation: delivery.Generation, Outcome: wire.DeliverFailed, Reason: "submit_not_taken",
			})
		}
		app.groupReconcile(t.Context())
	}
	app.groupReconcile(t.Context())
	after, err := app.groups.store.get(t.Context(), groupTestOwner, group.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	if ask := after.Asks[idleMember.ID]; ask.State != "failed" || after.Members[idleMember.ID].Cursor != idleMember.Cursor {
		t.Fatalf("failed delivery did not retain its cursor: %+v", ask)
	}
	var history struct{ Messages []wire.GroupMessageView }
	api.json(http.MethodGet, "/v1/groups/"+group.GroupID+"/messages", nil, &history)
	replies := 0
	for _, message := range history.Messages {
		if message.Text == reconciledReply {
			replies++
		}
	}
	if replies != 1 {
		t.Fatalf("reconciliation stored %d copies of the group reply", replies)
	}

	offline := seedOwnedMachine(app, groupTestOwner, "group-offline", "")
	seedTUISession(t, app, "group-offline", "group-offline-session", "claude-code")
	app.hub.removeDaemon("group-offline", offline)
	app.registry.Disconnect("group-offline")
	api.json(http.MethodPost, "/v1/groups/"+group.GroupID+"/members",
		groupUpdateMembersInput{Add: groupMembersRequest{Pick: []string{"group-offline-session"}}}, nil)
	// A new member receives its join package through the ordinary delivery path.
	const newRole = "扮演挑刺的投资人，只认数据"
	var joining wire.GroupView
	api.json(http.MethodPost, "/v1/groups/"+group.GroupID+"/members", map[string]any{
		"add": map[string]any{"new": []map[string]any{{"machineId": "group-idle", "agent": "claude", "role": newRole}}},
	}, &joining)
	var start wire.SessionStart
	mcpCheck.NoError(t, groupAwaitFrame(t, idle, wire.TypeSessionStart).Decode(&start))
	mcpCheck.Equal(t, "~/work", start.Workspace)
	newMemberID := ""
	for _, member := range groupWaitView(t, api, "/v1/groups/"+group.GroupID, func(view wire.GroupView) bool {
		return len(view.Members) == 4
	}).Members {
		if member.SessionID == "" {
			newMemberID = member.MemberID
			mcpCheck.Equal(t, "starting", member.JoinState)
		}
	}
	mcpCheck.True(t, newMemberID != "" && start.RequestedSessionID != "", joining.Members, start)
	groupDaemonFrame(t, app, idle, "group-idle", wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "group-idle",
		Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: groupTestOwner, TUI: true, AwaitReady: true,
	})
	groupDaemonFrame(t, app, idle, "group-idle", wire.TypeSessionReady, wire.SessionReady{
		SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID,
	})
	joined := groupWaitView(t, api, "/v1/groups/"+group.GroupID, func(view wire.GroupView) bool {
		for _, member := range view.Members {
			if member.MemberID == newMemberID {
				return member.JoinState == "" && member.SessionID == start.RequestedSessionID
			}
		}
		return false
	})
	joinDelivery := groupReadDelivery(t, idle)
	if joinDelivery.SessionID != start.RequestedSessionID || joinDelivery.Source != "group" || joinDelivery.WhenBusy != "queue" ||
		!strings.HasPrefix(joinDelivery.Text, "先为自己取昵称") ||
		!strings.Contains(joinDelivery.Text, group.GroupID) ||
		!strings.Contains(joinDelivery.Text, "验证群组投递") || !strings.Contains(joinDelivery.Text, newRole) {
		t.Fatalf("join package for the started member = %+v", joinDelivery)
	}
	expectReceipt(idle, "group-idle", joinDelivery)
	staged, err := app.staged.snapshot(t.Context(), start.RequestedSessionID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, 0, len(staged.Items))
	for _, member := range joined.Members {
		if member.SessionID == "group-offline-session" {
			mcpCheck.True(t, member.Offline && member.State == "joining", member)
		}
	}
}

func TestGroupJoinFailureSettlesAndCanBeRemoved(t *testing.T) {
	app, _ := internalDeliveryRig(t)
	const offlineMachine = "group-offline"
	offline := seedOwnedMachine(app, groupTestOwner, offlineMachine, "")
	app.hub.removeDaemon(offlineMachine, offline)
	app.registry.Disconnect(offlineMachine)
	api := groupHTTPFor(t, app)
	group := api.create("s-q", "s-host")
	path := "/v1/groups/" + group.GroupID
	start := groupMemberStart{MachineID: offlineMachine, Agent: "claude", Workspace: "~/work"}
	api.json(http.MethodPost, path+"/members", groupUpdateMembersInput{Add: groupMembersRequest{New: []groupMemberStart{start}}}, nil)
	var offlineID string
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, member := range view.Members {
			if member.MachineID == offlineMachine && member.JoinState == "failed" {
				if member.JoinFailCode != "machine.offline" {
					t.Fatalf("offline member: %+v", member)
				}
				offlineID = member.MemberID
				return true
			}
		}
		return false
	})

	const stalledID = "gm_stalled"
	_, err := app.groupMutate(t.Context(), groupTestOwner, group.GroupID, func(tx *groupTransaction) error {
		tx.state.Members[stalledID] = groupMember{ID: stalledID, Kind: "agent", MachineID: offlineMachine,
			Name: start.Agent, Agent: start.Agent, Start: start, JoinedAt: time.Now().UTC(), JoinState: "starting", JoinAttempt: 1,
			PendingReason: "broadcast", PendingRound: 1}
		tx.state.touch()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := groupJoinDeadline
	groupJoinDeadline = 0
	t.Cleanup(func() { groupJoinDeadline = deadline })
	memberInView := func(view wire.GroupView, id string) wire.GroupMemberView {
		for _, member := range view.Members {
			if member.MemberID == id {
				return member
			}
		}
		return wire.GroupMemberView{}
	}
	for _, want := range []struct{ state, reason string }{{"starting", ""}, {"failed", "start_timeout"}} {
		app.groupReconcile(t.Context())
		var view wire.GroupView
		api.json(http.MethodGet, path, nil, &view)
		if member := memberInView(view, stalledID); member.JoinState != want.state || member.JoinFailCode != want.reason {
			t.Fatalf("reconciliation: got %+v, want %s/%s", member, want.state, want.reason)
		}
	}

	var retried wire.GroupView
	api.json(http.MethodPost, path+"/members", groupUpdateMembersInput{Retry: []string{stalledID}}, &retried)
	if member := memberInView(retried, stalledID); member.JoinState != "starting" || member.JoinFailCode != "" {
		t.Fatalf("retry response: %+v", member)
	}
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		member := memberInView(view, stalledID)
		return member.JoinState == "failed" && member.JoinFailCode == "machine.offline"
	})
	state, err := app.groups.store.get(t.Context(), groupTestOwner, group.GroupID)
	if err != nil || state.Members[stalledID].JoinAttempt != 2 || state.Members[stalledID].PendingReason != "" {
		t.Fatalf("retry attempt = %d, want 2 (store error: %v)", state.Members[stalledID].JoinAttempt, err)
	}
	api.json(http.MethodPost, path+"/members", groupUpdateMembersInput{Remove: []string{offlineID, stalledID}}, nil)
	var removed wire.GroupView
	api.json(http.MethodGet, path, nil, &removed)
	if len(removed.Members) != len(group.Members) || memberInView(removed, offlineID).MemberID != "" || memberInView(removed, stalledID).MemberID != "" {
		t.Fatalf("members after removal: %+v", removed.Members)
	}
	var history struct{ Messages []wire.GroupMessageView }
	api.json(http.MethodGet, path+"/messages", nil, &history)
	left := make(map[string]int)
	timedOut := false
	for _, message := range history.Messages {
		if message.Kind != "system" {
			continue
		}
		switch message.Text {
		case "join_failed":
			timedOut = timedOut || message.Meta["memberId"] == stalledID && message.Meta["reason"] == "start_timeout"
		case "left":
			left[message.Meta["memberId"]]++
		}
	}
	if !timedOut || len(left) != 2 || left[offlineID] != 1 || left[stalledID] != 1 {
		t.Fatalf("system messages: timeout=%v left=%v", timedOut, left)
	}
}

func TestGroupOpeningWaitsForMembersInOrder(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		app := newTestApp()
		ctx := t.Context()
		seedOwnedMachine(app, groupTestOwner, "opening", "")
		a := groupMember{ID: "a", Kind: "agent", JoinState: "starting"}
		b := groupMember{ID: "b", Kind: "agent", JoinState: "starting"}
		for _, id := range []string{"a", "b"} {
			seedTUISession(t, app, "opening", id, "claude-code")
		}
		if mixed {
			b.SessionID, b.JoinState = "b", ""
		}
		row := groupRow{ID: groupIDWithPrefix("gg_"), Owner: groupTestOwner, Name: "Opening", NextSeq: 1, MaxChars: 200}
		g, _, err := app.groups.store.create(ctx, row, func(tx *groupTransaction) error {
			tx.state.Members["a"], tx.state.Members["b"] = a, b
			app.groupOpenTopic(tx, "Opening question", 5, 5_000_000)
			return nil
		})
		if err != nil || len(g.Asks) != 0 || g.Topic.Round != 1 || g.Members["a"].PendingReason != "broadcast" {
			t.Fatalf("opening lost the first unbound member: %+v, %v", g, err)
		}
		for _, id := range []string{"b", "a"} {
			g, err = app.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
				m := tx.state.Members[id]
				m.SessionID, m.JoinState = id, ""
				tx.state.Members[id] = m
				app.groupAdvanceTurn(tx)
				return nil
			})
			if err != nil || id == "b" && len(g.Asks) != 0 {
				t.Fatalf("out-of-order readiness: %+v, %v", g.Asks, err)
			}
		}
		for _, id := range []string{"a", "b"} {
			ask := g.Asks[id]
			prompt, err := app.groupDigestText(ctx, g, ask)
			if err != nil || !ask.open() || ask.Round != 1 || ask.Reason != "broadcast" ||
				!strings.Contains(prompt, "Opening question") || !strings.Contains(prompt, "kite_group_say") ||
				strings.Contains(prompt, "先了解背景") {
				t.Fatalf("opening did not request an answer from %s: %+v, %q, %v", id, ask, prompt, err)
			}
			g, err = app.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
				_, err := app.groupSettle(tx, ask, "answered", "", 0)
				return err
			})
			mcpCheck.NoError(t, err)
		}
		mcpCheck.Equal(t, 1, g.Topic.Round)
		mcpCheck.False(t, g.Asks["a"].open() || g.Asks["b"].open())
	}
}

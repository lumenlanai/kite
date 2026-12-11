package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func internalDeliveryRig(t *testing.T) (*App, *wsConn) {
	t.Helper()
	a, dc, _ := queuedAnswerRig(t, true)
	dc.termDeliverNativeQueueCap = true
	seedTUISession(t, a, "m-q", "s-host", "codex")
	task := seedCodenameTask(t, a, "内部通讯")
	for _, sid := range []string{"s-host", "s-q"} {
		if _, err := a.sessions.SetTask(sid, task, "member"); err != nil {
			t.Fatal(err)
		}
	}
	collectDaemonFrames(dc)
	return a, dc
}

func TestDefaultWhenBusyFollowsSenderRelation(t *testing.T) {
	for _, tc := range []struct{ name, relation, explicit, vendor, want string }{
		{"host_to_member", "down", "", "codex", "interject"},
		{"different_action", "other", "", "codex", "queue"},
		{"standalone", "standalone", "", "codex", "queue"},
		{"explicit_queue_claude", "down", "queue", "claude-code", "queue"},
		{"explicit_interject", "standalone", "interject", "codex", "interject"},
		{"member_to_host", "up", "", "codex", "queue"},
		{"coordinator_to_member", "coordinator", "", "codex", "interject"},
		{"account_caller", "account", "", "codex", "interject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := internalDeliveryRig(t)
			ctx := context.Background()
			target, _ := a.sessions.Get("s-q")
			task := target.TaskID
			if tc.vendor == "claude-code" {
				seedTUISession(t, a, "m-q", "s-q", tc.vendor)
				_, _ = a.sessions.SetTask("s-q", task, taskRoleMember)
			}
			if _, err := a.sessions.SetTask("s-host", task, taskRoleMain); err != nil {
				t.Fatal(err)
			}
			switch tc.relation {
			case "other":
				if _, err := a.sessions.SetTask("s-q", "different-task", taskRoleMember); err != nil {
					t.Fatal(err)
				}
			case "standalone":
				if _, err := a.sessions.SetTask("s-q", "", ""); err != nil {
					t.Fatal(err)
				}
			case "up":
				_, _ = a.sessions.SetTask("s-host", task, taskRoleMember)
				_, _ = a.sessions.SetTask("s-q", task, taskRoleMain)
			case "coordinator":
				_, _ = a.sessions.SetTask("s-host", task, taskRoleMember)
				_, _ = a.sessions.SetTaskLane("s-host", "CO")
				_, _ = a.sessions.SetTaskLane("s-q", "J2")
				for _, lane := range []ActionLane{
					{Owner: "userA", TaskID: task, LaneKey: "CO", RoleUpdate: ptrStr("coordinator"), SessionID: "s-host", Status: laneStatusRunning, UpdatedAt: time.Now()},
					{Owner: "userA", TaskID: task, LaneKey: "J2", CoordinatorUpdate: ptrStr("CO"), SessionID: "s-q", Status: laneStatusRunning, UpdatedAt: time.Now()},
				} {
					if _, err := a.dossier.UpsertLane(ctx, lane); err != nil {
						t.Fatal(err)
					}
				}
			}
			caller := withSessionToolAgent(ctx, localSessionAgent("userA", "s-host"))
			if tc.relation == "account" {
				caller = ctx
			}
			wait, cancel := context.WithTimeout(caller, 80*time.Millisecond)
			defer cancel()
			raw, _ := json.Marshal(map[string]any{"sessionId": "s-q", "deliveryId": "relation-check", "text": "delivery relation", "whenBusy": tc.explicit, "idempotencyKey": "relation-check"})
			out, err := a.sessionToolWrite(wait, "userA", sessiontools.Send, raw)
			if err != nil {
				t.Fatal(err)
			}
			if staged, ok := out.(map[string]any); ok && staged["receipt"] == "staged" {
				if tc.vendor != "claude-code" || tc.want != "queue" || staged["whenBusy"] != tc.want {
					t.Fatalf("unexpected staged mode: %+v", staged)
				}
				return
			}
			row, err := a.deliveries.lookup(ctx, "userA", "s-q", "relation-check")
			if err != nil || row.WhenBusy != tc.want {
				t.Fatalf("mode=%+v want=%s err=%v", row, tc.want, err)
			}
		})
	}
	// Assertion 8: queue uses the visible turn-end list outside Codex, through
	// both MCP entry points and with explicit and member-to-host default modes.
	for _, method := range []string{sessiontools.Send, sessiontools.Input} {
		for _, vendor := range []string{"claude-code", "codex"} {
			for _, explicit := range []bool{true, false} {
				t.Run(fmt.Sprintf("turn_end_queue/%s/%s/explicit_%v", method, vendor, explicit), func(t *testing.T) {
					e := newStagedCoreEnv(t)
					owner := "user-" + stagedCoreUser
					if vendor == "codex" {
						seedTUISession(t, e.app, "M1", e.sid, vendor)
						if s, _ := e.app.sessions.Get(e.sid); s.Phase != wire.PhaseTurnRunning {
							e.turnStarts()
						}
					}
					seedTUISession(t, e.app, "M1", "u3-sender", "claude-code")
					if _, err := e.app.sessions.SetTask("u3-sender", "u3-action", taskRoleMember); err != nil {
						t.Fatal(err)
					}
					if _, err := e.app.sessions.SetTask(e.sid, "u3-action", taskRoleMain); err != nil {
						t.Fatal(err)
					}
					before := e.list()
					collectDaemonFrames(e.dc)
					ctx := withSessionToolAgent(context.Background(), localSessionAgent(owner, "u3-sender"))
					wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
					defer cancel()
					args := map[string]any{"sessionId": e.sid, "deliveryId": "u3-queue", "text": "after this turn", "submit": true, "idempotencyKey": "u3-queue"}
					if explicit {
						args["whenBusy"] = "queue"
					}
					raw, err := json.Marshal(args)
					if err != nil {
						t.Fatal(err)
					}
					out, err := e.app.sessionToolWrite(wait, owner, method, raw)
					if err != nil {
						t.Fatal(err)
					}
					after := e.list()
					frames := termDelivers(e.dc)
					if vendor == "claude-code" {
						receipt, ok := out.(map[string]any)
						if !ok || receipt["receipt"] != "staged" || receipt["whenBusy"] != "queue" || receipt["position"] != 1 || receipt["rev"] != after.Rev {
							t.Fatalf("queue receipt=%+v", out)
						}
						if len(after.Items) != len(before.Items)+1 || after.Items[0].ID != "u3-queue" || len(frames) != 0 {
							t.Fatalf("queue not visibly staged: list=%+v frames=%+v", after, frames)
						}
						e.noDelivery("u3-queue")
						e.turnDone("ok")
						d, found := e.delivery("u3-queue")
						if !found || e.awaitTermDelivers(daemonDeliveryID(d)) != 1 || len(e.list().Items) != 0 {
							t.Fatalf("turn.done did not dispatch staged message: delivery=%+v found=%v", d, found)
						}
					} else {
						if len(after.Items) != len(before.Items) || len(frames) != 1 || !frames[0].NativeQueue || frames[0].WhenBusy != "queue" {
							t.Fatalf("Codex queue changed: list=%+v frames=%+v receipt=%+v", after, frames, out)
						}
					}
				})
			}
		}
	}
	// decide_submission uses the same host-to-source default at its MCP entry.
	t.Run("submission_return", TestMustFixReturnsToRunningSubmissionSource)
}

func TestActionInternalMessagesBypassUnconfirmedHead(t *testing.T) {
	for _, missingFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing_first_confirmation_%v", missingFirst), func(t *testing.T) {
			a, dc := internalDeliveryRig(t)
			ctx := context.Background()
			var deliveries []sessionDelivery
			for i := 0; i < 3; i++ {
				d, err := a.queueSessionDelivery(ctx, "userA", "s-q", fmt.Sprintf("host-%d", i), fmt.Sprintf("decision %d", i), "mcp", nil, deliveryOpts{WhenBusy: "interject", Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-host"}})
				if err != nil {
					t.Fatal(err)
				}
				var cmd wire.TermDeliver
				for _, f := range collectDaemonFrames(dc) {
					if f.Type == wire.TypeTermDeliver {
						_ = f.Decode(&cmd)
					}
				}
				if cmd.DeliveryID != daemonDeliveryID(d) || cmd.NativeQueue || !cmd.Join || cmd.Generation != "turn-q" {
					t.Fatalf("message %d not sent straight to native queue: %+v", i, cmd)
				}
				d, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
				if err != nil {
					t.Fatal(err)
				}
				deliveries = append(deliveries, d)
				if !missingFirst || i != 0 {
					a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: cmd.DeliveryID, Generation: cmd.Generation, Outcome: wire.DeliverWritten, Reason: "native_queued"})
					row, _ := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
					if receiptOf(row) != "queued" {
						t.Fatalf("native queue receipt=%s row=%+v", receiptOf(row), row)
					}
				}
			}
			// Long native work must not turn an acknowledged queue entry into timeout.
			a.deliveries.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
			a.settleNativeQueueBounds(ctx)
			for i, d := range deliveries {
				if missingFirst && i == 0 {
					continue
				}
				row, _ := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
				if receiptOf(row) != "queued" {
					t.Fatalf("native queued entry timed out: %+v", row)
				}
			}
		})
	}
}

// 网页消息与别的行动发来的消息都不算「行动内部通信」：不享受内部通信绕过队首、不设超时的待遇。
// 忙时怎么排由各家的发送策略决定（Codex 普通发送进原生排队、Claude 等这一轮结束），见 TestQueuedSendWhileTurnRunning。
func TestWebAndCrossActionMessagesAreNotActionInternal(t *testing.T) {
	a, _ := internalDeliveryRig(t)
	d, err := a.queueSessionDelivery(context.Background(), "userA", "s-q", "web-staged", "ordinary user message", "web", nil, deliveryOpts{WhenBusy: "queue", Origin: &wire.DeliveryOrigin{Kind: wire.OriginPage, PageID: "web"}})
	if err != nil {
		t.Fatal(err)
	}
	if a.actionInternalDelivery(d) {
		t.Fatal("web message was classified internal")
	}
	// 来自另一个行动的会话消息同样不算。
	if _, err := a.sessions.SetTask("s-host", seedCodenameTask(t, a, "其他行动"), "member"); err != nil {
		t.Fatal(err)
	}
	d.Source, d.Origin = "mcp", &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-host"}
	if a.actionInternalDelivery(d) {
		t.Fatal("cross-action message was classified internal")
	}
}

func TestFailedConversationMessageRetainsOriginal(t *testing.T) {
	a, dc := internalDeliveryRig(t)
	dc.termDeliverNativeQueueCap = false // Not yet handed to a daemon: expiration needs no cancel handshake.
	d, err := a.queueSessionDelivery(context.Background(), "userA", "s-q", "failed-internal", "keep this decision", "mcp", nil, deliveryOpts{Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-host"}})
	if err != nil {
		t.Fatal(err)
	}
	a.deliveries.now = func() time.Time { return d.CreatedAt.Add(2 * time.Hour) }
	d, _ = a.deliveries.lookup(context.Background(), d.Owner, d.SessionID, d.DeliveryID)
	// Report the last concrete obstruction rather than a generic timeout.
	d.Reason = wire.WaitAnswer
	if err := a.deliveries.update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if expired, err := a.expireSessionDelivery(context.Background(), &d); err != nil || !expired {
		t.Fatalf("expire=%v %v", expired, err)
	}
	row, _ := a.deliveries.lookup(context.Background(), d.Owner, d.SessionID, d.DeliveryID)
	if row.Reason != wire.WaitAnswer+"_exhausted" || row.Text != "keep this decision" {
		t.Fatalf("lost reason/body: %+v", row)
	}
}

func TestImmediateSendDuringTurnShowsQueued(t *testing.T) {
	for _, source := range []string{"web", "mcp"} {
		t.Run(source, func(t *testing.T) {
			a, dc := internalDeliveryRig(t)
			ctx := context.Background()
			origin := &wire.DeliveryOrigin{Kind: wire.OriginPage, PageID: "web"}
			if source == "mcp" {
				seedTUISession(t, a, "m-q", "s-outside-action", "codex")
				origin = &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-outside-action"}
			}
			d, err := a.queueSessionDelivery(ctx, "userA", "s-q", "user-immediate", "immediate user message", source, nil, deliveryOpts{WhenBusy: "interject", Origin: origin})
			if err != nil {
				t.Fatal(err)
			}
			if a.actionInternalDelivery(d) {
				t.Fatal("ordinary interject accidentally classified internal")
			}
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
			row, _ := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
			if row.Generation != "turn-q" {
				t.Fatalf("immediate send held behind current turn: %+v", row)
			}
			var native bool
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeTermDeliver {
					var cmd wire.TermDeliver
					_ = f.Decode(&cmd)
					if cmd.Generation != "" {
						native = cmd.Join && cmd.NativeQueue == (source == "web")
					}
				}
			}
			if !native {
				t.Fatal("immediate send not admitted to native queue")
			}
			via := "pty"
			if source == "web" {
				via = wire.DeliverViaPTYTurnEnd
			}
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Generation: row.Generation, Outcome: wire.DeliverWritten, Reason: "native_queued", Via: via})
			row, _ = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
			if receiptOf(row) != "queued" {
				t.Fatalf("native queue still shows sending: %+v", row)
			}
			// codex 自己的排队一律在这一轮结束后发出。
			a.registry.ApplyReportedAgents("m-q", []AgentInfo{{Name: "codex", Vendor: "codex", Installed: true,
				Caps: &wire.AgentCaps{SendNowMode: "join"}}}, MachineScope{})
			if got := a.queuedUntilOf(row, Session{MachineID: "m-q", Vendor: "codex"}); got != "turn_end" {
				t.Fatalf("queuedUntil=%s want=turn_end", got)
			}
		})
	}
}

func TestDeliveryStuckInOneSessionDoesNotBlockOther(t *testing.T) {
	a, dc := internalDeliveryRig(t)
	ctx := context.Background()
	first, err := a.queueSessionDelivery(ctx, "userA", "s-q", "stuck-A", "no confirmation for A", "mcp", nil, deliveryOpts{Origin: &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: "s-host"}})
	if err != nil {
		t.Fatal(err)
	}
	// A remains written and never receives its native user record.
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: first.SessionID, DeliveryID: daemonDeliveryID(first), Outcome: wire.DeliverReady})
	first, err = a.deliveries.lookup(ctx, first.Owner, first.SessionID, first.DeliveryID)
	if err != nil || first.Generation == "" {
		t.Fatalf("session A not ready for write: %+v err=%v", first, err)
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: first.SessionID, DeliveryID: daemonDeliveryID(first), Generation: first.Generation, Outcome: wire.DeliverWritten, Reason: "native_queued"})
	collectDaemonFrames(dc)
	seedTUISession(t, a, "m-q", "s-independent", "codex")
	second, err := a.queueSessionDelivery(ctx, "userA", "s-independent", "B", "independent B", "web", nil, deliveryOpts{WhenBusy: "interject"})
	if err != nil {
		t.Fatal(err)
	}
	var sent bool
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeTermDeliver {
			var cmd wire.TermDeliver
			_ = f.Decode(&cmd)
			sent = sent || cmd.SessionID == "s-independent"
		}
	}
	if !sent {
		t.Fatal("session A blocked B's first dispatch")
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: second.SessionID, DeliveryID: daemonDeliveryID(second), Outcome: wire.DeliverReady})
	row, _ := a.deliveries.lookup(ctx, second.Owner, second.SessionID, second.DeliveryID)
	if row.Generation == "" {
		t.Fatal("session B did not commit independently")
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: second.SessionID, DeliveryID: daemonDeliveryID(second), Generation: row.Generation, Outcome: wire.DeliverDelivered})
	row, _ = a.deliveries.lookup(ctx, second.Owner, second.SessionID, second.DeliveryID)
	if row.Outcome != wire.DeliverDelivered {
		t.Fatalf("session B not delivered: %+v", row)
	}
	row, _ = a.deliveries.lookup(ctx, first.Owner, first.SessionID, first.DeliveryID)
	if row.Outcome != wire.DeliverWritten {
		t.Fatalf("test lost stuck A prerequisite: %+v", row)
	}
}

func writeInterject(t *testing.T, a *App, dc *wsConn, id string) sessionDelivery {
	t.Helper()
	ctx := context.Background()
	d, err := a.queueSessionDelivery(ctx, "userA", "s-q", id, "message "+id, "web", nil, deliveryOpts{WhenBusy: "interject", AcceptedAt: a.deliveries.timeNow().Add(-10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := a.deliveries.list(ctx, "userA", "s-q", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.DeliveryID == id {
			d = row
		}
	}
	if d.Reason == wire.WaitPrevious {
		t.Fatalf("%s blocked behind written interject: %+v", id, d)
	}
	var sent bool
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeTermDeliver {
			sent = true
		}
	}
	if !sent {
		t.Fatalf("%s not sent", id)
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
	d, err = a.deliveries.lookup(ctx, "userA", d.SessionID, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Generation != "turn-q" {
		t.Fatalf("wrong generation: %+v", d)
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Generation: d.Generation, Outcome: wire.DeliverWritten, Reason: "native_queued"})
	d, err = a.deliveries.lookup(ctx, "userA", d.SessionID, id)
	if err != nil || d.State != "done" || d.Outcome != wire.DeliverWritten || d.WrittenAt == nil {
		t.Fatalf("not written: %+v %v", d, err)
	}
	collectDaemonFrames(dc)
	return d
}

func TestSecondInterjectNotBlockedByFirst(t *testing.T) {
	a, dc, _ := queuedAnswerRig(t, true)
	for _, id := range []string{"interject-1", "interject-2", "interject-3"} {
		writeInterject(t, a, dc, id)
	}
	d, err := a.queueSessionDelivery(context.Background(), "userA", "s-q", "queued-after", "queue still waits", "web", nil, deliveryOpts{WhenBusy: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	d, err = a.deliveries.lookup(context.Background(), "userA", d.SessionID, d.DeliveryID)
	if err != nil || d.Outcome != wire.DeliverWaiting {
		t.Fatalf("queue bypassed busy turn: %+v %v", d, err)
	}
}

func TestSendSessionDeliveryUsesWaitBehind(t *testing.T) {
	a, dc, _ := queuedAnswerRig(t, true)
	ctx := context.Background()
	previous := writeInterject(t, a, dc, "written-running-turn")
	previous.WhenBusy, previous.Reason = "queue", ""
	if err := a.deliveries.update(ctx, previous); err != nil {
		t.Fatal(err)
	}
	d, err := a.queueSessionDelivery(ctx, "userA", "s-q", "next-ordinary-message", "wait for this turn", "web", nil, deliveryOpts{WhenBusy: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	d, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
	if err != nil || d.Outcome != wire.DeliverWaiting || d.Reason != wire.WaitTurn || d.BlockedBy != "" {
		t.Fatalf("production send path must advance from previous delivery to running turn: %+v %v", d, err)
	}
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeTermDeliver {
			t.Fatal("ordinary message bypassed the running turn")
		}
	}
}

func TestSlashCommandDeliveredWithoutGeneration(t *testing.T) {
	a, dc, _ := queuedAnswerRig(t, true)
	dc.termDeliverCommandCap = true
	d, err := a.queueSessionDelivery(context.Background(), "userA", "s-q", "slash-1", "/plan", "web", nil, deliveryOpts{WhenBusy: "interject"})
	if err != nil {
		t.Fatal(err)
	}
	var commands int
	for _, f := range collectDaemonFrames(dc) {
		if f.Type != wire.TypeTermDeliver {
			continue
		}
		var cmd wire.TermDeliver
		if err := f.Decode(&cmd); err != nil {
			t.Fatal(err)
		}
		if cmd.Kind != wire.DeliverKindCommand || cmd.Generation != "" {
			t.Fatalf("command opened turn: %+v", cmd)
		}
		commands++
	}
	if commands != 1 {
		t.Fatalf("command count=%d", commands)
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered, Via: "command"})
	d, err = a.deliveries.lookup(context.Background(), "userA", d.SessionID, d.DeliveryID)
	if err != nil || d.State != "done" || d.Outcome != wire.DeliverDelivered || d.Generation != "" {
		t.Fatalf("command stuck: %+v %v", d, err)
	}
	a.sendSessionDelivery(context.Background(), d)
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeTermDeliver {
			t.Fatal("committed command resent")
		}
	}
	writeInterject(t, a, dc, "after-command")
}

func TestDeliveryAfterInterruptReleasesWaiting(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		t.Run(fmt.Sprintf("interrupt_receipt_%v", confirm), func(t *testing.T) {
			old := interruptConfirmWindow
			interruptConfirmWindow = 100 * time.Millisecond
			defer func() { interruptConfirmWindow = old }()
			a := newTestApp()
			dc, _ := runningTurn(t, a, "s-confirm", "codex")
			result := make(chan map[string]any, 1)
			failure := make(chan error, 1)
			go func() {
				out, err := a.sessionToolWrite(context.Background(), "alice", sessiontools.Interrupt, json.RawMessage(`{"sessionId":"s-confirm","idempotencyKey":"interrupt-one"}`))
				if err != nil {
					failure <- err
					return
				}
				result <- out.(map[string]any)
			}()
			select {
			case msg := <-dc.send:
				if msg.json.Type != wire.TypeSessionStop {
					t.Fatalf("expected session.stop, got %s", msg.json.Type)
				}
			case err := <-failure:
				t.Fatal(err)
			case <-time.After(time.Second):
				t.Fatal("session.stop not sent")
			}
			if confirm {
				a.handleDaemonFrame("M1", mustFrame(t, wire.TypeConvTurn, wire.ConvTurn{SessionID: "s-confirm", TurnKey: "native", State: wire.ConvTurnInterrupted}))
			}
			select {
			case out := <-result:
				if confirm && (out["status"] != "interrupted" || out["executionConfirmed"] != true) {
					t.Fatalf("interrupted receipt: %+v", out)
				}
				if !confirm && (out["status"] != "not_confirmed" || out["code"] != "interrupt_not_taken" || out["executionConfirmed"] != false) {
					t.Fatalf("unconfirmed receipt: %+v", out)
				}
			case err := <-failure:
				t.Fatal(err)
			case <-time.After(time.Second):
				t.Fatal("interrupt receipt timed out")
			}
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeSessionStop {
					t.Fatal("second session.stop sent")
				}
			}
		})
	}
	t.Run("hook_held_then_forced", func(t *testing.T) {
		// 强制送达的真实顺序（I6、F5、B2）：中间回执 → ready → 打断通知 → turn.done → 重新握手 → ready → 新代际下发 → written。
		ctx := context.Background()
		a := newTestApp()
		dc, gen := runningTurn(t, a, "s-hook", "claude-code")
		d, _ := sendAndReady(t, a, dc, "s-hook", "h1", "interject")
		note := func(g, outcome, reason string) sessionDelivery {
			a.noteSessionDelivered("M1", wire.TermDelivered{SessionID: "s-hook", DeliveryID: daemonDeliveryID(d), Generation: g, Outcome: outcome, Reason: reason, Via: "hook"})
			got, _ := a.deliveries.lookup(ctx, "alice", "s-hook", "h1")
			return got
		}
		if got := note(gen, wire.DeliverWaiting, ""); got.Reason != wire.WaitTool || got.Generation != gen { // 旧 daemon：原因为空、via=hook
			t.Fatalf("旧 daemon 的钩子待取回执应补成 waiting_tool：%+v", got)
		}
		note("", wire.DeliverWaiting, wire.WaitTurn)
		note("", wire.DeliverReady, "")
		a.handleDaemonFrame("M1", mustFrame(t, wire.TypeConvTurn, wire.ConvTurn{SessionID: "s-hook", TurnKey: "native", State: wire.ConvTurnInterrupted}))
		if got, _ := a.deliveries.lookup(ctx, "alice", "s-hook", "h1"); got.State != "inflight" || got.Reason != wire.WaitTool || got.Generation != "" {
			t.Fatalf("被打断的钩子待取行不该失败，也不该还带旧代际：%+v", got)
		}
		for _, f := range termDelivers(dc) {
			if f.Generation != "" {
				t.Fatalf("这一轮停下前不能带代际下发：%+v", f)
			}
		}
		s, _ := a.sessions.Get("s-hook")
		done := wire.TurnDone{SessionID: "s-hook", Generation: s.PhaseGeneration, Code: "completed"}
		a.sessions.Append("s-hook", mustFrame(t, wire.TypeTurnDone, done))
		if err := a.phaseTurnDone(done); err != nil {
			t.Fatal(err)
		}
		if frames := termDelivers(dc); len(frames) != 1 || frames[0].Generation != "" {
			t.Fatalf("turn.done 后应不带代际重新握手：%+v", frames)
		}
		note("", wire.DeliverReady, "")
		frames := termDelivers(dc)
		if len(frames) != 1 || frames[0].Generation == "" || frames[0].Generation == gen {
			t.Fatalf("握手后应开新一轮、带新代际下发：%+v", frames)
		}
		if got := note("", wire.DeliverWritten, ""); got.State != "done" || got.Outcome != wire.DeliverWritten { // 旧 daemon 的写入回执代际为空，开这一轮的正是这条（I5）
			t.Fatalf("最终应写入结案：%+v", got)
		}
	})
	for _, ack := range []string{"canceled", "late_written"} {
		t.Run(ack, func(t *testing.T) {
			a, dc, _ := queuedAnswerRig(t, true)
			first := writeInterject(t, a, dc, "already-written")
			// A signed, unwritten join belongs to the same turn but cannot be failed without daemon authority.
			pending, err := a.queueSessionDelivery(context.Background(), "userA", "s-q", "racing-join", "race", "web", nil, deliveryOpts{WhenBusy: "interject"})
			if err != nil {
				t.Fatal(err)
			}
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: pending.SessionID, DeliveryID: daemonDeliveryID(pending), Outcome: wire.DeliverReady})
			pending, err = a.deliveries.lookup(context.Background(), "userA", pending.SessionID, pending.DeliveryID)
			if err != nil {
				t.Fatal(err)
			}
			old, err := a.deliveries.create(context.Background(), sessionDelivery{Owner: "userA", Recipient: "userA", SessionID: "s-q", DeliveryID: "old-generation", Text: "old", Source: "web", Generation: "old-turn", WhenBusy: "interject"})
			if err != nil {
				t.Fatal(err)
			}
			old.State, old.Outcome, old.Attempts = "done", wire.DeliverWritten, 1
			if err := a.deliveries.update(context.Background(), old, false); err != nil {
				t.Fatal(err)
			}
			wait, err := a.queueSessionDelivery(context.Background(), "userA", "s-q", "still-queued", "later", "web", nil, deliveryOpts{WhenBusy: "queue"})
			if err != nil {
				t.Fatal(err)
			}
			collectDaemonFrames(dc)
			first.Reason = "native_queued"
			if changed, err := a.deliveries.refine(context.Background(), first, false); err != nil || !changed {
				t.Fatalf("cannot establish native queue: changed=%v err=%v", changed, err)
			}
			a.failInterruptedJoins("s-q")
			old, err = a.deliveries.lookup(context.Background(), "userA", old.SessionID, old.DeliveryID)
			if err != nil || old.State != "done" {
				t.Fatalf("other generation failed: %+v %v", old, err)
			}
			wait, err = a.deliveries.lookup(context.Background(), "userA", wait.SessionID, wait.DeliveryID)
			if err != nil || !deliveryPending(wait) {
				t.Fatalf("queue after interrupted turn failed: %+v %v", wait, err)
			}
			first, err = a.deliveries.lookup(context.Background(), "userA", first.SessionID, first.DeliveryID)
			if err != nil || first.State != "done" || first.Outcome != wire.DeliverWritten || first.Reason != "native_queued" {
				t.Fatalf("native queued delivery changed after interruption: %+v %v", first, err)
			}
			pending, err = a.deliveries.lookup(context.Background(), "userA", pending.SessionID, pending.DeliveryID)
			if err != nil || pending.State == "failed" {
				t.Fatalf("inflight failed before daemon authority: %+v %v", pending, err)
			}
			var canceled bool
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeTermDeliveryCancel {
					canceled = true
				}
			}
			if !canceled {
				t.Fatal("missing daemon cancel")
			}
			result := wire.TermDelivered{SessionID: pending.SessionID, DeliveryID: daemonDeliveryID(pending), Generation: pending.Generation, Outcome: wire.DeliverFailed, Reason: "canceled"}
			if ack == "late_written" {
				result.Outcome = wire.DeliverWritten
				result.Reason = "native_queued"
			}
			a.noteSessionDelivered("m-q", result)
			pending, err = a.deliveries.lookup(context.Background(), "userA", pending.SessionID, pending.DeliveryID)
			if err != nil || pending.State != "failed" || pending.Reason != wire.DeliverReasonSessionInterrupted {
				t.Fatalf("cancel authority not settled: %+v %v", pending, err)
			}
		})
	}
}

func TestWrittenWithdrawalWaitsForDaemonAndUsesWrittenAt(t *testing.T) {
	for _, refused := range []bool{false, true} {
		name := "cancelled"
		if refused {
			name = "too_late"
		}
		t.Run(name, func(t *testing.T) {
			a, dc, _ := queuedAnswerRig(t, true)
			now := time.Now().UTC().Add(-time.Hour)
			a.deliveries.now = func() time.Time { return now }
			d := writeInterject(t, a, dc, "withdraw-written")
			now = now.Add(4 * time.Minute)
			out, err := a.withdrawSessionDelivery(context.Background(), "userA", d.SessionID, d.DeliveryID)
			if err != nil || out.(map[string]any)["status"] != "withdraw_too_late" {
				t.Fatalf("young written status: %+v %v", out, err)
			}
			if len(collectDaemonFrames(dc)) != 0 {
				t.Fatal("withdrew young written row")
			}
			now = now.Add(2 * time.Minute)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan struct{})
			var answer any
			var answerErr error
			go func() {
				answer, answerErr = a.withdrawSessionDelivery(ctx, "userA", d.SessionID, d.DeliveryID)
				close(done)
			}()
			select {
			case msg := <-dc.send:
				if msg.json.Type != wire.TypeTermDeliveryCancel {
					t.Fatalf("wanted cancel, got %s", msg.json.Type)
				}
			case <-time.After(time.Second):
				t.Fatal("missing native cancel")
			}
			current, err := a.deliveries.lookup(ctx, "userA", d.SessionID, d.DeliveryID)
			if err != nil || current.State != "done" || current.Outcome != wire.DeliverWritten {
				t.Fatalf("fake withdrawal before daemon: %+v %v", current, err)
			}
			reply := wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Generation: d.Generation, Outcome: wire.DeliverFailed, Reason: "canceled"}
			want := "withdrawn"
			if refused {
				reply.Outcome = wire.DeliverWritten
				reply.Reason = "native_queued"
				want = "withdraw_too_late"
			}
			a.noteSessionDelivered("m-q", reply)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("withdrawal did not settle")
			}
			if answerErr != nil || answer.(map[string]any)["status"] != want {
				t.Fatalf("withdraw result: %+v %v", answer, answerErr)
			}
		})
	}
}

func TestSlashCommandClearsStoredGenerationBeforeDispatch(t *testing.T) {
	a, dc, _ := queuedAnswerRig(t, true)
	dc.termDeliverCommandCap = true
	d, err := a.deliveries.create(context.Background(), sessionDelivery{Owner: "userA", Recipient: "userA", SessionID: "s-q", DeliveryID: "old-command", Text: "/plan", Source: "web", Generation: "obsolete", WhenBusy: "interject"})
	if err != nil {
		t.Fatal(err)
	}
	a.sendSessionDelivery(context.Background(), d)
	d, err = a.deliveries.lookup(context.Background(), "userA", d.SessionID, d.DeliveryID)
	if err != nil || d.Generation != "" {
		t.Fatalf("stale generation persisted: %+v %v", d, err)
	}
	a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverDelivered, Via: "command"})
	d, err = a.deliveries.lookup(context.Background(), "userA", d.SessionID, d.DeliveryID)
	if err != nil || d.Outcome != wire.DeliverDelivered {
		t.Fatalf("stale command still inflight: %+v %v", d, err)
	}
}

func TestSendNowUnavailableStillHasQueuedReceipt(t *testing.T) {
	for _, durable := range []bool{false, true} {
		name := "memory"
		if durable {
			name = "mysql_8_0_13"
		}
		t.Run(name, func(t *testing.T) {
			a, _ := internalDeliveryRig(t)
			ctx := context.Background()
			if durable {
				pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { pg.Close() })
				repo := NewMysqlSessionRepo(pg)
				session, _ := a.sessions.Get("s-q")
				if err := repo.SaveSession(session); err != nil {
					t.Fatal(err)
				}
				a.sessions.repo = repo
				a.deliveries = newSessionDeliveryStore(pg.db)
				t.Cleanup(func() {
					_, _ = pg.db.Exec("DELETE FROM session_deliveries WHERE session_id=?", session.ID)
					_ = repo.DeleteSession(session.ID)
				})
			}
			d, err := a.queueSessionDelivery(ctx, "userA", "s-q", "send-now-unavailable", "immediate message", "web", nil, deliveryOpts{WhenBusy: "interject", Origin: &wire.DeliveryOrigin{Kind: wire.OriginPage, PageID: "web"}})
			if err != nil {
				t.Fatal(err)
			}
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Outcome: wire.DeliverReady})
			row, err := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
			if err != nil {
				t.Fatal(err)
			}
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Generation: row.Generation, Outcome: wire.DeliverWritten, Reason: "send_now_unavailable"})
			row, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
			if err != nil {
				t.Fatal(err)
			}
			if receiptOf(row) != "queued" || row.Outcome != wire.DeliverWritten || row.Reason != "send_now_unavailable" {
				t.Fatalf("unavailable shortcut lost native queue receipt: %+v receipt=%s", row, receiptOf(row))
			}
			rows, err := a.deliveries.nativeQueued(ctx, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, v := range rows {
				found = found || v.SessionID == d.SessionID && v.DeliveryID == d.DeliveryID
			}
			if !found {
				t.Fatal("queued shortcut failure fell out of durable queue observation")
			}
			a.noteSessionDelivered("m-q", wire.TermDelivered{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Generation: row.Generation, Outcome: wire.DeliverDelivered})
			row, err = a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
			if err != nil || receiptOf(row) != "delivered" {
				t.Fatalf("native consumption not delivered: %+v %v", row, err)
			}
		})
	}
}

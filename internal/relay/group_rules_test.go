package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func groupUsageFixtures(t *testing.T) []wire.SessionUsageReport {
	t.Helper()
	raw, err := os.ReadFile("../wire/testdata/usage_delta_statusline.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var reports []wire.SessionUsageReport
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var f wire.Frame
		var v wire.SessionUsageReport
		if json.Unmarshal(line, &f) != nil || f.Type != wire.TypeSessionUsageDelta || f.Decode(&v) != nil {
			t.Fatalf("bad usage fixture: %s", line)
		}
		reports = append(reports, v)
	}
	if len(reports) != 2 {
		t.Fatalf("expected two recorded usage frames, got %d", len(reports))
	}
	return reports
}

func groupFinishDelivery(t *testing.T, app *App, dc *wsConn, machine string, delivery wire.TermDeliver, text string) {
	t.Helper()
	app.noteSessionDelivered(machine, wire.TermDelivered{SessionID: delivery.SessionID, DeliveryID: delivery.DeliveryID,
		Generation: delivery.Generation, Outcome: wire.DeliverDelivered})
	groupDaemonFrame(t, app, dc, machine, wire.TypeTurnDone, wire.TurnDone{
		SessionID: delivery.SessionID, Generation: delivery.Generation, Code: "success", Message: text,
	})
}

func groupReadDelivery(t *testing.T, dc *wsConn) wire.TermDeliver {
	t.Helper()
	frame := groupAwaitFrame(t, dc, wire.TypeTermDeliver)
	var delivery wire.TermDeliver
	if err := frame.Decode(&delivery); err != nil {
		t.Fatal(err)
	}
	return delivery
}

func groupWaitView(t *testing.T, api groupHTTPFixture, path string, ready func(wire.GroupView) bool) wire.GroupView {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		var current wire.GroupView
		api.json(http.MethodGet, path, nil, &current)
		if ready(current) {
			return current
		}
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatalf("group did not reach requested state: %+v", current)
		}
	}
}

func TestGroupControlRoundsBudgetPause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"summary_enabled", true}, {"summary_disabled", false}} {
		t.Run(tc.name, func(t *testing.T) {
			pg, _ := historyTestMySQL(t)
			config := &Config{Inf: InfConfig{ActionUsageSummary: tc.enabled, UsageRedisAddr: os.Getenv("KITE_TEST_REDIS_ADDR"), UsageRedisDB: 2}}
			if tc.enabled && config.Inf.UsageRedisAddr == "" {
				t.Fatal("KITE_TEST_REDIS_ADDR is required by the action usage fixture")
			}
			app := NewAppWithDeps(config, zap.NewNop(), AppDeps{DB: pg, TerminalInbox: NewMysqlTerminalEventInbox(pg), ActionDossier: NewMysqlActionDossierStore(pg)})
			_ = newRelaySchedule(app, func() bool { return true })
			app.terminalInboxReady = true
			go app.runGroupWorker(t.Context())
			machine := "group-usage-machine"
			dc := seedOwnedMachine(app, groupTestOwner, machine, "")
			dc.eventAckCap = true
			for _, sid := range []string{"group-usage-a", "group-usage-b", "group-usage-c"} {
				seedTUISession(t, app, machine, sid, "claude-code")
			}
			api := groupHTTPFor(t, app)
			var group wire.GroupView
			api.json(http.MethodPost, "/v1/groups", map[string]any{"name": "群预算", "topic": "限额", "budgetUsd": 0.10,
				"members": map[string]any{"pick": []string{"group-usage-a", "group-usage-b"}}, "idempotencyKey": "usage-create"}, &group)
			path := "/v1/groups/" + group.GroupID
			var target string
			for _, m := range group.Members {
				if m.SessionID == "group-usage-a" {
					target = m.MemberID
				}
			}
			if target == "" {
				t.Fatal("usage fixture is missing its target member")
			}
			for i := 0; i < 2; i++ {
				groupFinishDelivery(t, app, dc, machine, groupReadDelivery(t, dc), "跳过")
			}
			groupWaitView(t, api, path, func(g wire.GroupView) bool {
				return len(g.Members) == 2 && g.Members[0].State == "skipped" && g.Members[1].State == "skipped"
			})

			fixtures := groupUsageFixtures(t)
			dispatch := func(sid string, report wire.SessionUsageReport) {
				t.Helper()
				report.SessionID = sid
				if sid == "group-usage-b" {
					report.NativeSessionID += "-b"
				}
				raw, err := json.Marshal(mustFrame(t, wire.TypeSessionUsageDelta, report))
				if err != nil {
					t.Fatal(err)
				}
				handled, accepted := app.dispatchUsageDeltaUS(machine, dc, raw)
				if !handled || !accepted {
					t.Fatal("delta did not enter the usage pool")
				}
			}
			dispatch("group-usage-a", fixtures[0])
			dispatch("group-usage-b", fixtures[0])
			if tc.enabled {
				groupWaitView(t, api, path, func(g wire.GroupView) bool { return g.Topic.UsageMode == "full" })
			}
			api.json(http.MethodPost, path+"/control", map[string]any{"op": "nominate", "memberId": target}, nil)
			ask := groupReadDelivery(t, dc)
			if ask.SessionID != "group-usage-a" {
				t.Fatalf("nominate delivered to %s", ask.SessionID)
			}
			dispatch("group-usage-a", fixtures[1])
			if tc.enabled {
				// Wait for the asynchronous ingress pool to apply the recorded frame.
				timeout := time.NewTimer(5 * time.Second)
				defer timeout.Stop()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					if got := app.groupLatestCost("group-usage-a", groupCost{}); got.Micros == 442279 {
						break
					}
					select {
					case <-ticker.C:
					case <-timeout.C:
						t.Fatal("second usage report did not reach the group")
					}
				}
			}
			groupFinishDelivery(t, app, dc, machine, ask, "跳过")
			if !tc.enabled {
				var current wire.GroupView
				api.json(http.MethodGet, path, nil, &current)
				if current.Topic.UsedUsd != 0 || current.Topic.UsageMode != "rounds_only" {
					t.Fatalf("disabled usage result = %+v", current.Topic)
				}
				return
			}
			paused := groupWaitView(t, api, path, func(g wire.GroupView) bool { return g.Topic.State == "paused" })
			if used := int64(math.Round(paused.Topic.UsedUsd * 1e6)); used != 158851 || paused.Topic.UsageMode != "full" || paused.Topic.PauseReason != "budget" {
				t.Fatalf("budget result = %+v (used %d micro-USD)", paused.Topic, used)
			}
			final := fixtures[1]
			cost := 0.50
			final.SessionID, final.At, final.LastAt = "group-usage-a", final.At.Add(time.Minute), final.At.Add(time.Minute)
			final.Final, final.Mode, final.EstimatedUSD, final.Revision, final.PrevRevision = true, "absolute", &cost, final.Revision+1, 0
			if !app.acceptUsageSummaryUS(machine, dc, reliableFrame(t, wire.TypeSessionUsageSummary, final, "group-final", 1)) {
				t.Fatal("final summary was not accepted")
			}
			app.groupReconcile(t.Context())
			var current wire.GroupView
			api.json(http.MethodGet, path, nil, &current)
			if int64(math.Round(current.Topic.UsedUsd*1e6)) != 216572 {
				t.Fatalf("final usage = %+v", current.Topic)
			}
			api.json(http.MethodPost, path+"/members", map[string]any{"add": map[string]any{"pick": []string{"group-usage-c"}}}, nil)
			groupWaitView(t, api, path, func(g wire.GroupView) bool { return g.Topic.UsageMode == "partial" })
		})
	}
}

func TestGroupMentionBroadcastAndLengthLimit(t *testing.T) {
	app := newTestApp()
	store, _ := groupFileTestStore(t, "local")
	app.groupObjects = newObjectStorage(store, "")
	go app.runGroupWorker(t.Context())
	const machine = "group-rules"
	dc := seedOwnedMachine(app, groupTestOwner, machine, "")
	for _, sid := range []string{"group-rules-a", "group-rules-b"} {
		seedTUISession(t, app, machine, sid, "claude-code")
	}
	api := groupHTTPFor(t, app)
	group := api.create("group-rules-a", "group-rules-b")
	path := "/v1/groups/" + group.GroupID
	for i := 0; i < 2; i++ {
		groupFinishDelivery(t, app, dc, machine, groupReadDelivery(t, dc), "跳过")
	}
	groupWaitView(t, api, path, func(g wire.GroupView) bool {
		return len(g.Members) == 2 && g.Members[0].State == "skipped" && g.Members[1].State == "skipped"
	})
	target := group.Members[0]
	var sent struct {
		Asked []string
	}
	api.toolOK("kite_group_say", map[string]any{"groupId": group.GroupID, "text": "请给出判断", "mentions": []string{target.MemberID}}, &sent)
	if len(sent.Asked) != 1 || sent.Asked[0] != target.MemberID {
		t.Fatalf("mention asked %+v", sent.Asked)
	}
	ask := groupReadDelivery(t, dc)
	if ask.SessionID != target.SessionID || ask.WhenBusy != "queue" {
		t.Fatalf("target delivery = %+v", ask)
	}
	full := strings.Repeat("甲", 450)
	groupFinishDelivery(t, app, dc, machine, ask, full)
	groupWaitView(t, api, path, func(g wire.GroupView) bool {
		for _, member := range g.Members {
			if member.MemberID == target.MemberID {
				return member.State == "read"
			}
		}
		return false
	})
	var page struct {
		Messages []wire.GroupMessageView
	}
	api.toolOK("kite_group_read_messages", map[string]any{"groupId": group.GroupID, "memberId": target.MemberID}, &page)
	if len(page.Messages) == 0 || len([]rune(page.Messages[0].Text)) != 200 || !page.Messages[0].Truncated || page.Messages[0].FullLink == "" {
		t.Fatalf("long reply = %+v", page.Messages)
	}
	var doc struct{ Text string }
	api.toolOK("kite_group_read_file", map[string]any{"groupId": group.GroupID, "path": fmt.Sprintf("发言/%d.md", page.Messages[0].Seq), "version": 1}, &doc)
	if doc.Text != full {
		t.Fatalf("full reply has %d runes, want 450", len([]rune(doc.Text)))
	}
	if got := termDelivers(dc); len(got) != 0 {
		t.Fatalf("mention delivered to unasked member: %+v", got)
	}
}

package relay

import (
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestBotEventTriggersFromRealSources(t *testing.T) {
	for _, tc := range []struct {
		event string
		emit  func(*testing.T, *App, Session)
	}{
		{"session_waiting", func(_ *testing.T, a *App, s Session) { a.noteLoopSessionWaiting(s, "operator") }},
		{"session_ended", func(t *testing.T, a *App, s Session) {
			if err := a.storeLoopSessionEnded(s); err != nil {
				t.Fatal(err)
			}
		}},
		{"review_requested", func(t *testing.T, a *App, s Session) {
			if err := a.notifySubmissionHost(AgentTask{Owner: s.StartedBy}, ActionWorkRecord{ID: "submission", Version: 1},
				actionSubmission{SourceSession: s.ID, LaneKey: "B", Kind: "report"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"session_stalled", func(t *testing.T, a *App, s Session) {
			if err := a.emitModelStop(t.Context(), s, modelStopRecord{Owner: s.StartedBy, ModelStopView: wire.ModelStopView{Code: wire.ModelStopCodeLogin}}, "fixture"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.event, func(t *testing.T) {
			a, api, clock, _ := botTestApp(t, "2026-12-01T10:00:00Z")
			b := botTestCreate(t, api, tc.event, wire.BotTrigger{Kind: "event", Event: tc.event}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
			scoped := botTestCreate(t, api, tc.event+" scoped", wire.BotTrigger{Kind: "event", Event: tc.event, TaskID: "tk_other"}, "skip",
				wire.BotLimits{}, wire.BotDelivery{Notify: true})
			a.registry.Disconnect("m-bot")
			start := wire.SessionStarted{SessionID: "s-event", MachineID: "m-bot", Agent: "claude", StartedBy: groupTestOwner}
			if err := a.sessions.Start(start); err != nil {
				t.Fatal(err)
			}
			s, _ := a.sessions.Get(start.SessionID)
			tc.emit(t, a, s)
			if tc.event == "session_waiting" {
				tc.emit(t, a, s)
				tc.emit(t, a, s)
			}
			a.botsTick(t.Context())
			a.botsTick(t.Context())
			rows := botTestRuns(t, a, b.BotID)
			if len(rows) != 1 || rows[0].Source != "event" || rows[0].Event != tc.event ||
				rows[0].State != "missed" || rows[0].Reason != "machine_offline" {
				t.Fatalf("runs for %s = %+v", tc.event, rows)
			}
			if tc.event == "session_waiting" && rows[0].MergedCount != 2 {
				t.Fatalf("merged waiting events = %d, want 2", rows[0].MergedCount)
			}
			if rows := botTestRuns(t, a, scoped.BotID); len(rows) != 0 {
				t.Fatalf("event from another task fired a scoped automation: %+v", rows)
			}
			if tc.event == "session_waiting" {
				other := start
				other.SessionID = "s-event-other"
				if err := a.sessions.Start(other); err != nil {
					t.Fatal(err)
				}
				otherSession, _ := a.sessions.Get(other.SessionID)
				tc.emit(t, a, otherSession)
				a.botsTick(t.Context())
				merged := map[string]int{}
				for _, r := range botTestRuns(t, a, b.BotID) {
					merged[r.SourceRef] = r.MergedCount + 1
				}
				if len(merged) != 2 || merged[start.SessionID] != 3 || merged[other.SessionID] != 1 {
					t.Fatalf("another session's event merged into the first: %+v", merged)
				}
			}
			_, head, err := a.agentEvents.AgentEventBounds(t.Context(), groupTestOwner)
			cursor, cursorErr := a.bots.eventCursor(t.Context(), groupTestOwner)
			if err != nil || cursorErr != nil || cursor != head || head == 0 {
				t.Fatalf("consumed cursor = %d, event head = %d, errors %v %v", cursor, head, err, cursorErr)
			}
			start.SessionID, start.Purpose = "s-automation-event", wire.SessionPurposeAutomation
			if err := a.sessions.Start(start); err != nil {
				t.Fatal(err)
			}
			automation, _ := a.sessions.Get(start.SessionID)
			if err := a.storeLoopEvent(groupTestOwner, sessiontools.EventSessionWaiting, &automation, "", "", nil, ""); err != nil {
				t.Fatal(err)
			}
			if events, err := a.agentEvents.ListAgentEvents(t.Context(), groupTestOwner, head, 10); err != nil || len(events) != 0 {
				t.Fatalf("automation leaked into event log: %v %v", events, err)
			}
			if tc.event == "session_waiting" {
				clock.set(t, "2026-12-01T10:31:00Z")
				tc.emit(t, a, s)
				a.botsTick(t.Context())
				if rows := botTestRuns(t, a, b.BotID); len(rows) != 3 {
					t.Fatalf("event outside dedupe window = %+v", rows)
				}
			}
		})
	}
}

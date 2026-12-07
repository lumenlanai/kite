package relay

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestResumeTextDeliveredAfterInputReady(t *testing.T) {
	sample, err := os.ReadFile("testdata/resume_text/2026-11-12-ubuntu-upgrade.jsonl")
	if err != nil || len(strings.Split(strings.TrimSpace(string(sample)), "\n")) != 71 {
		t.Fatalf("recording missing: %v", err)
	}
	type recorded struct{ Lane, Session, Vendor, Source, Outcome, Reason string }
	lanes := map[string]recorded{}
	for _, line := range strings.Split(strings.TrimSpace(string(sample)), "\n") {
		var event recorded
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		old := lanes[event.Lane]
		if event.Session != "" {
			old.Session = event.Session
		}
		if event.Vendor != "" {
			old.Vendor = event.Vendor
		}
		if event.Outcome == "not_confirmed" {
			old.Outcome, old.Reason = event.Outcome, event.Reason
		}
		lanes[event.Lane] = old
	}
	for _, outcome := range []string{"case-a", "case-b", "case-c", "case-d", "case-e", "case-f", "failure", "reconnect", "waiting"} {
		t.Run(outcome, func(t *testing.T) {
			a := newTestApp()
			if outcome == "waiting" {
				start, ready, confirm := resumeTextStartTimeout, resumeTextReadyTimeout, resumeTextConfirmTimeout
				resumeTextStartTimeout, resumeTextReadyTimeout, resumeTextConfirmTimeout = time.Millisecond, time.Millisecond, time.Millisecond
				defer func() {
					resumeTextStartTimeout, resumeTextReadyTimeout, resumeTextConfirmTimeout = start, ready, confirm
				}()
			}

			dc := seedOwnedMachine(a, "userA", "m-resume", "")
			dc.termDeliverJoinCap = true
			record := lanes[outcome]
			sid := record.Session
			if sid == "" {
				sid = "s_00000000-0000-4000-8000-00000000fa01"
			}
			seedTUISession(t, a, "m-resume", sid, "codex")
			if _, _, err := a.sessions.DoneDurable(sid, "", true); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{"sessionId": sid, "idempotencyKey": "resume-once", "text": "continue this work"})
			ctx := context.Background()
			if _, err := a.agentToolCall(ctx, localSessionAgent("userA", ""), sessiontools.Resume, raw); err != nil {
				t.Fatal(err)
			}
			rows, err := a.deliveries.list(ctx, "userA", sid, false)
			if err != nil || len(rows) != 1 || rows[0].Reason != wire.WaitStart {
				t.Fatalf("resume accepted without synchronous waiting ledger: %+v %v", rows, err)
			}
			id := rows[0].DeliveryID
			s, _ := a.sessions.Get(sid)
			a.handleDaemonFrame("m-resume", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, MachineID: "m-resume", Agent: "codex", Vendor: "codex", TUI: true, AwaitReady: true, RequestID: s.PendingResumeRequestID}))
			// The four failed production lanes remain preparing beyond the old 750ms guess.
			if outcome == "case-a" || outcome == "case-b" || outcome == "case-c" || outcome == "case-d" {
				timer := time.NewTimer(1500 * time.Millisecond)
				<-timer.C
			}
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeTermDeliver {
					t.Fatal("text sent before ready")
				}
			}
			if outcome == "failure" {
				a.handleDaemonFrame("m-resume", mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: sid, RequestID: s.PendingResumeRequestID, Code: "native_missing"}))
			} else if outcome != "waiting" {
				if outcome == "reconnect" {
					a.hub.removeDaemon("m-resume", dc)
					dc = seedOwnedMachine(a, "userA", "m-resume", "")
					dc.termDeliverJoinCap = true
				}
				if err := a.applySessionReady("m-resume", wire.SessionReady{SessionID: sid, RequestID: s.PendingResumeRequestID}); err != nil {
					t.Fatal(err)
				}
				row, _ := a.deliveries.lookup(ctx, "userA", sid, id)
				a.noteSessionDelivered("m-resume", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(row), Outcome: wire.DeliverReady})
				row, _ = a.deliveries.lookup(ctx, "userA", sid, id)
				result, reason := wire.DeliverDelivered, ""
				if outcome == "case-f" {
					result, reason = record.Outcome, record.Reason
					if result != wire.DeliverNotConfirmed || reason != "native_queue_not_confirmed" {
						t.Fatalf("recorded uncertain result missing: %+v", record)
					}
				}
				a.noteSessionDelivered("m-resume", wire.TermDelivered{SessionID: sid, DeliveryID: daemonDeliveryID(row), Generation: row.Generation, Outcome: result, Reason: reason})
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				st, _ := a.resumeTexts.get(sid)
				if st.State != resumeTextPending {
					break
				}
				time.Sleep(time.Millisecond)
			}
			st, _ := a.resumeTexts.get(sid)
			want := resumeTextDelivered
			if outcome == "waiting" {
				want = resumeTextWaiting
				if st.Code != wire.WaitStart {
					t.Fatalf("waiting reason=%+v", st)
				}
			}
			if outcome == "failure" {
				want = resumeTextFailed
				cur, _ := a.sessions.Get(sid)
				if cur.Phase != wire.PhaseEnded || cur.ResumeFailure != "native_missing" {
					t.Fatalf("failed resume presentation did not settle: %+v", cur)
				}
				if st.Code != "resume_not_started" || st.Detail != "native_missing" {
					rows, _ := a.deliveries.list(ctx, "userA", sid, false)
					cur, _ := a.sessions.Get(sid)
					t.Fatalf("failure not specific: %+v rows=%+v session=%+v", st, rows, cur)
				}
			}
			if outcome == "case-f" {
				want = resumeTextUnconfirmed
				if st.Code != "native_queue_not_confirmed" {
					t.Fatalf("lost daemon reason: %+v", st)
				}
			}
			if st.State != want || st.Code == "resume_failed" {
				t.Fatalf("resume result=%+v want %s", st, want)
			}
			if outcome != "failure" && outcome != "waiting" {
				replay, err := a.deliverResumeText(ctx, "userA", sid, "continue this work", "resume-once")
				if err != nil || replay.DeliveryID != id {
					t.Fatalf("stable ledger identity lost across tracker reconstruction: %+v %v", replay, err)
				}
			}

			collectDaemonFrames(dc)
			if _, err := a.agentToolCall(ctx, localSessionAgent("userA", ""), sessiontools.Resume, raw); err != nil {
				t.Fatal(err)
			}
			rows, _ = a.deliveries.list(ctx, "userA", sid, false)
			if len(rows) != 1 || rows[0].DeliveryID != id {
				t.Fatalf("same key created another row: %+v", rows)
			}
			for _, f := range collectDaemonFrames(dc) {
				if f.Type == wire.TypeTermDeliver {
					t.Fatal("same-key retry resent terminal text")
				}
			}
		})
	}
}

package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func TestActionMemberNoticeDelivery(t *testing.T) {
	for _, name := range []string{"idle", "busy", "replacement", "acp/idle", "acp/busy", "acp/replacement", "acp/failed", "acp/unconfirmed", "acp/restart", "acp/failed-gen-timeout", "acp/failed-gen-not-sent", "acp/confirm-transient", "acp/confirm-timeout-empty"} {
		t.Run(name, func(t *testing.T) {
			scenario, acp := strings.CutPrefix(name, "acp/")
			a := newTestApp()
			ctx := t.Context()
			dc := seedOwnedMachine(a, "userA", "m1", "")
			// busy / replacement：这台电脑接不了并入当前一轮，要紧的提醒也退回排队，等主持这一轮做完。
			dc.memberEventsCap, dc.termDeliverJoinCap = true, scenario != "busy" && scenario != "replacement"
			id := seedCodenameTask(t, a, "成员通知")
			seedHost := func(sid string) {
				if acp {
					mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{MachineID: "m1", SessionID: sid, Agent: "agy", Vendor: "antigravity", Transport: wire.SessionTransportACP, StartedBy: "userA", Workspace: "~/work"})
				} else {
					seedTUISession(t, a, "m1", sid, "claude-code")
				}
			}
			if acp {
				seedHost("sLead")
			}
			var job schedule.Job
			for _, candidate := range a.saJobs() {
				if candidate.Spec.Name == "member.notices" {
					job = candidate
					break
				}
			}
			if job.Spec.Probe == nil {
				t.Fatal("member notice job is not registered")
			}
			step := func() bool {
				t.Helper()
				ready, err := job.Spec.Probe(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if ready {
					if _, err := job.Run(ctx); err != nil {
						t.Fatal(err)
					}
				}
				return ready
			}
			notices := func() []wire.MemberNotice {
				var out []wire.MemberNotice
				for _, frame := range collectDaemonFrames(dc) {
					switch frame.Type {
					case wire.TypeMemberNotice:
						var notice wire.MemberNotice
						if err := frame.Decode(&notice); err != nil || acp || len(notice.Entries) != 1 {
							t.Fatalf("unexpected member.notice: %+v (%v)", notice, err)
						}
						out = append(out, notice)
					case wire.TypeTermDeliver:
						var delivery wire.TermDeliver
						if err := frame.Decode(&delivery); err != nil || !acp || delivery.Source != noticeSourceMember || delivery.NativeQueue {
							t.Fatalf("unexpected term.deliver: %+v (%v)", delivery, err)
						}
						out = append(out, wire.MemberNotice{SessionID: delivery.SessionID, NoticeID: delivery.DeliveryID, Generation: delivery.Generation, Text: delivery.Text, Join: delivery.Join})
					}
				}
				return out
			}
			state := func(want string) {
				t.Helper()
				member, _ := a.sessions.Get("sMember")
				got := a.sessionToolViewOf(member, a.sessionPendingIndexFor("userA")).NotifyDispatcher
				if got == nil || !got.Enabled || got.State != want {
					t.Fatalf("member reminder state = %+v, want %q", got, want)
				}
			}
			startTurn := func(session string) string {
				t.Helper()
				b, ok := a.prepareTurnStarted(session)
				if !ok {
					t.Fatalf("cannot open turn for %s", session)
				}
				return b.Generation
			}
			finishTurn := func(session, generation string) {
				t.Helper()
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: session, Generation: generation, Code: "completed", Message: "工作已完成"}))
			}
			ageNotices := func() {
				a.memberQueue.mu.Lock()
				for id, at := range a.memberQueue.legacySent {
					a.memberQueue.legacySent[id] = at.Add(-31 * time.Second)
				}
				a.memberQueue.mu.Unlock()
			}
			confirmNotice := func(t *testing.T, wantID string) {
				t.Helper()
				ageNotices()
				if !step() {
					t.Fatal("notice queue not runnable for confirmation")
				}
				got := notices()
				if len(got) != 1 || got[0].NoticeID != wantID || got[0].Generation != "" || got[0].Join {
					t.Fatalf("confirmation = %+v, want one empty-generation frame for %s", got, wantID)
				}
			}
			step() // startup replay must have no work to deliver
			if step() {
				t.Fatal("empty notice job must become idle")
			}
			host := "sLead"
			idle := scenario != "busy" && scenario != "replacement"
			var hostTurn string
			if scenario == "busy" || scenario == "replacement" {
				hostTurn = startTurn(host)
			}
			var submissionID string
			switch scenario {
			case "idle", "replacement", "failed", "unconfirmed", "restart", "failed-gen-timeout", "failed-gen-not-sent", "confirm-transient", "confirm-timeout-empty":
				memberTurn := startTurn("sMember")
				raw, err := json.Marshal(map[string]any{"actionId": id, "laneKey": "J", "kind": "report", "payload": map[string]any{"title": "交付报告", "artifacts": []submissionArtifact{{Kind: "pr", Ref: "https://github.com/lumenlanai/kite/pull/100"}}}, "idempotencyKey": "submit-member-work"})
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					out, err := a.agentToolCall(ctx, localSessionAgent("userA", "sMember"), sessiontools.SubmitForReview, raw)
					receipt, ok := out.(submitReceipt)
					if err != nil || !ok || receipt.Status != "routed_to_host" {
						t.Fatalf("submit for review: %v, %v", out, err)
					}
					if scenario == "idle" {
						text, _ := json.Marshal(receipt)
						first, record := strings.Index(string(text), `"submissionId":`), strings.Index(string(text), `"submission":`)
						if first < 0 || record <= first {
							t.Fatalf("submission number follows the record: %s", text)
						}
					}
					got := receipt.SubmissionID
					if submissionID != "" && submissionID != got {
						t.Fatalf("submission replay created %s after %s", got, submissionID)
					}
					submissionID = got
				}
				finishTurn("sMember", memberTurn)
			case "busy":
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "sMember", Blocked: true, Tool: "approval", Source: "vendor-hook"}))
			}
			if idle && !step() {
				t.Fatal("empty notice queue never became runnable after submission")
			}
			if !idle {
				step()
				if got := notices(); len(got) != 0 {
					t.Fatalf("notice went to a busy host: %+v", got)
				}
				state("queued")
			}
			switch scenario {
			case "busy":
				finishTurn(host, hostTurn)
				step()
			case "replacement":
				seedHost("sNewLead")
				updated, changed, err := a.tasks.SetTaskMain(ctx, "userA", id, host, "sNewLead", time.Now().UTC())
				if err != nil || !changed {
					t.Fatalf("replace host: changed=%t err=%v", changed, err)
				}
				a.cacheTask(updated)
				sessionMutationOK(a.sessions.SetTask(host, id, taskRoleFormer))
				host = "sNewLead"
				sessionMutationOK(a.sessions.SetTask(host, id, taskRoleMain))
				step() // move the pending notice to the current host
				step()
			}
			got := notices()
			if len(got) != 1 || got[0].SessionID != host || got[0].Join || got[0].Generation == "" || got[0].Generation == hostTurn {
				t.Fatalf("expected exactly one new host turn for %s, got %+v", host, got)
			}
			notice := got[0]
			switch scenario {
			case "restart":
				finishTurn(host, notice.Generation)
				q := newMemberNoticeQueue()
				q.rows = a.memberQueue.rows
				a.memberQueue, a.declared = q, &declaredStatuses{}
				if !step() {
					t.Fatal("restarted notice queue not runnable")
				}
				confirm := notices()
				if len(confirm) != 1 || confirm[0].NoticeID != notice.NoticeID || confirm[0].Generation != "" || confirm[0].Join {
					t.Fatalf("after restart got %+v, want one confirmation of %s", confirm, notice.NoticeID)
				}
				if hostSession, _ := a.sessions.Get(host); hostSession.Phase == wire.PhaseTurnRunning {
					t.Fatalf("confirmation opened a new turn: %+v", hostSession)
				}
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{SessionID: host, DeliveryID: notice.NoticeID, Outcome: wire.DeliverDelivered, Generation: notice.Generation}))
				if rows, err := a.pendingMemberNotices(ctx); err != nil || len(rows) != 0 {
					t.Fatalf("old generation delivered receipt did not settle the notice: rows=%+v err=%v", rows, err)
				}
				state("delivered")
				events, err := a.agentEvents.ListSessionEvents(ctx, AgentEventQuery{Owner: "userA", SessionIDs: []string{host}, Kinds: []string{eventNoticeReceived}, Newest: true, Limit: 10})
				found := false
				for _, ev := range events {
					if eventDetail(ev)["generation"] == notice.Generation {
						found = true
					}
				}
				if err != nil || !found {
					t.Fatalf("notice received event lost generation %s: %+v err=%v", notice.Generation, events, err)
				}
				return
			case "failed-gen-timeout", "failed-gen-not-sent":
				finishTurn(host, notice.Generation)
				confirmNotice(t, notice.NoticeID)
				reason := wire.DeliverReasonTimeout
				if scenario == "failed-gen-not-sent" {
					reason = wire.DeliverReasonNotSent
				}
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{SessionID: host, DeliveryID: notice.NoticeID, Outcome: wire.DeliverFailed, Reason: reason, Generation: notice.Generation}))
				if rows, err := a.pendingMemberNotices(ctx); err != nil || len(rows) != 1 || rows[0].Status != "failed" {
					t.Fatalf("non-empty generation failed receipt did not settle: rows=%+v err=%v", rows, err)
				}
				state("failed")
				return
			case "confirm-transient":
				finishTurn(host, notice.Generation)
				confirmNotice(t, notice.NoticeID)
				for _, reason := range []string{wire.DeliverReasonNotSent, wire.DSRErrorDaemonUpgrading} {
					a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{SessionID: host, DeliveryID: notice.NoticeID, Outcome: wire.DeliverFailed, Reason: reason, Generation: ""}))
					if hostSession, _ := a.sessions.Get(host); hostSession.Phase == wire.PhaseTurnRunning {
						t.Fatalf("transient confirmation failure %s opened a turn: %+v", reason, hostSession)
					}
				}
				ageNotices()
				if !step() {
					t.Fatal("notice queue not runnable after transient failure")
				}
				retry := notices()
				if len(retry) != 1 || retry[0].NoticeID != notice.NoticeID || retry[0].Generation != "" || retry[0].Join {
					t.Fatalf("after transient failure got %+v, want another confirmation of %s", retry, notice.NoticeID)
				}
				if hostSession, _ := a.sessions.Get(host); hostSession.Phase == wire.PhaseTurnRunning {
					t.Fatalf("transient confirmation opened a turn: %+v", hostSession)
				}
				return
			case "confirm-timeout-empty":
				finishTurn(host, notice.Generation)
				confirmNotice(t, notice.NoticeID)
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{SessionID: host, DeliveryID: notice.NoticeID, Outcome: wire.DeliverFailed, Reason: wire.DeliverReasonTimeout, Generation: ""}))
				if !step() {
					t.Fatal("notice queue not runnable after timeout confirmation")
				}
				resent := notices()
				if len(resent) != 1 || resent[0].NoticeID != notice.NoticeID || resent[0].Generation == "" || resent[0].Generation == notice.Generation {
					t.Fatalf("timeout confirmation got %+v, want one resend in a new turn", resent)
				}
				if hostSession, _ := a.sessions.Get(host); hostSession.Phase != wire.PhaseTurnRunning || hostSession.PhaseGeneration != resent[0].Generation {
					t.Fatalf("resent notice did not start a turn: %+v", hostSession)
				}
				return
			}
			step()
			if got := notices(); len(got) != 0 {
				t.Fatalf("notice sent again while its receipt is in flight: %+v", got)
			}
			if hostSession, _ := a.sessions.Get(host); hostSession.Phase != wire.PhaseTurnRunning || hostSession.PhaseGeneration != notice.Generation {
				t.Fatalf("host did not start the reminder turn: %+v", hostSession)
			}
			if submissionID != "" {
				refs, found, err := a.noticeRefs.get(ctx, "userA", host, notice.NoticeID)
				if err != nil || !found {
					t.Fatalf("read host notice refs: found=%t err=%v", found, err)
				}
				matches := 0
				for _, ref := range refs.Refs {
					if ref.Kind == wire.NoticeRefSubmission && ref.ID == submissionID {
						matches++
					}
				}
				if matches != 1 {
					t.Fatalf("notice does not point to the submission exactly once: %+v", refs.Refs)
				}
				if acp && scenario == "idle" {
					items := []wire.ConvItem{{DeliveryID: notice.NoticeID, Source: wire.ConvSourceKite}, {DeliveryID: notice.NoticeID, Source: wire.ConvSourceKite, Sender: &wire.ConvSender{Kind: wire.ConvSenderUser}}}
					frame := mustFrame(t, wire.TypeConvSnapshot, wire.ConvSnapshot{SessionID: host, Items: items})
					ids, err := a.convDeliveryIDs(t.Context(), host, frame)
					if err != nil {
						t.Fatal(err)
					}
					projected := restoreDeliveryIDs(frame, "userA", ids)
					var snapshot wire.ConvSnapshot
					if err := projected.Decode(&snapshot); err != nil || len(snapshot.Items) != 2 {
						t.Fatalf("notice snapshot: %+v (%v)", snapshot, err)
					}
					system, user := snapshot.Items[0], snapshot.Items[1]
					if system.Sender == nil || system.Sender.Kind != wire.ConvSenderSystem || system.Sender.Class != wire.ConvClassNotice || len(system.Refs) != len(refs.Refs) || user.Sender == nil || user.Sender.Kind != wire.ConvSenderUser || len(user.Refs) != 0 {
						t.Fatalf("unexpected notice projection: %+v", snapshot.Items)
					}
				}
			}
			if acp {
				receipt := func(outcome, generation, reason string) {
					a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{SessionID: host, DeliveryID: notice.NoticeID, Outcome: outcome, Generation: generation, Reason: reason}))
				}
				before, _ := a.taskOf(id)
				if scenario == "failed" || scenario == "unconfirmed" {
					outcome, reason, code := wire.DeliverFailed, wire.DeliverReasonNotSent, turnInputNotDeliveredCode
					if scenario == "unconfirmed" {
						outcome, reason, code = wire.DeliverNotConfirmed, "", turnInputUnconfirmedCode
					}
					receipt(outcome, notice.Generation, reason)
					state("failed")
					after, _ := a.taskOf(id)
					history, err := a.sessions.repo.LoadEvents(host, 0, 100)
					var done wire.TurnDone
					for _, event := range history {
						if event.Type == wire.TypeTurnDone {
							_ = event.Frame.Decode(&done)
						}
					}
					step()
					if err != nil || done.Generation != notice.Generation || done.Code != code || after.NoticeCursor != before.NoticeCursor || len(notices()) != 0 {
						t.Fatalf("failed notice settled incorrectly: done=%+v cursor=%d→%d err=%v", done, before.NoticeCursor, after.NoticeCursor, err)
					}
					return
				}
				receipt(wire.DeliverWaiting, notice.Generation, wire.WaitTurn)
				state("queued")
				receipt(wire.DeliverWritten, "wrong-generation", "")
				state("queued")
				current, _ := a.sessions.Get(host)
				step()
				if current.Phase != wire.PhaseTurnRunning || current.PhaseGeneration != notice.Generation || len(notices()) != 0 {
					t.Fatalf("waiting or wrong-generation receipt disturbed the reminder turn: %+v", current)
				}
				receipt(wire.DeliverWritten, notice.Generation, "")
				state("delivered")
				written, _ := a.taskOf(id)
				receipt(wire.DeliverDelivered, notice.Generation, "")
				finishTurn(host, notice.Generation)
				after, _ := a.taskOf(id)
				current, _ = a.sessions.Get(host)
				if written.NoticeCursor <= before.NoticeCursor || after.NoticeCursor != written.NoticeCursor || current.Phase != wire.PhaseReady {
					t.Fatalf("notice/turn settled incorrectly: cursor=%d→%d→%d phase=%s", before.NoticeCursor, written.NoticeCursor, after.NoticeCursor, current.Phase)
				}
			} else {
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeMemberNoticeReceipt, wire.MemberNoticeReceipt{SessionID: host, NoticeID: notice.NoticeID, Generation: notice.Generation, Status: "injected"}))
			}
			step()
			if got := notices(); len(got) != 0 {
				t.Fatalf("notice sent again after its receipt: %+v", got)
			}
			state("delivered")
			if scenario == "idle" {
				if !strings.Contains(notice.Text, "（J："+submissionID+"）") && (acp || !strings.Contains(notice.Entries[0].Text, "（J："+submissionID+"）")) {
					t.Fatalf("missing submission reference in reminder: %+v", notice)
				}
				caller := localSessionAgent("userA", host)
				logged, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 500)
				var entries []AgentEvent
				for _, ev := range logged {
					if ev.Kind == sessiontools.EventSubmissionRequested {
						entries = append(entries, ev)
					}
				}
				if err != nil || len(entries) != 1 || eventDetail(entries[0])["submissionVersion"] != float64(1) {
					t.Fatalf("submission event: %+v %v", entries, err)
				}
				cursor := ""
				for i := range 2 {
					args, _ := json.Marshal(map[string]string{"actionId": id, "cursor": cursor})
					value, err := a.agentToolCall(ctx, caller, sessiontools.GetActionDigest, args)
					d, ok := value.(actionDigest)
					if err != nil || !ok || d.Unchanged != (i == 1) || d.PendingSubmissions == nil ||
						len(*d.PendingSubmissions) != 1 || (*d.PendingSubmissions)[0].SubmissionID != submissionID {
						t.Fatalf("digest %d: %+v %v", i, value, err)
					}
					cursor = d.Cursor
				}
				args, _ := json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: id}, SubmissionID: "sb_nope",
					ExpectedVersion: 1, Decision: "pass", IdempotencyKey: "verify-missing-submission"})
				_, err = a.agentToolCall(ctx, caller, sessiontools.DecideSubmission, args)
				var detail struct{ Pending []pendingSubmission }
				if err == nil || err.Error() != "submission_not_found" || json.Unmarshal(toolArgumentDetail(err), &detail) != nil ||
					len(detail.Pending) != 1 || detail.Pending[0].SubmissionID != submissionID {
					t.Fatalf("unknown submission: %v %s", err, toolArgumentDetail(err))
				}
			}
		})
	}
}

func TestMustFixReturnsToRunningSubmissionSource(t *testing.T) {
	for _, sourceState := range []string{"running", "missing", "ended"} {
		t.Run(sourceState, func(t *testing.T) {
			a := newTestApp()
			taskID := seedCodenameTask(t, a, "交审退回")
			dc := seedOwnedMachine(a, "userA", "m1", "")
			dc.termDeliverNativeQueueCap = true
			ctx := context.Background()
			lane, found, err := a.dossier.GetLane(ctx, "userA", taskID, "J")
			if err != nil || !found {
				t.Fatal(err)
			}
			lane.SessionID = "s-reviewed-gone"
			if _, err := a.dossier.UpsertLane(ctx, lane); err != nil {
				t.Fatal(err)
			}
			source := "sMember"
			if sourceState == "missing" {
				source = "s-source-gone"
			}
			if sourceState == "ended" {
				a.sessions.Done(source, "completed")
			}
			body, _ := json.Marshal(actionSubmission{TargetSession: lane.SessionID, SourceSession: source, LaneKey: "J", Kind: "report", State: "submitted", Audience: "host", ReviewMode: "host_first"})
			rec, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: ActionWorkRecord{Owner: "userA", TaskID: taskID, Kind: "submission", ID: "sb_return_source", Data: body}, Idem: &WriteKeyClaim{Key: "seed-return", Op: "submission", ArgsSHA: digest.JSON(string(body))}, Now: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: taskID}, SubmissionID: rec.ID, ExpectedVersion: rec.Version, Decision: "must_fix", Note: "补齐证据", IdempotencyKey: "return-source"})
			wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			out, err := a.decideSubmission(wait, localSessionAgent("userA", "sLead"), args)
			if err != nil {
				t.Fatal(err)
			}
			result := out.(map[string]any)
			if sourceState != "running" {
				reason := "submission_source_session_not_found"
				if sourceState == "ended" {
					reason = "submission_source_session_ended"
				}
				if result["memberNotified"] != false || result["reason"] != reason {
					t.Fatalf("non-actionable failure: %+v", result)
				}
				return
			}
			if result["memberNotified"] != true {
				t.Fatalf("running reviewer not notified: %+v", result)
			}
			returned, err := a.deliveries.lookup(ctx, "userA", source, result["deliveryId"].(string))
			if err != nil || returned.WhenBusy != "interject" {
				t.Fatalf("return mode=%+v err=%v", returned, err)
			}
			var routed bool
			for _, frame := range collectDaemonFrames(dc) {
				if frame.Type == wire.TypeTermDeliver {
					var cmd wire.TermDeliver
					_ = frame.Decode(&cmd)
					if cmd.SessionID == source && cmd.NativeQueue {
						routed = true
					}
					if cmd.SessionID == lane.SessionID {
						t.Fatal("feedback incorrectly sent to reviewed target")
					}
				}
			}
			if !routed {
				t.Fatal("must_fix feedback did not use action-internal native queue")
			}
		})
	}
}

// C4：真实 MCP 入口通过 PR 时回送附言；空白不送，重放不重复送。
func TestSubmissionPassReturnsHostNoteOnce(t *testing.T) {
	for _, note := range []string{"已合入，请清理", "", "  "} {
		t.Run(fmt.Sprintf("note=%q", note), func(t *testing.T) {
			a := newTestApp()
			taskID := seedCodenameTask(t, a, "通过附言")
			dc := seedOwnedMachine(a, "userA", "m1", "")
			dc.termDeliverNativeQueueCap = true
			ctx := context.Background()
			member := localSessionAgent("userA", "sMember")
			call := func(tool string, args map[string]any) (any, error) {
				raw, _ := json.Marshal(args)
				ctx, normalized, _, err := a.prepareToolArguments(ctx, sessiontools.DossierTools(), tool, "userA", "session:sMember", "sMember", raw, false)
				if err != nil {
					return nil, err
				}
				return a.agentToolCall(ctx, member, tool, normalized)
			}
			path := "报告/J.md"
			doc, err := call(sessiontools.PutActionDoc, map[string]any{"actionId": taskID, "path": path, "content": "改动记录"})
			if err != nil {
				t.Fatal(err)
			}
			link := doc.(map[string]any)["doc"].(actionFileView).Link
			args := map[string]any{"actionId": taskID, "laneKey": "J", "kind": "report", "payload": map[string]any{}, "idempotencyKey": "report-recovery"}
			_, err = call(sessiontools.SubmitForReview, args)
			if err == nil || err.Error() != "submission_payload_required" {
				t.Fatalf("missing payload: %v", err)
			}
			var detail struct{ Example map[string]any }
			if json.Unmarshal(toolArgumentDetail(err), &detail) != nil {
				t.Fatal(err)
			}
			if _, err = call(sessiontools.SubmitForReview, detail.Example); err != nil {
				t.Fatalf("copy example: %v", err)
			}
			_, err = call(sessiontools.SubmitForReview, map[string]any{"actionId": taskID, "laneKey": "J", "kind": "report", "title": "Review", "summary": "Summary"})
			detail.Example = nil
			if err == nil || json.Unmarshal(toolArgumentDetail(err), &detail) != nil || !strings.Contains(mcpErrorText(err), "payload.title") || !strings.Contains(mcpErrorText(err), "payload.note") {
				t.Fatalf("top-level fields: %v", err)
			}
			if _, err = call(sessiontools.SubmitForReview, detail.Example); err != nil {
				t.Fatalf("copy relocated fields example: %v", err)
			}
			args["idempotencyKey"] = "report-path"
			args["payload"] = map[string]any{"path": path}
			report, err := call(sessiontools.SubmitForReview, args)
			if err != nil {
				t.Fatal(err)
			}
			var reportSubmission actionSubmission
			if err := json.Unmarshal(report.(submitReceipt).Submission.Data, &reportSubmission); err != nil || len(reportSubmission.Payload.Artifacts) != 1 || reportSubmission.Payload.Artifacts[0] != (submissionArtifact{"doc", link}) {
				t.Fatalf("path report: %+v, %v", reportSubmission, err)
			}
			_, english, _ := strings.Cut(agenttext.T(agenttext.EN, "submission.tool.submit", sessiontools.DossierPathParams()), "Minimal report: ")
			english = strings.NewReplacer("tk_example", taskID, "TOOLS", "J").Replace(strings.TrimSuffix(english, "."))
			var minimal map[string]any
			if err := json.Unmarshal([]byte(english), &minimal); err != nil {
				t.Fatalf("English example %q: %v", english, err)
			}
			if _, err = call(sessiontools.SubmitForReview, minimal); err != nil {
				t.Fatalf("copy English example: %v", err)
			}
			_, err = call(sessiontools.SubmitForReview, map[string]any{"actionId": taskID, "kind": "ruling", "payload": map[string]any{}})
			detail.Example = nil
			if err == nil || json.Unmarshal(toolArgumentDetail(err), &detail) != nil || detail.Example["laneKey"] != "J" {
				t.Fatalf("ruling without lane: %v", err)
			}
			if _, err = call(sessiontools.SubmitForReview, detail.Example); err != nil {
				t.Fatalf("copy ruling example: %v", err)
			}
			remote := agentCredential{ID: "remote-debug", Owner: "userA", Scopes: agentScopes}
			debugArgs, _ := json.Marshal(map[string]any{"actionId": taskID, "laneKey": "J", "kind": "debug_page", "machineId": "m1", "payload": map[string]any{"port": 3000, "path": "../bad"}, "idempotencyKey": "remote-debug"})
			_, err = a.agentToolCall(ctx, remote, sessiontools.SubmitForReview, debugArgs)
			detail.Example = nil
			if err == nil || json.Unmarshal(toolArgumentDetail(err), &detail) != nil || detail.Example["machineId"] != "m1" {
				t.Fatalf("remote debug page: %v", err)
			}
			debugArgs, _ = json.Marshal(detail.Example)
			if _, err = a.agentToolCall(ctx, remote, sessiontools.SubmitForReview, debugArgs); err != nil {
				t.Fatalf("copy debug page example: %v", err)
			}
			args["payload"] = map[string]any{"path": "报告/J-不存在.md"}
			args["idempotencyKey"] = "missing-path"
			if _, err = call(sessiontools.SubmitForReview, args); err == nil || err.Error() != "doc_not_found" {
				t.Fatalf("missing path: %v", err)
			}
			args["kind"], args["idempotencyKey"] = "pr", "pass-note-submit"
			for _, bad := range []string{"fix/example", "https://github.com/lumenlanai/../pull/1", "https://github.com/./kite/pull/1"} {
				args["payload"] = map[string]any{"path": bad}
				if _, err = call(sessiontools.SubmitForReview, args); err == nil || err.Error() != "invalid_arguments" {
					t.Fatalf("%s as PR: %v", bad, err)
				}
			}
			const prLink = "https://github.com/lumenlanai/kite/pull/2194"
			args["payload"] = map[string]any{"path": prLink}
			out, err := call(sessiontools.SubmitForReview, args)
			if err != nil {
				t.Fatal(err)
			}
			row := out.(submitReceipt).Submission
			var submitted actionSubmission
			if json.Unmarshal(row.Data, &submitted) != nil || len(submitted.Payload.Artifacts) != 1 || submitted.Payload.Artifacts[0] != (submissionArtifact{"pr", prLink}) {
				t.Fatalf("path PR: %+v", submitted)
			}
			var raw json.RawMessage
			collectDaemonFrames(dc)
			deliveryID := fmt.Sprintf("submission-return:%s:%d", row.ID, row.Version+1)
			// 原版本重试、已通过版本重试都不得生成另一条送达。
			for _, version := range []int{row.Version, row.Version, row.Version + 1} {
				raw, _ = json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: taskID}, SubmissionID: row.ID, ExpectedVersion: version, Decision: "pass", Note: note, IdempotencyKey: fmt.Sprintf("pass-note-version-%d", version)})
				wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				_, err = a.agentToolCall(wait, localSessionAgent("userA", "sLead"), sessiontools.DecideSubmission, raw)
				cancel()
				if err != nil {
					t.Fatal(err)
				}
			}
			d, err := a.deliveries.lookup(ctx, "userA", "sMember", deliveryID)
			if strings.TrimSpace(note) == "" {
				if err == nil {
					t.Fatalf("空附言不应送达：%+v", d)
				}
			} else if err != nil || d.WhenBusy != "interject" || !strings.Contains(d.Text, note) || !strings.Contains(d.Text, "通过") {
				t.Fatalf("通过附言未按既有方式送回成员：%+v %v", d, err)
			}
			sends := 0
			for _, f := range collectDaemonFrames(dc) {
				if f.Type != wire.TypeTermDeliver {
					continue
				}
				var cmd wire.TermDeliver
				if f.Decode(&cmd) == nil && cmd.DeliveryID == daemonDeliveryID(d) {
					sends++
					if cmd.SessionID != "sMember" || !cmd.NativeQueue {
						t.Fatalf("附言送错成员或方式：%+v", cmd)
					}
				}
			}
			want := 0
			if strings.TrimSpace(note) != "" {
				want = 1
			}
			if sends != want {
				t.Fatalf("通过附言发送 %d 次，预期 %d", sends, want)
			}
			if want == 0 {
				return
			}
			readArgs, _ := json.Marshal(map[string]string{"actionId": taskID})
			read := func(owner, sid string) actionDigest {
				t.Helper()
				out, err := a.agentToolCall(ctx, localSessionAgent(owner, sid), sessiontools.GetActionDigest, readArgs)
				if err != nil {
					t.Fatalf("%s cannot read digest: %v", sid, err)
				}
				return out.(actionDigest)
			}
			if digest := read("userA", "sMember"); digest.LatestReview == nil || digest.LatestReview.Note != note {
				t.Fatalf("current member lost the review: %+v", digest)
			}
			if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: "userA", TaskID: taskID, LaneKey: "K", Title: "会话整体摘要标记", Status: laneStatusPlanned, UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			seedTUISession(t, a, "m1", "sNewHost", "claude-code")
			task, changed, err := a.tasks.TransitionTask(ctx, "userA", taskID, TaskTransition{From: []string{actionStateActive}, To: actionStateActive, ExpectedMain: ptrStr("sLead"), NextMain: ptrStr("sNewHost"), At: time.Now()})
			if err != nil || !changed {
				t.Fatal(changed, err)
			}
			a.cacheTask(task)
			sessionMutationOK(a.sessions.SetTask("sNewHost", taskID, taskRoleMain))
			lane, found, err := a.dossier.GetLane(ctx, "userA", taskID, "J")
			if err != nil || !found {
				t.Fatal(found, err)
			}
			lane.SessionID = "sNewMember"
			if _, err := a.dossier.UpsertLane(ctx, lane); err != nil {
				t.Fatal(err)
			}
			seedTUISession(t, a, "m1", "sUnrelated", "claude-code")
			for _, sid := range []string{"sLead", "sMember", "sUnrelated", "sNewHost"} {
				if _, err := a.agentToolCall(ctx, localSessionAgent("userA", sid), sessiontools.GetActionResumePack, readArgs); err != nil {
					t.Fatalf("%s cannot read resume pack: %v", sid, err)
				}
				digest := read("userA", sid)
				if digest.LatestReview != nil || strings.Contains(digest.Text, note) || !strings.Contains(digest.Text, "会话整体摘要标记") {
					t.Fatalf("%s received the wrong digest: %+v", sid, digest)
				}
			}
			for _, name := range []string{sessiontools.GetActionResumePack, sessiontools.GetActionDigest} {
				if _, err := a.agentToolCall(ctx, localSessionAgent("other", "sOther"), name, readArgs); err == nil || err.Error() != "action_not_found" {
					t.Fatalf("%s exposed an action from another account: %v", name, err)
				}
			}
		})
	}
}

func TestHostClosesRosterMemberWithoutExtraConfirmation(t *testing.T) {
	a := newTestApp()
	taskID := seedCodenameTask(t, a, "交付收起")
	dc := seedOwnedMachine(a, "userA", "m1", "")
	a.declared.note("sMember", sessiontools.StatusDelivered, "report:rf", "已交付并由主持放行")
	raw, _ := json.Marshal(map[string]any{"sessionId": "sMember", "idempotencyKey": "tidy-reported-member"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := a.agentConfirmSessionControl(ctx, localSessionAgent("userA", "sLead"), sessiontools.Close, raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(out)
	var preview map[string]any
	_ = json.Unmarshal(encoded, &preview)
	if preview["confirmationToken"] != nil {
		t.Fatalf("roster member required per-member user approval: %s task=%s", encoded, taskID)
	}
	var closed bool
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeSessionKill {
			closed = true
		}
	}
	if !closed {
		t.Fatalf("authorized roster close not dispatched: %s", encoded)
	}

	// 主持直接派出、没登记成员名单的对话（如投产读回用的临时对话）：同样一次就关（用户 2026-11-06）。
	a.sessions.NoteDispatch("sProbe", sessionDispatch{BySession: "sLead", Goal: "读回", TaskID: taskID, TaskRole: taskRoleMember})
	seedTUISession(t, a, "m1", "sProbe", "claude-code")
	raw, _ = json.Marshal(map[string]any{"sessionId": "sProbe", "idempotencyKey": "close-probe"})
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second) // 上一次关闭会等到超时才返回，不能共用
	defer cancel2()
	out, err = a.agentConfirmSessionControl(ctx2, localSessionAgent("userA", "sLead"), sessiontools.Close, raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ = json.Marshal(out)
	if strings.Contains(string(encoded), "confirmationToken") {
		t.Fatalf("host-dispatched conversation required user approval to close: %s", encoded)
	}
	kills := 0
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeSessionKill {
			kills++
		}
	}
	if kills != 1 {
		t.Fatalf("host close of its own probe dispatched %d kill frames, want exactly 1: %s", kills, encoded)
	}
	// #31：名单内与主持自己派出的对话一次调用直接关，不建卡。
	a.actionGrants.mu.Lock()
	cards := len(a.actionGrants.approvals)
	a.actionGrants.mu.Unlock()
	if cards != 0 || strings.Contains(string(encoded), "decisionId") {
		t.Fatalf("host close created %d approval cards: %s", cards, encoded)
	}
}

// endFailRepo 让指定会话的结束落不了库（模拟持久化故障）。
type endFailRepo struct {
	SessionRepo
	id   string
	fail atomic.Bool
}

func (r *endFailRepo) SaveSession(s Session) error {
	if r.fail.Load() && s.ID == r.id && s.EndedAt != nil {
		return errors.New("sessions store unavailable")
	}
	return r.SessionRepo.SaveSession(s)
}

// C2：关闭指令送到 daemon 以后，daemon 不回结束（或说登记表里没有它），relay 也会在时限内把对话记成结束并留档。
func TestCloseSessionSettlesWhenDaemonNeverEnds(t *testing.T) {
	oldDeadline, oldRetry := closeSettleDeadline, closeSettleRetryEvery
	t.Cleanup(func() { closeSettleDeadline, closeSettleRetryEvery = oldDeadline, oldRetry })
	closeSettleDeadline, closeSettleRetryEvery = 50*time.Millisecond, 10*time.Millisecond
	a := newTestApp()
	taskID := seedCodenameTask(t, a, "关闭收敛")
	dc := seedOwnedMachine(a, "userA", "m1", "")
	repo := &endFailRepo{SessionRepo: a.sessions.repo, id: "sWeb"}
	a.sessions.repo = repo
	for _, sid := range []string{"sWeb", "sGone"} {
		a.sessions.NoteDispatch(sid, sessionDispatch{BySession: "sLead", Goal: "读回", TaskID: taskID, TaskRole: taskRoleMember})
		seedTUISession(t, a, "m1", sid, "codex")
	}
	// 复刻生产那一幕：relay 重启时挂起，daemon 重连报活后复活，之后再关。
	alive := wire.Hello{HasRunningSessions: true, RunningSessions: []string{"sLead", "sMember", "sWeb", "sGone"}}
	a.sessions.Suspend("sMember", "relay_restart")
	a.reconcileDaemonSessions("m1", alive, a.helloStartingFor("m1", alive), false, 0)
	mcpClose := func(sid, key string) (string, error) {
		raw, _ := json.Marshal(map[string]any{"sessionId": sid, "idempotencyKey": key})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		out, err := a.agentConfirmSessionControl(ctx, localSessionAgent("userA", "sLead"), sessiontools.Close, raw)
		js, _ := json.Marshal(out)
		return string(js), err
	}
	until := func(check func() string) {
		for end := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) { // poll-ok: 等定时器收尾
			failure := check()
			if failure == "" {
				return
			}
			if time.Now().After(end) {
				t.Fatal(failure)
			}
		}
	}
	forced := func(sid string) bool {
		s, _ := a.sessions.Get(sid)
		return s.EndedAt != nil && s.Code == wire.SessionEndCloseForced
	}
	// ① MCP：daemon 收下关闭、从不回结束。先回 closing + settleBy，到点 relay 记成 close_forced 并留档。
	if js, err := mcpClose("sMember", "close-member"); err != nil || !strings.Contains(js, `"status":"closing"`) || !strings.Contains(js, `"settleBy"`) {
		t.Fatalf("8 秒内没结束应回 closing + settleBy: %s %v", js, err)
	}
	until(func() string {
		if !forced("sMember") {
			return "sMember 应在时限内记成 close_forced"
		}
		if done, err := a.sessions.HasSessionDoneInCurrentLifecycle("sMember"); err != nil || !done {
			return fmt.Sprintf("sMember 已记成 close_forced，留档检查未通过: done=%v err=%v", done, err)
		}
		return ""
	})
	// ③ 之后 hello 又报它还活着：不复活，补发一次关闭。
	collectDaemonFrames(dc)
	a.reconcileDaemonSessions("m1", alive, a.helloStartingFor("m1", alive), false, 0)
	kills := 0
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeSessionKill {
			kills++
		}
	}
	if !forced("sMember") || kills != 1 {
		t.Fatalf("close_forced 不该被 hello 复活，应补发一次关闭: kills=%d", kills)
	}
	// 收尾持久化一直失败：重试 3 次后再调关闭回 close_unconfirmed；恢复后网页再关一次就收敛。
	repo.fail.Store(true)
	if js, err := mcpClose("sWeb", "close-web-1"); err != nil || !strings.Contains(js, `"status":"closing"`) {
		t.Fatalf("第一次关闭应回 closing: %s %v", js, err)
	}
	until(func() string {
		_, failed, _ := a.closeSettleState("sWeb")
		if !failed {
			return "持久化失败 3 次后应标成收尾失败"
		}
		return ""
	})
	if _, err := mcpClose("sWeb", "close-web-2"); err == nil || !strings.HasPrefix(err.Error(), "close_unconfirmed") {
		t.Fatalf("收尾失败后再关应回 close_unconfirmed: %v", err)
	}
	// #12：用户在卡上同意的关闭按实时状态处理：对话还在跑就重发关闭，不被上一次的 close_unconfirmed 永久挡住。
	asker := agentCredential{ID: "close-card", Owner: "userA", Scopes: agentScopes, ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.agentAuth.createCredential(context.Background(), asker); err != nil {
		t.Fatal(err)
	}
	card, err := a.agentConfirmSessionControl(context.Background(), asker, sessiontools.Close, json.RawMessage(`{"sessionId":"sWeb","idempotencyKey":"close-web-card"}`))
	cardID, _ := decodeJournalResult(card)["decisionId"].(string)
	if err != nil || cardID == "" {
		t.Fatalf("close card: %v %v", card, err)
	}
	collectDaemonFrames(dc)
	if _, _, err := a.finishDecision(context.Background(), "userA", cardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	resent := 0
	for _, f := range collectDaemonFrames(dc) {
		if f.Type == wire.TypeSessionKill {
			resent++
		}
	}
	if ap, _ := a.approvalOf(cardID); ap.Outcome == nil || ap.Outcome.Code == "close_unconfirmed" || resent == 0 {
		t.Fatalf("approved close after close_unconfirmed: outcome=%+v kills=%d", ap.Outcome, resent)
	}
	repo.fail.Store(false)
	a.killSessionAs("userA", nil, "", "", wire.SessionKill{RequestID: "web-close", SessionID: "sWeb"}, "")
	until(func() string {
		if !forced("sWeb") {
			return "网页关闭同样收敛到 close_forced"
		}
		return ""
	})

	// ② daemon 回「登记表里没有」：不等时限，立即记成结束。
	closeSettleDeadline = time.Hour
	a.killSessionAs("userA", nil, "", "", wire.SessionKill{RequestID: "web-gone", SessionID: "sGone"}, "")
	a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionKillResult, wire.SessionKillResult{
		RequestID: "web-gone", SessionID: "sGone", Status: wire.SessionKillFailed, Code: wire.SessionKillCodeNotFound,
	}))
	if !forced("sGone") {
		t.Fatal("登记表里没有它就立即结束")
	}
}

func TestRulingPayloadValidationAndReturnBody(t *testing.T) {
	p := submissionPayload{
		Question:  "这个字段用哪一种写法？",
		Lanes:     []string{"J3"},
		Object:    "internal/wire/events.ts:effort",
		Options:   submissionOptions{{ID: "a", Label: "方案甲"}, {ID: "b", Label: "方案乙"}},
		Recommend: "a",
	}
	if err := validateRulingPayload(p, 2); err != nil {
		t.Fatalf("合法裁定被拒：%v", err)
	}
	if err := validateRulingPayload(p, 1); err == nil {
		t.Fatal("少于 2 个选项应被拒")
	}
	dup := p
	dup.Options = submissionOptions{{ID: "a", Label: "甲"}, {ID: "a", Label: "乙"}}
	if err := validateRulingPayload(dup, 2); err == nil {
		t.Fatal("重复选项 id 应被拒")
	}
	body := rulingReturnBody("sb_1", actionSubmission{Choice: "b", Payload: p}, "理由")
	for _, want := range []string{"主持裁定（sb_1）", "方案乙（b）", "理由"} {
		if !strings.Contains(body, want) {
			t.Fatalf("回送正文缺 %q：%s", want, body)
		}
	}
	if opt := findSubmissionOption(p.Options, "a"); opt == nil || opt.Label != "方案甲" {
		t.Fatalf("按 id 找选项失败：%+v", opt)
	}
}

func TestRulingReturnFailureNotifiesHostOnce(t *testing.T) {
	a := newTestApp()
	id := seedCodenameTask(t, a, "回送通知")
	task, _ := a.taskOf(id)
	row := ActionWorkRecord{ID: "sub-ruling", Version: 2}
	for i := 0; i < 2; i++ {
		if err := a.noticeRulingReturnFailed(context.Background(), task, row, "s-gone", "session_unavailable"); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := a.pendingMemberNotices(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("notices=%+v err=%v", rows, err)
	}
	body := memberSessionNoticeText(agenttext.ZH, rows, noticeNames{}).Body
	if !strings.Contains(body, "裁定没送到提交者") {
		t.Fatalf("failure hidden: %s", body)
	}
	if err := a.collectMemberNotices(context.Background()); err != nil {
		t.Fatal(err)
	}
	fresh, _ := a.pendingMemberNotices(context.Background())
	if len(fresh) != 1 {
		t.Fatalf("duplicate routed notice: %+v", fresh)
	}
}

func TestRulingSubmissionRoundTrip(t *testing.T) {
	longLabel := strings.Repeat("Long option ", 16)
	for _, tc := range []struct {
		name, first, choice, label, decision string
		options                              any
	}{
		{"objects", "fifo", "fifo", "Keep FIFO", "pass", []submissionOption{{ID: "fifo", Label: "Keep FIFO"}, {ID: "interject", Label: "Allow interject"}}},
		{"strings-id", "1", "2", "Allow interject", "pass", []string{"Keep FIFO", "Allow interject"}},
		{"strings-label", "1", "Allow interject", "Allow interject", "pass", []string{"Keep FIFO", "Allow interject"}},
		{"objects-missing-id", "1", "2", "Allow interject", "pass", []submissionOption{{Label: "Keep FIFO"}, {Label: "Allow interject"}}},
		{"long-label", "fifo", longLabel, longLabel, "pass", []submissionOption{{ID: "fifo", Label: "Keep FIFO"}, {ID: "long", Label: longLabel}}},
		{"must-fix", "fifo", "", "", "must_fix", []submissionOption{{ID: "fifo", Label: "Keep FIFO"}, {ID: "interject", Label: "Allow interject"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp()
			ctx := t.Context()
			id := seedCodenameTask(t, a, "裁定全链路")
			dc := seedOwnedMachine(a, "userA", "m1", "")
			dc.termDeliverNativeQueueCap = true
			payload := map[string]any{"question": "Which delivery policy?", "object": "delivery policy", "lanes": []string{"J"}, "rulingOptions": tc.options, "recommend": tc.first}
			if _, plain := tc.options.([]string); plain {
				payload["options"] = payload["rulingOptions"]
				delete(payload, "rulingOptions")
			}
			raw, _ := json.Marshal(map[string]any{"actionId": id, "laneKey": "J", "kind": "ruling", "audience": "host", "payload": payload, "idempotencyKey": "ruling-roundtrip"})
			raw, _, argErr := checkToolArguments(sessiontools.DossierTools(), sessiontools.SubmitForReview, "sMember", raw)
			if argErr != nil {
				t.Fatal(argErr)
			}
			result, err := a.agentToolCall(ctx, localSessionAgent("userA", "sMember"), sessiontools.SubmitForReview, raw)
			if err != nil {
				t.Fatal(err)
			}
			row := result.(submitReceipt).Submission
			events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, ev := range events {
				if ev.Kind != sessiontools.EventSubmissionRequested {
					continue
				}
				var detail map[string]any
				if err := json.Unmarshal(ev.Payload, &detail); err != nil {
					t.Fatal(err)
				}
				if detail["submissionId"] == row.ID && detail["kind"] == "ruling" {
					found = true
				}
			}
			if !found {
				t.Fatal("host submission.requested omitted ruling kind")
			}
			// The fake daemon reports that the member's terminal is still getting ready.
			// Wait for its reply without putting a short deadline on the dossier writes.
			replied := make(chan struct{})
			go func() {
				defer close(replied)
				for {
					select {
					case <-ctx.Done():
						return
					case msg := <-dc.send:
						var delivery wire.TermDeliver
						if msg.json.Type == wire.TypeTermDeliver && msg.json.Decode(&delivery) == nil && delivery.SessionID == "sMember" {
							a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: delivery.SessionID, DeliveryID: delivery.DeliveryID, Outcome: wire.DeliverWaiting, Reason: wire.WaitTerminal})
							return
						}
					}
				}
			}()
			t.Cleanup(func() { <-replied })
			decide := func(choice, key string, version int) (any, error) {
				args, _ := json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: id}, SubmissionID: row.ID, ExpectedVersion: version, Decision: tc.decision, Choice: choice, Note: "Keep one ordered lane", IdempotencyKey: key})
				args, _, argErr := checkToolArguments(sessiontools.DossierTools(), sessiontools.DecideSubmission, "sLead", args)
				if argErr != nil {
					return nil, argErr
				}
				return a.agentToolCall(ctx, localSessionAgent("userA", "sLead"), sessiontools.DecideSubmission, args)
			}
			secondLabel := "Allow interject"
			if tc.name == "long-label" {
				secondLabel = longLabel
			}
			if tc.decision == "pass" {
				for _, invalid := range []struct{ choice, code string }{{"", "ruling_choice_required"}, {"missing", "ruling_choice_invalid"}} {
					_, err := decide(invalid.choice, "bad-"+invalid.code, row.Version)
					var detail struct {
						Options []submissionOption `json:"options"`
					}
					if err == nil || err.Error() != invalid.code || json.Unmarshal(toolArgumentDetail(err), &detail) != nil || len(detail.Options) != 2 || detail.Options[0].ID != tc.first || detail.Options[1].Label != secondLabel {
						t.Fatalf("choice %q: %v %s", invalid.choice, err, toolArgumentDetail(err))
					}
				}
			}
			out, err := decide(tc.choice, "choose-fifo", row.Version)
			if err != nil {
				t.Fatal(err)
			}
			view := out.(map[string]any)
			updated := view["submission"].(ActionWorkRecord)
			delivery := fmt.Sprintf("submission-return:%s:%d", row.ID, updated.Version)
			if view["deliveryId"] != delivery || view["memberNotified"] != true {
				t.Fatalf("ruling was not returned to submitter: %+v", view)
			}
			reply, err := a.deliveries.lookup(ctx, "userA", "sMember", delivery)
			if reply.WhenBusy != "interject" {
				t.Fatalf("ruling return mode=%+v", reply)
			}
			if tc.decision == "must_fix" {
				if err != nil || reply.Text != "交审被退回，主持意见：Keep one ordered lane" {
					t.Fatalf("ruling feedback not returned: %+v %v", reply, err)
				}
				var returned actionSubmission
				if json.Unmarshal(updated.Data, &returned) != nil || returned.State != "host_returned" {
					t.Fatalf("ruling not returned: %s", updated.Data)
				}
				return
			}
			if err != nil || !strings.Contains(reply.Text, "Which delivery policy?") || !strings.Contains(reply.Text, tc.label) {
				t.Fatalf("ruling message lost question/choice: %+v %v", reply, err)
			}
			if _, err := decide(tc.choice, "replay-fifo", updated.Version); err != nil {
				t.Fatal(err)
			}
			if _, err := decide("missing", "replace-choice", updated.Version); err == nil || err.Error() != "submission_already_decided" {
				t.Fatalf("decision changed after ruling: %v", err)
			}
			events, err = a.agentEvents.ListAgentEvents(ctx, "userA", 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, ev := range events {
				if ev.Kind == sessiontools.EventSubmissionDecided {
					var detail map[string]any
					_ = json.Unmarshal(ev.Payload, &detail)
					if detail["submissionId"] == row.ID {
						count++
					}
				}
			}
			if count != 1 {
				t.Fatalf("ruling replay emitted %d decisions", count)
			}
			rows, err := a.deliveries.list(ctx, "userA", "sMember", false)
			if err != nil || len(rows) != 1 {
				t.Fatalf("ruling replay duplicated delivery rows: %+v %v", rows, err)
			}
			payload["lanes"] = []string{"missing"}
			raw, _ = json.Marshal(map[string]any{"actionId": id, "laneKey": "J", "kind": "ruling", "audience": "host", "payload": payload, "idempotencyKey": "ruling-unknown-lane"})
			if _, err := a.agentToolCall(ctx, localSessionAgent("userA", "sMember"), sessiontools.SubmitForReview, raw); err == nil || err.Error() != "ruling_lane_unknown" {
				t.Fatalf("unknown ruling lane accepted: %v", err)
			}
		})
	}
}

// 催办只在该催时催：主持看到了（提醒送到、其后做完一轮）的满 60 分钟才催，其余 10 分钟催；每件事只催一次。
// 催办与原提醒的说法不同，不能看起来像又交了一次。走真实的交审 / 自述、提醒任务、回执与轮末帧，读送出的正文与 refs。
func TestMemberWaitingHostRemindsOnce(t *testing.T) {
	// seen：送到且主持做完一轮，成员随后结束一轮把队列行盖掉，中途 relay 重启；needs_input 最后成员又在干活。
	// endFirst：主持那一轮的结束比回执先到。queued：一直没送出。
	// unread：送到了，但主持那一轮因模型出错停下。failed：送达失败，主持另做完一轮。newHost：看过的是前任主持。
	for _, name := range []string{"submission/seen", "submission/queued", "submission/unread", "submission/failed", "submission/newHost", "submission/endFirst",
		"needs_input/seen", "needs_input/queued", "needs_input/unread", "needs_input/failed", "needs_input/newHost", "needs_input/endFirst"} {
		t.Run(name, func(t *testing.T) {
			subject, timing, _ := strings.Cut(name, "/")
			a := newTestApp()
			dc := seedOwnedMachine(a, "userA", "m1", "")
			dc.memberEventsCap, dc.termDeliverJoinCap = true, true
			id := seedCodenameTask(t, a, "等待提醒")
			ctx := context.Background()
			var job schedule.Job
			for _, candidate := range a.saJobs() {
				if candidate.Spec.Name == "member.notices" {
					job = candidate
				}
			}
			turnDone := func(session, generation string, stop *wire.ModelStop) {
				t.Helper()
				a.handleDaemonFrame("m1", mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: session, Generation: generation, Code: "completed", Message: "好的", ModelStop: stop}))
			}
			startTurn := func(session string) string {
				t.Helper()
				boundary, ok := a.prepareTurnStarted(session)
				if !ok {
					t.Fatalf("%s cannot start a turn", session)
				}
				return boundary.Generation
			}
			run := func() (out []wire.MemberNotice) {
				t.Helper()
				if _, err := job.Run(ctx); err != nil {
					t.Fatal(err)
				}
				for _, frame := range collectDaemonFrames(dc) {
					var notice wire.MemberNotice
					if frame.Type == wire.TypeMemberNotice && frame.Decode(&notice) == nil {
						out = append(out, notice)
					}
				}
				return out
			}
			// deliver 跑一次提醒任务，给送到主持的那一条回执；送到了就结束主持这一轮。
			deliver := func(status string, stop *wire.ModelStop) (string, []wire.NoticeRef) {
				t.Helper()
				out := run()
				if len(out) != 1 || len(out[0].Entries) != 1 {
					t.Fatalf("want one reminder, got %+v", out)
				}
				refs, found, err := a.noticeRefs.get(ctx, "userA", out[0].SessionID, out[0].NoticeID)
				if err != nil || !found {
					t.Fatalf("notice refs: %t %v", found, err)
				}
				receipt := mustFrame(t, wire.TypeMemberNoticeReceipt, wire.MemberNoticeReceipt{SessionID: out[0].SessionID, NoticeID: out[0].NoticeID, Generation: out[0].Generation, Status: status})
				if timing == "endFirst" {
					turnDone(out[0].SessionID, out[0].Generation, stop)
				}
				a.handleDaemonFrame("m1", receipt)
				a.handleDaemonFrame("m1", receipt) // 回执重复到达
				if status == "injected" && timing != "endFirst" {
					turnDone(out[0].SessionID, out[0].Generation, stop)
				}
				return out[0].Entries[0].Text, refs.Refs
			}
			memberTurn := startTurn("sMember")
			method, args := sessiontools.ReportStatus, map[string]any{"state": "needs_input", "summary": "请确认方案"}
			if subject == "submission" {
				method, args = sessiontools.SubmitForReview, map[string]any{"actionId": id, "laneKey": "J", "kind": "report", "payload": map[string]any{"title": "成果", "question": "请主持评审成果"}, "idempotencyKey": "waiting-report"}
			}
			raw, _ := json.Marshal(args)
			if _, err := a.agentToolCall(ctx, localSessionAgent("userA", "sMember"), method, raw); err != nil {
				t.Fatal(err)
			}
			rows, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var since time.Time
			var asked uint64
			submissionID := ""
			for _, ev := range rows {
				if ev.Kind == sessiontools.EventSubmissionRequested || ev.Kind == sessiontools.EventSessionStatus {
					since, asked = ev.CreatedAt, ev.Cursor
					submissionID, _ = eventDetail(ev)["submissionId"].(string)
				}
			}
			if since.IsZero() {
				t.Fatal("member event missing")
			}
			first := "1 路在等你回答"
			nudge := func(minutes int) string {
				return fmt.Sprintf("催办（不是新的提问）：1 路还在等你回复（J：已等 %d 分钟）", minutes)
			}
			if subject == "submission" {
				first = "1 路交来了成果，等你评审（J：" + submissionID + "） v1"
				nudge = func(minutes int) string {
					return fmt.Sprintf("催办（不是新的交审）：1 路交来的成果还在等你评审（J：%s，已等 %d 分钟）", submissionID, minutes)
				}
			}
			check := func(text string, refs []wire.NoticeRef, want, absent string) {
				t.Helper()
				if !strings.Contains(text, "- "+want+"。") || strings.Contains(text, absent) {
					t.Fatalf("reminder body: %q, want %q", text, want)
				}
				matches := 0
				for _, ref := range refs {
					if ref.Kind == wire.NoticeRefSubmission && ref.ID == submissionID {
						matches++
					}
				}
				if subject == "submission" && matches != 1 {
					t.Fatalf("submission ref: %+v", refs)
				}
			}
			// restart 丢掉 relay 的内存状态；队列行在生产上落库，原样带过去。
			restart := func() {
				q := newMemberNoticeQueue()
				q.rows = a.memberQueue.rows
				a.memberQueue, a.declared = q, &declaredStatuses{}
				a.memberWaitingDone = newMemberWaitingHostCache(cache.NewRegistry(cache.NoopBus(), nil))
			}
			host := "sLead"
			switch timing {
			case "seen", "newHost", "endFirst":
				text, refs := deliver("injected", nil)
				check(text, refs, first, "催办")
			case "unread":
				deliver("injected", &wire.ModelStop{Vendor: "claude-code", Class: wire.ModelStopClassGeneral, Code: wire.ModelStopCodeQuota, At: time.Now().UTC().Format(time.RFC3339Nano)})
			case "failed":
				deliver("failed", nil)
				turnDone("sLead", startTurn("sLead"), nil)
			}
			switch {
			case timing == "seen":
				turnDone("sMember", memberTurn, nil) // 队列行换成这一轮结束
				if out := run(); len(out) != 0 {
					t.Fatalf("delivery record woke the host: %+v", out)
				}
				events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 100)
				if err != nil {
					t.Fatal(err)
				}
				records := 0
				for _, ev := range events {
					if ev.Kind == "relay.notice_received" && ev.SessionID == "sLead" && eventDetail(ev)["cursor"] == float64(asked) {
						records++
					}
				}
				listed, err := a.agentToolCall(ctx, localSessionAgent("userA", "sLead"), sessiontools.ListMemberEvents, json.RawMessage(`{}`))
				if body, _ := json.Marshal(listed); err != nil || records != 1 || strings.Contains(string(body), "notice_received") {
					t.Fatalf("delivery record: %d, listed %s %v", records, body, err)
				}
			case timing == "failed" && subject == "submission":
				// 后一条（成员又停下了）送到了、主持也做完了一轮，不能算前面那条也看到了。
				turnDone("sMember", memberTurn, nil)
				turnDone("sMember", startTurn("sMember"), nil)
				deliver("injected", nil)
			case timing == "newHost":
				host = "sNewHost"
				seedTUISession(t, a, "m1", host, "claude-code")
				task, changed, err := a.tasks.TransitionTask(ctx, "userA", id, TaskTransition{From: []string{actionStateActive}, To: actionStateActive, ExpectedMain: ptrStr("sLead"), NextMain: ptrStr(host), At: time.Now()})
				if err != nil || !changed {
					t.Fatal(changed, err)
				}
				a.cacheTask(task)
				sessionMutationOK(a.sessions.SetTask(host, id, taskRoleMain))
			}
			if name == "needs_input/unread" {
				// 自述之后、这一轮结束之前重启：轮末没有 coveredBy，仍是提问那一轮自己的收尾。
				restart()
				turnDone("sMember", memberTurn, nil)
			}
			counts := func() (int, int) {
				t.Helper()
				events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 100)
				if err != nil {
					t.Fatal(err)
				}
				n := 0
				for _, ev := range events {
					if ev.Kind == sessiontools.EventMemberWaitingHost {
						n++
						member, _ := a.sessions.Get(ev.SessionID)
						if ev.SessionID != "sMember" || a.memberRecipient(nil, member) != host {
							t.Fatalf("wrong recipient: %+v", ev)
						}
					}
				}
				notices, err := a.notify.Store().(notify.LocalCenterStore).List(ctx, "userA", notify.CategorySession, "", 100)
				if err != nil {
					t.Fatal(err)
				}
				nn := 0
				for _, notice := range notices {
					var payload map[string]any
					_ = json.Unmarshal(notice.Payload, &payload)
					if payload["noticeKind"] == "member_waiting_host" {
						nn++
					}
				}
				return n, nn
			}
			sweep := func(minutes, want int) {
				t.Helper()
				a.sweepMembersWaitingHost(ctx, since.Add(time.Duration(minutes)*time.Minute))
				if n, nn := counts(); n != want || nn != want {
					t.Fatalf("minute %d: %d events / %d notices, want %d", minutes, n, nn, want)
				}
			}
			sweep(9, 0)
			early := 1
			if timing == "seen" || timing == "endFirst" {
				early = 0
			}
			for _, minutes := range []int{11, 12, 40, 59} {
				sweep(minutes, early)
			}
			if timing == "seen" {
				restart()
				sweep(59, 0)
			}
			sweep(61, 1)
			sweep(62, 1)
			switch timing {
			case "seen", "endFirst":
				if name == "needs_input/seen" {
					// 自述已丢、成员又在干活：已入队的催办不送。
					restart()
					startTurn("sMember")
					if out := run(); len(out) != 0 {
						t.Fatalf("stale nudge sent: %+v", out)
					}
					return
				}
				text, refs := deliver("injected", nil)
				check(text, refs, nudge(61), first)
				restart()
				sweep(90, 1)
			case "queued":
				text, refs := deliver("injected", nil)
				check(text, refs, first, "催办")
			}
		})
	}
}

package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// Each precondition and response is a recorded CLI byte stream.
func claudeRecordedRig(t *testing.T, version string) (*ProcSupervisor, *ptySession, *termReplayBackend, string, string) {
	t.Helper()
	sup, ps, b := termReplayRig(t, "claude_delivery", version)
	raw, err := os.ReadFile(filepath.Join("testdata", "claude_delivery", version, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct{ Body, Draft string }
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	return sup, ps, b, meta.Body, meta.Draft
}

func claudeReplayBefore(t *testing.T, b *termReplayBackend, file string) {
	t.Helper()
	for b.next < len(b.segments) && b.segments[b.next].File != file {
		b.feed(b.segments[b.next].data)
		b.next++
	}
	if b.next == len(b.segments) {
		t.Fatalf("recorded segment missing: %s", file)
	}
}

func claudeReplayResize(t *testing.T, ps *ptySession, b *termReplayBackend, cols, rows uint16) {
	t.Helper()
	if err := ps.Resize(cols, rows); err != nil {
		t.Fatal(err)
	}
	b.feed(b.segments[b.next].data)
	b.next++
}

func TestClaudeRestoredUserPasteIsNotSubmittedByRetry(t *testing.T) {
	sup, ps, b, _, draft := claudeRecordedRig(t, "2.1.322/submit-residue")
	claudeReplayBefore(t, b, "15-stash.raw")
	result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "beside-user-paste", Text: "only acknowledge this delivery", Generation: "g-draft", Source: "web"})
	box, known := ps.deliveryInputBox("claude-code")
	if result.Outcome != wire.DeliverWritten || result.Reason != "" || !known || box != squeezeSpaces(draft) || len(writesOf(&b.promptWriteRecorder, "\r")) != 1 {
		t.Fatalf("recorded restored draft: result=%+v box=%q known=%t", result, box, known)
	}
	if len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != 1 || len(writesOf(&b.promptWriteRecorder, "\x7f")) != 0 {
		t.Fatal("user draft was not stashed once and restored without erase")
	}
}

func TestClaudeStopDoesNotWaitForDeferredInterruptRecord(t *testing.T) {
	sup, ps, b, _, _ := claudeRecordedRig(t, "2.1.322")
	claudeReplayBefore(t, b, "06-next-paste.raw")
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Version: "2.1.318", Epoch: "stop"})
	raw, _ := json.Marshal(map[string]any{"type": "user", "uuid": "warm", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "long warm turn"}})
	ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: raw, Off: 0, End: int64(len(raw)) + 1}}, time.Now().UnixMilli())
	if _, state := ps.convProj.CurrentTurn(); state != wire.ConvTurnRunning {
		t.Fatalf("fixture native state=%s", state)
	}
	if err := sup.Stop(wire.SessionStop{SessionID: ps.sessionID}); err != nil {
		t.Fatal(err)
	}
	result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "after-stop", Text: "the next host message", Generation: "g-next", Source: "web"})
	if result.Outcome != wire.DeliverWritten {
		t.Fatalf("Claude deferred interrupt row blocked next message: %+v", result)
	}
}

func TestClaudeLongMessageShowingOnlyItsTailIsSubmitted(t *testing.T) {
	// box_scrolled: Claude 2.1.330 caps the input box and draws "─── ↑ N more ───" as its top border.
	for _, c := range []struct{ form, fixture string }{{"top_clipped=false", "2.1.322/submit-residue"}, {"top_clipped=true", "2.1.322/submit-residue"}, {"box_scrolled", "2.1.330/scrolled-box"}} {
		t.Run(c.form, func(t *testing.T) {
			sup, ps, b, body, _ := claudeRecordedRig(t, c.fixture)
			if c.form == "top_clipped=true" {
				claudeReplayBefore(t, b, "19-resize.raw")
				claudeReplayResize(t, ps, b, 100, 15)
			} else {
				claudeReplayBefore(t, b, "02-long-paste.raw")
			}
			result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "long-tail", Text: body, Generation: "g-long", Source: "mcp"})
			box, known := ps.deliveryInputBox("claude-code")
			if result.Outcome != wire.DeliverWritten || !known || box != "" || len(writesOf(&b.promptWriteRecorder, "\r")) != 1 {
				t.Fatalf("recorded long echo: result=%+v box=%q known=%t", result, box, known)
			}
		})
	}
	// A visible tail shorter than 64 runes cannot confirm the whole message.
	sup, ps, b, body, _ := claudeRecordedRig(t, "2.1.322/short-tail-22x15")
	claudeReplayBefore(t, b, "r22x15-resize.raw")
	claudeReplayResize(t, ps, b, 22, 15)
	result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "short-tail", Text: body, Generation: "g-short", Source: "mcp"})
	box, known := ps.deliveryInputBox("claude-code")
	if result.Outcome != wire.DeliverNotConfirmed || result.Reason != "echo_mismatch" || !result.Erased || !known || box != "" || len(writesOf(&b.promptWriteRecorder, "\r")) != 0 {
		t.Fatalf("short tail must be erased without enter: result=%+v box=%q known=%t", result, box, known)
	}
}

func TestClaudeUnconfirmedDeliveryErasesOnlyItsOwnText(t *testing.T) {
	// scrolled-box: 2.1.330 scrolls the box under "─── ↑ N more ───"; the top of the screen is not the box.
	for _, c := range []struct {
		fixture, resize string
		cols, rows      uint16
	}{{"2.1.322/short-tail-22x15", "r22x15-resize.raw", 22, 15}, {"2.1.330/scrolled-box", "r22x24-resize.raw", 22, 24}} {
		t.Run(c.fixture, func(t *testing.T) {
			sup, ps, b, body, _ := claudeRecordedRig(t, c.fixture)
			claudeReplayBefore(t, b, c.resize)
			claudeReplayResize(t, ps, b, c.cols, c.rows)
			claudeReplayBefore(t, b, "c2-stash.raw")
			draft, known := ps.deliveryInputBox("claude-code")
			if !known || draft == "" {
				t.Fatal("recorded user draft is missing")
			}
			result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "unconfirmed", Text: body, Generation: "g-unconfirmed", Source: "mcp"})
			box, known := ps.deliveryInputBox("claude-code")
			if result.Outcome != wire.DeliverNotConfirmed || result.Reason != "echo_mismatch" || !result.Erased || !known || box != draft || len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != 2 || len(writesOf(&b.promptWriteRecorder, "\r")) != 0 {
				t.Fatalf("only delivery text may be erased: result=%+v box=%q draft=%q known=%t", result, box, draft, known)
			}
		})
	}
}

func TestClaudeEarlierUnsentDeliveryIsErasedNotStashed(t *testing.T) {
	for _, refuseErase := range []bool{false, true} {
		t.Run(fmt.Sprintf("erase_refused=%t", refuseErase), func(t *testing.T) {
			oldStep, oldMax := termLockStepTimeout, termLockMax
			termLockStepTimeout, termLockMax = 30*time.Millisecond, 50*time.Millisecond
			t.Cleanup(func() { termLockStepTimeout, termLockMax = oldStep, oldMax })
			sup, ps, b, body, _ := claudeRecordedRig(t, "2.1.322/residue-tail-100x10-15")
			claudeReplayBefore(t, b, "r100x10-resize.raw")
			claudeReplayResize(t, ps, b, 100, 10)
			cmd := wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "stuck", Text: body, Generation: "g-stuck", Source: "mcp"}
			first := sup.deliverOnce(cmd)
			if first.Outcome != wire.DeliverNotConfirmed || first.Reason != "echo_mismatch" || first.Erased || len(writesOf(&b.promptWriteRecorder, "\r")) != 0 || len(writesOf(&b.promptWriteRecorder, eraseInputBytes("claude-code", len([]rune(body))))) != 0 {
				t.Fatalf("unreadable echo must remain unconfirmed: %+v", first)
			}
			claudeReplayResize(t, ps, b, 100, 15)
			if refuseErase {
				b.segments = b.segments[:b.next] // PTY accepts the erase write, but CLI never redraws an empty input.
			}
			second := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "next", Text: "the next host message", Generation: "g-next", Source: "mcp"})
			box, known := ps.deliveryInputBox("claude-code")
			if refuseErase {
				if second.Outcome != wire.DeliverWaiting || second.Reason != wire.WaitTerminal || len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != 0 || len(writesOf(&b.promptWriteRecorder, "\x1b[200~the next host message\x1b[201~")) != 0 {
					t.Fatalf("unerasable residue must never become a user draft: result=%+v box=%q", second, box)
				}
				return
			}
			if second.Outcome != wire.DeliverWritten || !known || box != "" || len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != 0 || len(writesOf(&b.promptWriteRecorder, eraseInputBytes("claude-code", len([]rune(body))))) != 1 {
				t.Fatalf("earlier delivery must be erased, not stashed: result=%+v box=%q known=%t", second, box, known)
			}
			ledger, err := loadDeliveryLedger(sup.deliveryDir(ps.sessionID))
			if err != nil {
				t.Fatal(err)
			}
			_, entry := ledger.entry(cmd.DeliveryID)
			if entry == nil || entry.Outcome != wire.DeliverNotConfirmed || entry.Reason != "echo_mismatch" || entry.Residue != "" {
				t.Fatalf("earlier delivery ledger entry=%+v", entry)
			}

		})
	}
	// 2.1.330 draws a reverse fake cursor on the first rune of a dim hint (idle suggestion, busy queue hint): not a user draft.
	for _, fixture := range []string{"2.1.330/suggestion-hint", "2.1.330/queued-hint"} {
		sup, ps, b, body, _ := claudeRecordedRig(t, fixture)
		claudeReplayBefore(t, b, "03-paste.raw")
		result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "after-hint", Text: body, Generation: "g-hint", Source: "mcp"})
		box, known := ps.deliveryInputBox("claude-code")
		if result.Outcome != wire.DeliverWritten || !known || box != "" || len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != 0 || len(writesOf(&b.promptWriteRecorder, "\x1b[200~"+body+"\x1b[201~")) != 1 || len(writesOf(&b.promptWriteRecorder, "\r")) != 1 {
			t.Errorf("%s: dim hint must not be stashed as a draft: result=%+v box=%q known=%t", fixture, result, box, known)
		}
	}
}

func TestClaudeUnconfirmedSubmitRestoresDraft(t *testing.T) {
	for _, lateEnter := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_enter=%t", lateEnter), func(t *testing.T) {
			oldStep, oldGap := termLockStepTimeout, termEnterRetryGap
			termLockStepTimeout, termEnterRetryGap = 30*time.Millisecond, time.Millisecond
			t.Cleanup(func() { termLockStepTimeout, termEnterRetryGap = oldStep, oldGap })
			sup, ps, b, _, draft := claudeRecordedRig(t, "2.1.322/submit-residue")
			claudeReplayBefore(t, b, "09-stash.raw")
			if lateEnter {
				// Release a real Enter response only when the cursor probe reaches the CLI.
				// Its restored user draft must never receive an erase or another Enter.
				var restored []byte
				for _, seg := range b.segments {
					if seg.File == "17-delivery-enter.raw" {
						restored = seg.data
					}
				}
				if len(restored) == 0 {
					t.Fatal("recorded Enter response missing")
				}
				for i := range b.segments {
					if b.segments[i].File == "10b-cursor-left.raw" {
						b.segments[i].data = restored
					}
				}
			}
			cmd := wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "unconfirmed-submit", Text: "/fixture_delivery_unconfirmed", Generation: "g-submit", Source: "web"}
			result := sup.deliverOnce(cmd)
			box, known := ps.deliveryInputBox("claude-code")
			erases, stashes, rights := 1, 2, 1
			if lateEnter {
				erases, stashes, rights = 0, 1, 0
			}
			erase := eraseInputBytes("claude-code", len([]rune(cmd.Text)))
			if result.Outcome != wire.DeliverNotConfirmed || result.Reason != "not_submitted" || result.NotSubmitted || !known || box != squeezeSpaces(draft) || len(writesOf(&b.promptWriteRecorder, erase)) != erases || len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != stashes || len(writesOf(&b.promptWriteRecorder, "\r")) != 1 || len(writesOf(&b.promptWriteRecorder, keyLeft)) != 1 || len(writesOf(&b.promptWriteRecorder, keyRight)) != rights {
				t.Fatalf("unconfirmed submit must preserve draft: result=%+v box=%q known=%t writes=%v", result, box, known, b.writes)
			}
			// Same ID is terminal and cannot paste the body or press Enter again.
			writes := len(writesOf(&b.promptWriteRecorder, ""))
			again := sup.deliverOnce(cmd)
			if again.Outcome != wire.DeliverNotConfirmed || len(writesOf(&b.promptWriteRecorder, "")) != writes {
				t.Fatalf("unconfirmed retry wrote again: %+v", again)
			}
		})
	}
}

func TestClaudeStashedDraftSurvivesEarlierResidue(t *testing.T) {
	oldStep, oldMax := termLockStepTimeout, termLockMax
	termLockStepTimeout, termLockMax = 30*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { termLockStepTimeout, termLockMax = oldStep, oldMax })
	sup, ps, b, body, draft := claudeRecordedRig(t, "2.1.322/stashed-residue")
	claudeReplayBefore(t, b, "03-user-stash.raw")
	sup.WriteTermInput(wire.TermInput{SessionID: ps.sessionID}, []byte(keyCtrlS))
	if !ps.claudeUserStash.Load() {
		t.Fatal("viewer stash input was not tracked")
	}
	claudeReplayResize(t, ps, b, 100, 10)
	first := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "stuck-with-user-stash", Text: body, Generation: "g-stuck", Source: "mcp"})
	if first.Outcome != wire.DeliverNotConfirmed || first.Erased {
		t.Fatalf("expected unreadable unconfirmed delivery: %+v", first)
	}
	claudeReplayResize(t, ps, b, 100, 30)
	second := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "after-residue", Text: "the next host message", Generation: "g-next", Source: "mcp"})
	box, known := ps.deliveryInputBox("claude-code")
	if second.Outcome != wire.DeliverWritten || !known || box != "" || !ps.claudeUserStash.Load() || len(writesOf(&b.promptWriteRecorder, keyCtrlS)) != 2 || len(writesOf(&b.promptWriteRecorder, eraseInputBytes("claude-code", len([]rune(body))))) != 1 || len(writesOf(&b.promptWriteRecorder, "\r")) != 1 {
		t.Fatalf("residue erased without replacing original user stash: result=%+v box=%q known=%t", second, box, known)
	}
	sup.WriteTermInput(wire.TermInput{SessionID: ps.sessionID}, []byte(keyCtrlS))
	box, known = ps.deliveryInputBox("claude-code")
	if !known || box != squeezeSpaces(draft) || ps.claudeUserStash.Load() {
		t.Fatalf("original user stash lost: box=%q known=%t", box, known)
	}
}

// Claude 2.1.328 实录：整段粘贴 `!pwd` 让输入框进入命令模式（提示符是 ! 不是 ❯），回车运行。
// 写入序列只能是一次括号粘贴加一次回车；回车之前，命令模式的输入框必须读得出来，且就是这条命令。
func TestClaudeShellDeliveryEntersBashModeFirst(t *testing.T) {
	oldTimeout := deliverPairTimeout
	deliverPairTimeout = 50 * time.Millisecond
	t.Cleanup(func() { deliverPairTimeout = oldTimeout })
	for _, tc := range []struct {
		name, fixture, body string
		hideEcho            bool
	}{
		{"short", "2.1.328/shell-pwd", "!pwd", false},
		{"long", "2.1.332/shell-long", "!sleep 20; echo done", false},
		{"empty-without-echo", "2.1.332/shell-long", "!sleep 20; echo done", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup, ps, b, _, _ := claudeRecordedRig(t, tc.fixture)
			if tc.hideEcho {
				command := strings.TrimPrefix(tc.body, "!")
				frame := &b.segments[2].data
				if !bytes.Contains(*frame, []byte(command)) {
					t.Fatal("the recorded return frame has no shell echo to remove")
				}
				*frame = bytes.ReplaceAll(*frame, []byte(command), []byte(strings.Repeat(" ", len(command))))
			}
			var boxAtEnter string
			var knownAtEnter bool
			b.afterWrite = func(data []byte) {
				if string(data) == "\r" {
					boxAtEnter, knownAtEnter = tuiShellInputBox(ps.screenRaw())
				}
			}
			frames := make(chan wire.TermDelivered, 4)
			sup.emit = func(f wire.Frame) {
				var receipt wire.TermDelivered
				if f.Type == wire.TypeTermDelivered && f.Decode(&receipt) == nil {
					frames <- receipt
				}
			}
			cmd := wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: tc.name, Text: tc.body, Kind: wire.DeliverKindShell, Generation: "g-shell", Source: "web"}
			result := sup.deliverOnce(cmd)
			var seq []string
			b.mu.Lock()
			for _, w := range b.writes {
				if !terminalReplyOnly([]byte(w.data)) {
					seq = append(seq, w.data)
				}
			}
			b.mu.Unlock()
			if !slices.Equal(seq, []string{bracketedPasteStart + tc.body + bracketedPasteEnd, "\r"}) || !knownAtEnter || boxAtEnter != squeezeSpaces(tc.body) {
				t.Fatalf("shell writes %q, input at Enter %q (known=%t)", seq, boxAtEnter, knownAtEnter)
			}
			if box, known := ps.deliveryInputBox("claude-code"); ps.shellEcho.Load() || !known || box != "" {
				t.Fatalf("normal input box after the command: %q (known=%t)", box, known)
			}
			if tc.hideEcho {
				if result.Outcome != wire.DeliverWritten {
					t.Fatalf("empty prompt without echo: %+v", result)
				}
				select {
				case got := <-frames:
					if got.Outcome != wire.DeliverNotConfirmed || got.Reason != "pair_timeout" {
						t.Fatalf("fallback receipt: %+v", got)
					}
				case <-time.After(time.Second):
					t.Fatal("written command did not reach the pairing deadline")
				}
				return
			}
			if result.Outcome != wire.DeliverDelivered || result.Reason != wire.DeliverReasonShellRunning {
				t.Fatalf("recorded shell delivery: %+v", result)
			}
			select {
			case got := <-frames:
				t.Fatalf("screen-confirmed command changed before the record: %+v", got)
			case <-time.After(2 * deliverPairTimeout):
			}
			ps.pairNote(cmd.DeliveryID, pairPaired)
			select {
			case got := <-frames:
				if got.Outcome != wire.DeliverDelivered || got.Reason != "" {
					t.Fatalf("record-confirmed delivery: %+v", got)
				}
			case <-time.After(time.Second):
				t.Fatal("the late record did not clear the running reason")
			}
		})
	}
}

func TestClaudeSlashCommandsDeliver(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
	const version = "2.1.332"
	for _, name := range []string{"compact", "context"} {
		t.Run("verified/"+name, func(t *testing.T) {
			sup, ps, _, _, _ := claudeRecordedRig(t, version+"/slash-"+name)
			ps.configureConv("claude-code", version)
			support := ps.convProj.Snapshot(wire.ConvSnapshotRequest{}).Support
			if !slices.Equal(support.SlashCommands, []string{"compact", "context"}) || !slices.Contains(support.Features, wire.ConvFeatureSlashV1) {
				t.Fatalf("Claude slash support: %+v", support)
			}
			cmd := wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: name, Text: "/" + name, Kind: wire.DeliverKindCommand, Source: "web"}
			if result := sup.deliverOnce(cmd); result.Outcome != wire.DeliverDelivered {
				t.Fatalf("verified command receipt: %+v", result)
			}
		})
	}
	openCode := convproj.New(convproj.Options{Vendor: convproj.VendorOpenCode, Version: "2.0.32"}).Snapshot(wire.ConvSnapshotRequest{}).Support
	if len(openCode.SlashCommands) != 0 || slices.Contains(openCode.Features, wire.ConvFeatureSlashV1) {
		t.Fatalf("OpenCode slash support: %+v", openCode)
	}
	for _, tc := range []struct {
		name, body string
		paired     bool
	}{
		{"compact", "/compact", true},
		{"context", "/context", true},
		{"unknown", "/kite-no-such-cmd", false},
	} {
		t.Run("ordinary/"+tc.name, func(t *testing.T) {
			if !tc.paired {
				oldTimeout := deliverPairTimeout
				deliverPairTimeout = 50 * time.Millisecond
				t.Cleanup(func() { deliverPairTimeout = oldTimeout })
			}
			fixture := version + "/slash-" + tc.name
			sup, ps, b, _, _ := claudeRecordedRig(t, fixture)
			ps.configureConv("claude-code", version)
			turn, state := ps.convProj.CurrentTurn()
			results := make(chan wire.TermDelivered, 4)
			sup.emit = func(f wire.Frame) {
				var receipt wire.TermDelivered
				if f.Type == wire.TypeTermDelivered && f.Decode(&receipt) == nil {
					results <- receipt
				}
			}
			cmd := wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: tc.name, Text: tc.body, Generation: "g-slash", Source: "web"}
			if res := sup.deliverOnce(cmd); res.Outcome != wire.DeliverWritten {
				t.Fatalf("ordinary slash submission: %+v", res)
			}
			data, err := os.ReadFile(filepath.Join("testdata", "claude_delivery", fixture, "transcript.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var off int64
			var rows []convproj.Line
			for row := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
				end := off + int64(len(row)) + 1
				ps.queueConvLine(nativeLine{Data: row, Start: off, End: end})
				off, rows = end, append(rows, convproj.Line{Data: row})
			}
			ps.flushConvLines(true)
			var localFacts int // The output ends the local command exactly once; a replay adds nothing.
			facts := convproj.New(convproj.Options{Vendor: convproj.VendorClaude, Version: version, UserFactSink: func(got []convproj.UserFact) {
				localFacts += len(slices.DeleteFunc(got, func(f convproj.UserFact) bool { return f.Kind != convproj.UserFactLocalCommand }))
			}})
			facts.FeedBatchNoDefer(rows, 0)
			facts.Reset("replay")
			facts.Replaying(true)
			facts.FeedBatchNoDefer(rows, 0)
			if tc.paired && localFacts != 1 {
				t.Fatalf("local command facts = %d, want 1", localFacts)
			}
			want := wire.DeliverNotConfirmed
			if tc.paired {
				want = wire.DeliverDelivered
			}
			select {
			case got := <-results:
				if got.DeliveryID != cmd.DeliveryID || got.Outcome != want || (!tc.paired && got.Reason != "pair_timeout") {
					t.Fatalf("paired result: %+v, want %s", got, want)
				}
			case <-time.After(time.Second):
				t.Fatal("ordinary slash delivery did not settle")
			}
			items := ps.convProj.Snapshot(wire.ConvSnapshotRequest{}).Items
			matching := 0
			for _, item := range items {
				if item.Kind == wire.ConvKindUser && item.DeliveryID == cmd.DeliveryID && item.Source == wire.ConvSourceKite && item.Text == cmd.Text {
					matching++
				}
			}
			if (matching == 1) != tc.paired || matching > 1 || len(writesOf(&b.promptWriteRecorder, "\r")) != 1 {
				t.Fatalf("projection matches=%d or slash command was submitted more than once", matching)
			}
			if after, next := ps.convProj.CurrentTurn(); after != turn || next != state {
				t.Fatalf("slash command opened a turn: %s %s", after, next)
			}
		})
	}
	t.Run("terminal-only command", func(t *testing.T) {
		data, err := os.ReadFile("../convproj/testdata/claude/local-command-model.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		var echo string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "<command-name>/model</command-name>") {
				echo = line
				break
			}
		}
		if echo == "" {
			t.Fatal("recording does not contain a local command echo")
		}
		p := convproj.New(convproj.Options{SessionID: "terminal-only", Vendor: convproj.VendorClaude, Version: "2.1.310"})
		turn, state := p.CurrentTurn()
		p.FeedBatchNoDefer([]convproj.Line{{Data: []byte(echo), End: int64(len(echo)) + 1}}, time.Now().UnixMilli())
		for _, item := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
			if item.Kind == wire.ConvKindUser {
				t.Fatal("a command entered in the terminal appeared as a user message")
			}
		}
		if after, next := p.CurrentTurn(); after != turn || next != state {
			t.Fatalf("terminal command opened a turn: %s %s", after, next)
		}
	})
}

// 只发一张图片、不带文字：回车后输入框变空就是收下了，不能等满窗口再报「没确认」。
func TestClaudeImageOnlyDeliveryIsSubmitted(t *testing.T) {
	sup, ps, b, _, _ := claudeRecordedRig(t, "2.1.330/image-only")
	raw, err := os.ReadFile(filepath.Join("testdata", "claude_delivery", "2.1.330", "image-only", "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct{ Image string }
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Image == "" {
		t.Fatalf("recorded image path: %q %v", meta.Image, err)
	}
	result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "image-only", Attachments: []wire.DeliverAttachment{{Path: meta.Image, Name: "shot.png", Mime: "image/png", Size: 100}}, Generation: "g-image", Source: "web"})
	if result.Outcome != wire.DeliverWritten || result.Reason != "" {
		t.Fatalf("image-only delivery: %+v", result)
	}
	if enters := len(writesOf(&b.promptWriteRecorder, "\r")); enters != 1 {
		t.Fatalf("enters=%d, want exactly one", enters)
	}
	if box, known := ps.deliveryInputBox("claude-code"); !known || box != "" {
		t.Fatalf("input box after submit: %q known=%t", box, known)
	}
}

func TestClaudeStopBeforeReplyEndsTurnFromScreen(t *testing.T) {
	const fixture = "2.1.332/stop-rewind"
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
	data, err := os.ReadFile(filepath.Join("testdata", "claude_delivery", fixture, "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var prompts []struct {
		UUID string
		raw  json.RawMessage
	}
	for row := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var entry struct{ Type, UUID string }
		if err := json.Unmarshal([]byte(row), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Type == "user" && len(prompts) < 2 {
			prompts = append(prompts, struct {
				UUID string
				raw  json.RawMessage
			}{entry.UUID, json.RawMessage(row)})
		}
	}
	if len(prompts) != 2 {
		t.Fatalf("录制应有两条提示，得到 %d", len(prompts))
	}
	for _, tc := range []struct {
		name, busy      string
		prompt          int
		stop, showReady bool
	}{
		{"rewind", "03-short-spin.raw", 0, true, true},
		{"still-busy", "03-short-spin.raw", 0, true, false},
		{"idle-without-stop", "03-short-spin.raw", 0, false, true},
		{"tall-input", "09-tall-spin.raw", 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup, ps, b, _, _ := claudeRecordedRig(t, fixture)
			frames := make(chan wire.Frame, 16)
			sup.emit = func(f wire.Frame) {
				if f.Type == wire.TypeConvEvent || f.Type == wire.TypeTurnDone {
					frames <- f
				}
			}
			sup.SetTurnGenerationCapture(func(string) string { return "g-stop" })
			ps.configureConv("claude-code", "2.1.332")
			ps.convWatched.Store(true)
			claudeReplayBefore(t, b, tc.busy)
			busy, ready := b.segments[b.next].data, b.segments[b.next+1].data
			b.next = len(b.segments) // 本用例经 emitOutput 回放，按键只由桩记录。
			prompt := prompts[tc.prompt]
			ps.queueConvLine(nativeLine{Data: prompt.raw, Start: 0, End: int64(len(prompt.raw) + 1)})
			ps.flushConvLines(true)
			id, state := ps.convProj.CurrentTurn()
			if id == "" || state != wire.ConvTurnRunning {
				t.Fatalf("提交后应有一轮正在工作：id=%s state=%s", id, state)
			}
			if tc.stop {
				if err := sup.Stop(wire.SessionStop{SessionID: ps.sessionID}); err != nil {
					t.Fatal(err)
				}
				if len(writesOf(&b.promptWriteRecorder, "\x1b")) != 1 {
					t.Fatal("停止应写入一个 Esc")
				}
			}
			emit := func(raw []byte) {
				t.Helper()
				out := ps.out.Filter(raw, secretExitPTY).Join(ps.out.Flush(secretExitPTY))
				if out.Len() == 0 {
					t.Fatal("录制片段应有 PTY 输出")
				}
				ps.emitOutput(out)
			}
			emit(busy)
			if _, state := ps.convProj.CurrentTurn(); state != wire.ConvTurnRunning {
				t.Fatalf("仍在转圈时应保持 running，得到 %s", state)
			}
			if tc.showReady {
				emit(ready)
			}
			want, wantCount := wire.ConvTurnRunning, 0
			if tc.stop && tc.showReady {
				want, wantCount = wire.ConvTurnInterrupted, 1
			}
			if current, state := ps.convProj.CurrentTurn(); current != id || state != want {
				t.Fatalf("STOP 后轮次=%s/%s，想要 %s/%s", current, state, id, want)
			}
			if !sup.awaitPendingTUIOutcomes(ps.sessionID) {
				t.Fatal("轮末上报未完成")
			}
			dones, upserts := 0, 0
			for len(frames) > 0 {
				frame := <-frames
				switch frame.Type {
				case wire.TypeTurnDone:
					var done wire.TurnDone
					if err := frame.Decode(&done); err != nil || done.SessionID != ps.sessionID || done.Code != "cancelled" {
						t.Fatalf("轮末应为 cancelled：%+v err=%v", done, err)
					}
					dones++
				case wire.TypeConvEvent:
					var event wire.ConvDelta
					if err := frame.Decode(&event); err != nil {
						t.Fatal(err)
					}
					if event.Op == wire.ConvOpUpsert && event.Item != nil && event.Item.ID == id &&
						event.Item.Kind == wire.ConvKindTurn && event.Item.State == wire.ConvTurnInterrupted {
						upserts++
					}
				}
			}
			sup.mu.Lock()
			dedupe := sup.turnDoneSeen[ps.sessionID]
			stable := dedupe != nil && len(dedupe.stableOrder) == 1 && dedupe.stableOrder[0] == "claude-interrupt:"+prompt.UUID
			sup.mu.Unlock()
			if dones != wantCount || upserts != wantCount || stable != (wantCount == 1) {
				t.Fatalf("想要 %d 条收束帧和稳定轮末键，得到 done=%d upsert=%d stable=%t", wantCount, dones, upserts, stable)
			}
		})
	}
}

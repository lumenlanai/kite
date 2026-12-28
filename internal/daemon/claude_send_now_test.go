package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

type claudeSendNowBackend struct {
	promptWriteRecorder
	mu                sync.Mutex
	ps                *ptySession
	box, queuedScreen string
	queued            bool
	sendNow           int
	prematureChord    bool
	esc               int
	prematureEsc      bool
}

func (b *claudeSendNowBackend) render() {
	screen := "● Working on the current long turn\n\n" + strings.Repeat("─", 90) + "\n❯ " + b.box + "\n" + strings.Repeat("─", 90) + "\n  ⏵⏵ auto mode on (shift+tab to cycle)"
	if b.queued {
		screen = b.queuedScreen
	}
	screen = strings.ReplaceAll(screen, "Press up to edit queued messages", "\x1b[2mPress up to edit queued messages\x1b[0m")
	b.ps.emuMu.Lock()
	_, _ = b.ps.emu.Write([]byte("\x1b[?1049h\x1b[2J\x1b[3J\x1b[H\x1b[?2004h" + strings.ReplaceAll(screen, "\n", "\r\n")))
	b.ps.emuMu.Unlock()
	select {
	case b.ps.outputTick <- struct{}{}:
	default:
	}
}

func (b *claudeSendNowBackend) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, _ = b.promptWriteRecorder.Write(data)
	switch string(data) {
	case "\r":
		b.box = ""
		b.queued = true
	case "\x18\x13":
		b.prematureChord = !b.queued
		b.sendNow++
		b.queued = false
	case "\x1b":
		b.esc++
		b.prematureEsc = b.prematureEsc || !b.queued
	default:
		b.box += strings.TrimSuffix(strings.TrimPrefix(string(data), bracketedPasteStart), bracketedPasteEnd)
	}
	b.render()
	return len(data), nil
}

func TestClaudeInterjectSendNowRequiresNativeHint(t *testing.T) {
	t.Run("hook inbox claim and ordinary fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		receipts := make(chan wire.TermDelivered, 8) // 只收「dropped」这一条的回执
		sup := NewProcSupervisor(ctx, &Config{}, func(f wire.Frame) {
			var r wire.TermDelivered
			if f.Type == wire.TypeTermDelivered && f.Decode(&r) == nil && r.DeliveryID == "dropped" {
				receipts <- r
			}
		}, nil, zap.NewNop())
		sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
		const sid = "s-hook-inbox"
		const hookToken = "loopback-test-token"
		rec := &promptWriteRecorder{}
		ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", rec, 100, 35)
		t.Cleanup(func() { closeFixtureEmulator(ps) })
		ps.hookInterject = true
		ps.memberWorking.Store(true)
		ps.convPairing = convproj.NewPairing()
		ps.convProj = convproj.New(convproj.Options{SessionID: sid, Vendor: convproj.VendorClaude, Version: "2.1.318", Epoch: "hook-inbox", Pairing: ps.convPairing})
		ps.pairer = convPairer{s: ps}
		sup.sessions[sid] = ps
		sup.sessMeta[sid] = sessionMeta{agent: "claude-code", vendor: "claude-code", completionToken: hookToken}
		deliver := func(id, body, source string) {
			t.Helper()
			result := sup.deliverOnce(wire.TermDeliver{
				SessionID: sid, DeliveryID: id, Text: body, Source: source, Join: true, NativeQueue: true, WhenBusy: "interject",
			})
			if result.Outcome != wire.DeliverWaiting || result.Reason != interjectPendingStage {
				t.Fatalf("hook delivery did not reach the inbox: %+v", result)
			}
		}
		deliver("first", "first body", "mcp")
		deliver("second", "second body", "web")
		if n := ps.convPairing.Pending(); n != 0 {
			t.Fatalf("interjections entered ordinary pairing: %d", n)
		}
		var added string
		sup.claimInterjects(sid, hookToken, func(body string) bool {
			added = body
			return false
		})
		if added != "[kite-interject:first]\nfirst body\n[kite-interject:second]\nsecond body" {
			t.Fatalf("hook did not receive both messages in order: %q", added)
		}
		sup.claimInterjects(sid, hookToken, func(body string) bool { return body == added })
		record, err := json.Marshal(map[string]any{
			"type": "attachment", "uuid": "hook-context",
			"attachment": map[string]any{"type": "hook_additional_context", "hookEvent": "PostToolUse", "content": []string{added}},
		})
		if err != nil {
			t.Fatal(err)
		}
		ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: record, End: int64(len(record)) + 1}}, time.Now().UnixMilli())
		wantSenders := map[string]wire.ConvSender{
			"first": {Kind: wire.ConvSenderSession}, "second": {Kind: wire.ConvSenderUser},
		}
		for _, item := range ps.convProj.Snapshot(wire.ConvSnapshotRequest{}).Items {
			if want, ok := wantSenders[item.DeliveryID]; ok {
				if item.Sender == nil || *item.Sender != want {
					t.Fatalf("delivery %s sender = %+v, want %+v", item.DeliveryID, item.Sender, want)
				}
				delete(wantSenders, item.DeliveryID)
			}
		}
		if len(wantSenders) != 0 {
			t.Fatalf("missing interjection senders: %+v", wantSenders)
		}
		ledger, err := loadDeliveryLedger(sup.deliveryDir(sid))
		if err != nil || len(ledger.Entries) != 2 {
			t.Fatalf("could not reload delivered interjections: %+v, %v", ledger, err)
		}
		for _, entry := range ledger.Entries {
			if entry.Outcome != wire.DeliverDelivered || entry.Via != "hook" {
				t.Fatalf("hook did not settle the delivery: %+v", entry)
			}
		}
		var fallback []wire.TermDeliver
		sup.interjectFallback = func(cmd wire.TermDeliver) { fallback = append(fallback, cmd) }
		deliver("notice:unclaimed", "notice body", memberNoticeSource)
		deliver("ordinary", "original message", "web")
		sup.settlePendingInterjects(ps, false, "")
		sup.settlePendingInterjects(ps, false, "")
		if len(fallback) != 1 || fallback[0].Text != "original message" || fallback[0].Join || fallback[0].NativeQueue {
			t.Fatalf("Stop must requeue the original message once: %+v", fallback)
		}
		// 退回时放弃的代际记进账本（I10）、仍发 waiting_turn 中间回执（I4）；带着放弃的代际再送回 ready、终端不写。
		drop := wire.TermDeliver{SessionID: sid, DeliveryID: "dropped", Text: "dropped body", Join: true, NativeQueue: true, WhenBusy: "interject", Generation: "g-old"}
		sup.deliverOnce(drop)
		sup.settlePendingInterjects(ps, false, "")
		ledger, _ = loadDeliveryLedger(sup.deliveryDir(sid))
		if _, e := ledger.entry("dropped"); e == nil || e.Stage != "waiting" || e.Generation != "" || e.DroppedGeneration != "g-old" {
			t.Fatalf("returned interjection did not remember its dropped generation: %+v", e)
		}
		if len(receipts) != 1 {
			t.Fatalf("return must send exactly one intermediate receipt, got %d", len(receipts))
		}
		if r := <-receipts; r.Outcome != wire.DeliverWaiting || r.Reason != wire.WaitTurn || r.Generation != "" {
			t.Fatalf("intermediate receipt must be waiting_turn without generation: %+v", r)
		}
		drop.Join, drop.NativeQueue = false, false
		if r := sup.deliverOnce(drop); r.Outcome != wire.DeliverReady || len(rec.writes) != 0 {
			t.Fatalf("dropped generation must answer ready without writing: %+v writes=%d", r, len(rec.writes))
		}
	})
	transcript, err := os.ReadFile("testdata/claude_delivery/2.1.352/slash-mcp/transcript.jsonl")
	idle, idleErr := os.ReadFile("testdata/claude_delivery/2.1.332/slash-cost/00-startup.raw")
	if err != nil || idleErr != nil {
		t.Fatal(err, idleErr)
	}
	for _, scenario := range []string{"local", "prompt before local", "hook without prompt ID", "custom echo", "compact", "short write", "buffered", "append retry", "rejected", "legacy relay", "confirmation wins commitment"} {
		t.Run("enter/"+scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sup := NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
			sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
			be := &termReplayBackend{}
			var backend ptyBackend = be
			if scenario == "short write" {
				backend = &recordingPTYBackend{}
			}
			const sid, run, gen = "s-local-command", "run-local-command", "g-local-command"
			ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", backend, 100, 30)
			be.ps = ps
			t.Cleanup(func() { closeFixtureEmulator(ps) })
			ps.configureConv("claude-code", "2.1.352")
			ps.hookInterject = true
			be.feed(idle)
			sup.sessions[sid] = ps
			sup.sessMeta[sid] = sessionMeta{agent: "claude-code", vendor: "claude-code", lifecycleRunID: run, completionToken: "fixture-hook"}
			link := &RelayLink{sup: sup, ctx: ctx, log: zap.NewNop(), send: make(chan linkItem, 32)}
			link.waitToolCap.Store(true)
			link.noAgentTurnCap.Store(scenario != "legacy relay")
			outcomes := make(chan wire.TurnDone, 4)
			firstAppend, releaseAppend := make(chan struct{}), make(chan struct{})
			var appends, shellReports atomic.Int32
			sup.emitCritical = func(f wire.Frame) bool {
				if f.Type == wire.TypeTurnStarted {
					link.send <- linkItem{Frame: f}
				}
				var outcome wire.TurnDone
				if f.Type == wire.TypeTurnDone && f.Decode(&outcome) == nil {
					if appends.Add(1) == 1 && scenario == "append retry" {
						close(firstAppend)
						select {
						case <-releaseAppend:
						case <-ctx.Done():
						}
						return false
					}
					outcomes <- outcome
				}
				return true
			}
			arb := sup.sessionTurnArbiter(sid, "claude-code")
			if err := arb.Begin(run, "g-previous"); err != nil {
				t.Fatal(err)
			}
			arb.mu.Lock()
			arb.backgroundLive = true
			arb.onShells = func(int, string, string) { shellReports.Add(1) }
			arb.mu.Unlock()
			if scenario == "buffered" && !ps.inputLock.acquire() {
				t.Fatal("could not hold input lock")
			}
			frame, _ := wire.NewFrame(wire.TypeTermInput, wire.TermInput{SessionID: sid, RequestID: "enter", Generation: gen, DataB64: "DQ=="})
			sup.emit = func(f wire.Frame) { link.send <- linkItem{Frame: f} }
			link.dispatch(frame)
			awaitFrame := func(accept func(wire.Frame) bool) {
				t.Helper()
				timeout := time.After(3 * time.Second)
				for {
					select {
					case f := <-link.send:
						if accept(f.Frame) {
							return
						}
					case <-timeout:
						t.Fatal("terminal/delivery frame did not arrive")
					}
				}
			}
			awaitFrame(func(f wire.Frame) bool {
				var reply wire.TermInputResult
				if f.Type != wire.TypeTermInputResult || f.Decode(&reply) != nil || reply.RequestID != "enter" {
					return false
				}
				if (scenario == "short write") != (reply.Result == "failed") {
					t.Fatalf("Enter receipt: %+v", reply)
				}
				return true
			})
			inputSettled := make(chan struct{})
			sup.promptOrder.submit(sid, false, func() { close(inputSettled) })
			<-inputSettled

			feed := func(at time.Time, rows ...[]byte) {
				t.Helper()
				var lines []convproj.Line
				for _, row := range rows {
					var record map[string]any
					if err := json.Unmarshal(row, &record); err != nil {
						t.Fatal(err)
					}
					record["timestamp"] = at.Format(time.RFC3339Nano)
					data, _ := json.Marshal(record)
					lines = append(lines, convproj.Line{Data: data})
				}
				ps.convProj.FeedBatchNoDefer(lines, time.Now().UnixMilli())
			}
			rows := bytes.Split(bytes.TrimSpace(transcript), []byte("\n"))
			time.Sleep(2 * time.Millisecond) // Ensure the transcript time follows the initial arbiter watermark.
			at := time.Now().UTC()
			injected := make(chan struct{})
			prompt := []byte(`{"type":"user","uuid":"fresh-user","promptId":"fresh-prompt","message":{"role":"user","content":"a real prompt"}}`)
			switch scenario {
			case "prompt before local":
				rows = append([][]byte{prompt}, rows...)
			case "hook without prompt ID":
				sup.reportTUIOutcome(sid, "claude-code", tuiCompletionRecord{Outcome: "prompt-submit", ObservedAtMs: at.UnixMilli()})
			case "custom echo":
				rows = [][]byte{[]byte(`{"type":"user","uuid":"custom-echo","message":{"role":"user","content":"<command-name>/fixture-skill</command-name>"}}`),
					[]byte(`{"type":"user","uuid":"custom-body","isMeta":true,"message":{"role":"user","content":"expanded command"}}`)}
			case "compact":
				sup.reportTUIOutcome(sid, "claude-code", tuiCompletionRecord{Outcome: "compacting", ObservedAtMs: at.UnixMilli()})
				rows = [][]byte{[]byte(`{"type":"user","uuid":"compact-summary","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`)}
			case "rejected":
				arb.DropEnterTurn(gen)
			case "confirmation wins commitment":
				// A confirmation landing after the committer's projection check still wins under the arbiter lock.
				ps.enterTurn.beforeCommit = func() {
					sup.confirmEnterTurn(sid)
					close(injected)
				}
			}

			fallback := make(chan wire.TermDeliver, 3)
			if scenario == "local" {
				sup.interjectFallback = func(cmd wire.TermDeliver) { fallback <- cmd }
				cmd := wire.TermDeliver{SessionID: sid, DeliveryID: "pending-local", Text: "主持发来的一条消息", Source: "web", Join: true, NativeQueue: true, WhenBusy: "interject", Generation: gen}
				link.termDeliveries.enqueue(link, cmd)
				awaitFrame(func(f wire.Frame) bool {
					var r wire.TermDelivered
					return f.Type == wire.TypeTermDelivered && f.Decode(&r) == nil && r.DeliveryID == cmd.DeliveryID && r.Reason == wire.WaitTool
				})
				cmd.DeliveryID, cmd.Generation, cmd.Text = "other-generation", "g-other", "other body"
				if result := sup.deliverOnce(cmd); result.Reason != interjectPendingStage {
					t.Fatalf("second inbox entry: %+v", result)
				}
			}
			feed(at, rows...)
			if scenario == "append retry" {
				select {
				case <-firstAppend:
				case <-time.After(3 * time.Second):
					t.Fatal("the first append was not attempted")
				}
				cmd := wire.TermDeliver{SessionID: sid, DeliveryID: "during-append", Text: "another message", Join: true, NativeQueue: true, WhenBusy: "interject", Generation: gen}
				link.termDeliveries.enqueue(link, cmd)
				awaitFrame(func(f wire.Frame) bool {
					var receipt wire.TermDelivered
					return f.Type == wire.TypeTermDelivered && f.Decode(&receipt) == nil && receipt.DeliveryID == cmd.DeliveryID && receipt.Reason == wire.WaitTool
				})
				close(releaseAppend)
			}
			if scenario != "local" && scenario != "append retry" {
				select {
				case outcome := <-outcomes:
					t.Fatalf("unexpected no-agent outcome: %+v", outcome)
				case <-time.After(250 * time.Millisecond):
				}
				if appends.Load() != 0 {
					t.Fatalf("rejected or unconfirmed input attempted a terminal append: %d", appends.Load())
				}
				if scenario == "confirmation wins commitment" {
					select {
					case <-injected:
					default:
						t.Fatal("the committer never reached the commit after its projection check")
					}
				}
				return
			}
			select {
			case outcome := <-outcomes:
				if outcome.Code != wire.TurnDoneCodeNoAgentTurn || outcome.Generation != gen {
					t.Fatalf("wrong Enter outcome: %+v", outcome)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("local command did not close the Enter boundary")
			}
			if scenario == "append retry" && appends.Load() != 2 {
				t.Fatalf("expected one retry, got %d appends", appends.Load())
			}
			arb.mu.Lock()
			keptBackground, lastTerminal := arb.backgroundLive, arb.lastTerminalAt
			arb.mu.Unlock()
			if !keptBackground || shellReports.Load() != 0 || lastTerminal >= at.UnixMilli() {
				t.Fatal("local command changed the prior background or native opening watermark")
			}
			if scenario == "local" {
				var retry wire.TermDeliver
				select {
				case retry = <-fallback:
					if retry.DeliveryID != "pending-local" || retry.Join || retry.Generation != "" || ps.memberWorking.Load() {
						t.Fatalf("pending message not returned to ordinary delivery: %+v", retry)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("pending delivery remained waiting_tool")
				}
				sup.claimInterjects(sid, "fixture-hook", func(body string) bool {
					if !strings.Contains(body, "other body") || strings.Contains(body, "pending-local") {
						t.Fatalf("wrong generation survived: %s", body)
					}
					return true
				})
				if len(fallback) != 0 {
					t.Fatal("fallback emitted twice")
				}
				// Replay the composer text with the ordinary-delivery PTY writer; the /mcp screen is not archived.
				paintBox := func(text string) {
					line := strings.Repeat("─", 90)
					// A real composer always has rows above it; the first screen row is never its top rule.
					be.feed([]byte("\x1b[?2004h\x1b[2J\x1b[H\r\n" + line + "\r\n❯ " + text + "\r\n" + line + "\r\n  ⏵⏵ auto mode on (shift+tab to cycle)"))
				}
				paintBox("")
				be.mu.Lock()
				be.afterWrite = func(data []byte) {
					text := strings.TrimSuffix(strings.TrimPrefix(string(data), bracketedPasteStart), bracketedPasteEnd)
					switch text {
					case "\r":
						paintBox("")
					case retry.Text:
						paintBox(text)
					}
				}
				be.mu.Unlock()
				retry.Generation = "g-rebased"
				link.termDeliveries.enqueue(link, retry)
				awaitFrame(func(f wire.Frame) bool {
					var receipt wire.TermDelivered
					return f.Type == wire.TypeTermDelivered && f.Decode(&receipt) == nil && receipt.DeliveryID == retry.DeliveryID && receipt.Outcome == wire.DeliverWritten
				})
				if writes := writesOf(&be.promptWriteRecorder, "\r"); len(writes) != 2 {
					t.Fatalf("expected one local and one ordinary submit, got %d", len(writes))
				}
				return
			}
			feed(at, prompt)
			awaitFrame(func(f wire.Frame) bool {
				var started wire.TurnStarted
				return f.Type == wire.TypeTurnStarted && f.Decode(&started) == nil && strings.HasPrefix(started.Generation, wire.DaemonGenerationPrefix)
			})
		})
	}

	fixture, err := os.ReadFile("testdata/claude-2.1.318-send-now.txt")
	if err != nil {
		t.Fatal(err)
	}
	const text = "Reply exactly x1-immediate-0. Do not use tools."
	for _, tc := range []struct {
		name, hint, when string
		wantKeys         int
		reason           string
		foreign          bool
	}{
		{"native literal", "ctrl+x ctrl+s", "interject", 0, "native_queued", false},
		{"native symbolic", "⌃X ⌃S", "interject", 0, "native_queued", false},
		{"native caret", "^X ^S", "interject", 0, "native_queued", false},
		{"missing hint", "", "interject", 0, "native_queued", false},
		{"default queue", "ctrl+x ctrl+s", "queue", 0, "native_queued", false},
		{"different queued body", "ctrl+x ctrl+s", "interject", 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			sup := NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
			sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
			screen := strings.ReplaceAll(string(fixture), "ctrl+x ctrl+s", tc.hint)
			if tc.hint == "" {
				screen = "● ctrl+x ctrl+s to send now (printed transcript text)\n" + strings.ReplaceAll(screen, "to send now", "")
			}
			if tc.foreign {
				screen = strings.ReplaceAll(screen, text, "a different queued message")
			}
			be := &claudeSendNowBackend{queuedScreen: screen}
			ps := newPTYSession(sup, "s-claude-send-now", ttySpecFor("claude-code"), "", be, 150, 35)
			be.ps = ps
			ps.convVendor = "claude-code"
			be.render()
			ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Version: "2.1.318", Epoch: "send-now-epoch"})
			line, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": "busy-assistant", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"id": "native-busy", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Still working"}}}})
			ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: line, Off: 0, End: int64(len(line)) + 1}}, time.Now().UnixMilli())
			sup.sessions[ps.sessionID] = ps
			sup.sessMeta[ps.sessionID] = sessionMeta{agent: "claude-code", vendor: "claude-code"}
			t.Cleanup(func() {
				cancel()
				deadline := time.Now().Add(2 * time.Second)
				for ps.pairs.get("send-now-regression") != nil {
					if time.Now().After(deadline) {
						t.Error("send-now pair observer outlived fixture cleanup")
						break
					}
					time.Sleep(time.Millisecond)
				}
				closeFixtureEmulator(ps)
			})
			if tc.name == "native literal" { // 钩子退回后 relay 重发：放弃的代际不写，新代际写入后回执代际 = 新代际（B1、I10）
				seed := deliveryEntry{ID: "send-now-regression", Hash: deliveryHashOf(wire.TermDeliver{Text: text}), Text: text, Stage: "waiting", DroppedGeneration: "old-generation", AcceptedAt: time.Now()}
				if err := saveDeliveryLedger(sup.deliveryDir(ps.sessionID), deliveryLedger{SessionID: ps.sessionID, Entries: []deliveryEntry{seed}}); err != nil {
					t.Fatal(err)
				}
				stale := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "send-now-regression", Text: text, Generation: "old-generation", Source: "mcp", WhenBusy: tc.when, NativeQueue: true})
				if stale.Outcome != wire.DeliverReady || len(be.writes) != 0 {
					t.Fatalf("dropped generation was written: %+v writes=%d", stale, len(be.writes))
				}
			}
			result := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "send-now-regression", Text: text, Generation: "busy-generation", Source: "mcp", WhenBusy: tc.when, NativeQueue: true})
			be.mu.Lock()
			keys, premature := be.sendNow, be.prematureChord
			be.mu.Unlock()
			if result.Outcome != wire.DeliverWritten || keys != tc.wantKeys || premature || tc.reason != "" && result.Reason != tc.reason {
				t.Fatalf("native send-now result=%+v chords=%d premature=%t want=%d/%s screen=%q", result, keys, premature, tc.wantKeys, tc.reason, ps.renderEmuPlaintext())
			}
			if tc.name == "native literal" && result.Generation != "busy-generation" {
				t.Fatalf("reused ledger entry must report the generation it wrote with: %+v", result)
			}
		})
	}
}

func TestClaudeForceQueuedSendNowAfterHookInbox(t *testing.T) {
	fixture, err := os.ReadFile("testdata/claude-2.1.346-queued-80x24.txt")
	if err != nil {
		t.Fatal(err)
	}
	const sid, body = "s-claude-force", "Reply with the single word QUEUEDA1."
	receipts := make(chan wire.TermInputResult, 4)
	sup := NewProcSupervisor(t.Context(), &Config{}, func(frame wire.Frame) {
		var res wire.TermInputResult
		if frame.Type == wire.TypeTermInputResult && frame.Decode(&res) == nil {
			receipts <- res
		}
	}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	be := &claudeSendNowBackend{queuedScreen: string(fixture)}
	ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", be, 100, 35)
	t.Cleanup(func() { closeFixtureEmulator(ps) })
	be.ps, ps.hookInterject = ps, true
	ps.memberWorking.Store(true)
	ps.convPairing = convproj.NewPairing()
	ps.pairer = convPairer{s: ps}
	sup.sessions[sid] = ps
	sup.sessMeta[sid] = sessionMeta{agent: "claude-code", vendor: "claude-code"}
	ps.onConvTurn(wire.ConvTurn{SessionID: sid, TurnID: "turn-1", State: wire.ConvTurnRunning})
	be.render()
	cmd := wire.TermDeliver{SessionID: sid, DeliveryID: "force-hook", Text: body, Generation: "g1", Join: true, NativeQueue: true, WhenBusy: "interject"}
	if res := sup.deliverOnce(cmd); res.Outcome != wire.DeliverWaiting || res.Reason != interjectPendingStage {
		t.Fatalf("hook delivery did not reach the inbox: %+v", res)
	}
	force := func(id, result, reason string) {
		t.Helper()
		sup.WriteTermInput(wire.TermInput{SessionID: sid, DataB64: "Gw==", Intent: wire.TermInputIntentForceQueued, RequestID: id}, []byte{0x1b})
		select {
		case got := <-receipts:
			if got.RequestID != id || got.Result != result || got.Reason != reason {
				t.Fatalf("force receipt = %+v, want %s %s/%s", got, id, result, reason)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no force receipt for %s", id)
		}
	}
	force("r1", "written", "")
	if w := be.writes; len(w) != 3 || strings.TrimSuffix(strings.TrimPrefix(w[0].data, bracketedPasteStart), bracketedPasteEnd) != body || w[1].data != "\r" || w[2].data != wire.ClaudeSendNowKeys ||
		be.sendNow != 1 || be.prematureChord || be.esc != 0 {
		t.Fatalf("expected body, Enter, send-now chord after queueing, got %+v (premature chord=%t)", w, be.prematureChord)
	}
	ledger, err := loadDeliveryLedger(sup.deliveryDir(sid))
	if err != nil {
		t.Fatal(err)
	}
	if _, e := ledger.entry(cmd.DeliveryID); e == nil || e.Outcome != wire.DeliverWritten || e.Reason != "native_queued" || e.Generation != "g1" || len(ps.interjectInbox) != 0 {
		t.Fatalf("expected native_queued with g1 and an empty hook inbox, ledger=%+v inbox=%+v", e, ps.interjectInbox)
	}
	be.queued = true // Claude 仍在同一轮，排队区又有消息。
	be.render()
	force("r2", "written", "")
	if be.sendNow != 2 || be.esc != 0 || len(be.writes) != 4 {
		t.Fatalf("a second force in the same turn must write another send-now chord: %+v", be.writes)
	}
	const draft = "fixture-private-draft-value-9253"
	rule := strings.Repeat("─", 80)
	be.queuedScreen = strings.Replace(string(fixture), rule+"\n❯\u00a0Press up to edit queued messages", "ctrl+x ctrl+s to send now\n"+rule+"\n❯ "+draft, 1)
	be.queued = true
	be.render()
	force("draft", "failed", wire.WaitDraft)
	if len(be.writes) != 4 {
		t.Fatalf("force with a draft wrote extra input: %d writes", len(be.writes))
	}
	installSecretTestGuard(t, sid, draft) // 输入框守卫无法确认含受保护内容的草稿。
	force("unknown-box", "failed", wire.WaitTerminal)
	if len(be.writes) != 4 {
		t.Fatalf("force with an unrecognized input box wrote extra input: %d writes", len(be.writes))
	}
	ps.onConvTurn(wire.ConvTurn{SessionID: sid, TurnID: "turn-1", State: wire.ConvTurnDone})
	be.queued = false
	be.render()
	force("r3", "failed", "nothing_queued")
	if len(be.writes) != 4 {
		t.Fatalf("force with an empty queue wrote extra input: %+v", be.writes)
	}
}

// 钩子待取的重投（Join=false）：只回一张等待回执、队列项当场清掉，不空转（I3）；原因只在 relay 声明能力位时才是 waiting_tool。
func TestHookHeldResendLeavesTheQueue(t *testing.T) {
	for _, capOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("waitToolCap=%t", capOn), func(t *testing.T) {
			sup := NewProcSupervisor(t.Context(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
			sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
			const sid = "s-resend"
			ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", &promptWriteRecorder{}, 100, 35)
			t.Cleanup(func() { closeFixtureEmulator(ps) })
			ps.hookInterject = true
			ps.memberWorking.Store(true)
			sup.sessions[sid], sup.sessMeta[sid] = ps, sessionMeta{agent: "claude-code", vendor: "claude-code"}
			cmd := wire.TermDeliver{SessionID: sid, DeliveryID: "held", Text: "held body", Join: true, NativeQueue: true, WhenBusy: "interject", Generation: "g1"}
			if r := sup.deliverOnce(cmd); r.Reason != interjectPendingStage {
				t.Fatalf("hook delivery did not reach the inbox: %+v", r)
			}
			link := &RelayLink{ctx: t.Context(), sup: sup, log: zap.NewNop(), send: make(chan linkItem, 16)}
			link.waitToolCap.Store(capOn)
			queue := &termDeliveryQueue{}
			cmd.Join = false // relay 重投普通用户消息时不带 Join
			queue.enqueue(link, cmd)
			want := map[bool]string{true: wire.WaitTool, false: ""}[capOn]
			select {
			case f := <-link.send:
				var got wire.TermDelivered
				if f.Decode(&got) != nil || got.Outcome != wire.DeliverWaiting || got.Reason != want || got.Via != "hook" {
					t.Fatalf("resend receipt = %+v, want waiting/%q via hook", got, want)
				}
			case <-time.After(time.Second):
				t.Fatal("no waiting receipt for the hook-held resend")
			}
			left := 1
			for deadline := time.Now().Add(time.Second); left > 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				queue.mu.Lock()
				left = len(queue.lanes[sid])
				queue.mu.Unlock()
			}
			if left != 0 || len(link.send) != 0 {
				t.Fatalf("hook-held resend must leave the queue after exactly one receipt: left=%d extra=%d", left, len(link.send))
			}
		})
	}
}

type unclaimedRig struct {
	sup           *ProcSupervisor
	ps            *ptySession
	be            *termReplayBackend
	dispatch      func(wire.Type, any)
	await         func(func(wire.Frame) bool)
	noticeReceipt func(wire.MemberNotice, string)
	echo          func(...string)
}

// 成员提醒没被当前轮取走：不进用户消息队列，云端重送（换没换编号都一样）只写一次，之后的用户消息照常送进终端。
func TestUnclaimedMemberNoticeDoesNotBlockUserMessages(t *testing.T) {
	idle, err := os.ReadFile("testdata/claude_delivery/2.1.332/slash-cost/00-startup.raw")
	if err != nil {
		t.Fatal(err)
	}
	const sid, notice, message = "s-unclaimed-notice", "member update body", "user message body"
	setup := func(t *testing.T) unclaimedRig {
		t.Helper()
		sup := NewProcSupervisor(t.Context(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
		sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
		be := &termReplayBackend{}
		ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", be, 100, 30)
		be.ps = ps
		t.Cleanup(func() { closeFixtureEmulator(ps) })
		ps.configureConv("claude-code", "2.1.352")
		ps.hookInterject = true
		ps.memberWorking.Store(true)
		be.feed(idle)
		sup.sessions[sid] = ps
		sup.sessMeta[sid] = sessionMeta{agent: "claude-code", vendor: "claude-code", completionToken: "fixture-hook"}
		link := &RelayLink{sup: sup, ctx: t.Context(), log: zap.NewNop(), send: make(chan linkItem, 64)}
		sup.emit = func(f wire.Frame) { link.send <- linkItem{Frame: f} }
		sup.interjectFallback = func(cmd wire.TermDeliver) { link.termDeliveries.fallbackInterjection(link, cmd) }
		dispatch := func(kind wire.Type, payload any) {
			t.Helper()
			frame, err := wire.NewFrame(kind, payload)
			if err != nil {
				t.Fatal(err)
			}
			link.dispatch(frame)
		}
		await := func(accept func(wire.Frame) bool) {
			t.Helper()
			timeout := time.After(5 * time.Second)
			for {
				select {
				case f := <-link.send:
					if accept(f.Frame) {
						return
					}
				case <-timeout:
					t.Fatal("expected receipt did not arrive")
				}
			}
		}
		noticeReceipt := func(cmd wire.MemberNotice, status string) {
			t.Helper()
			dispatch(wire.TypeMemberNotice, cmd)
			await(func(f wire.Frame) bool {
				var r wire.MemberNoticeReceipt
				if f.Type != wire.TypeMemberNoticeReceipt || f.Decode(&r) != nil {
					return false
				}
				if r.NoticeID != cmd.NoticeID || r.Status != status {
					t.Fatalf("notice receipt = %+v, want %s %s", r, cmd.NoticeID, status)
				}
				return true
			})
		}
		// echo 画出空输入框，之后贴进来的 texts 会回显、回车后清空。
		echo := func(texts ...string) {
			paint := func(text string) {
				line := strings.Repeat("─", 90)
				be.feed([]byte("\x1b[?2004h\x1b[2J\x1b[H\r\n" + line + "\r\n❯ " + text + "\r\n" + line + "\r\n  ⏵⏵ auto mode on (shift+tab to cycle)"))
			}
			paint("")
			be.mu.Lock()
			defer be.mu.Unlock()
			be.afterWrite = func(data []byte) {
				text := strings.TrimSuffix(strings.TrimPrefix(string(data), bracketedPasteStart), bracketedPasteEnd)
				if text == "\r" {
					paint("")
				} else if slices.Contains(texts, text) {
					paint(text)
				}
			}
		}
		return unclaimedRig{sup: sup, ps: ps, be: be, dispatch: dispatch, await: await, noticeReceipt: noticeReceipt, echo: echo}
	}
	for name, tc := range map[string]struct{ resendID, resendText string }{
		"new batch ID":         {"notice:host:1:2", "member update body"},
		"same ID":              {"notice:host:1", "member update body"},
		"same ID, new wording": {"notice:host:1", "member update body, 1 of 2 done"},
	} {
		t.Run(name, func(t *testing.T) {
			r := setup(t)
			sup, ps, be, dispatch, await, noticeReceipt := r.sup, r.ps, r.be, r.dispatch, r.await, r.noticeReceipt
			noticeReceipt(wire.MemberNotice{SessionID: sid, NoticeID: "notice:host:1", Text: notice, Generation: "g1", Join: true, NativeQueue: true}, "busy")
			sup.settlePendingInterjects(ps, false, "")
			ps.memberWorking.Store(false)
			sup.claimInterjects(sid, "fixture-hook", func(body string) bool {
				if body != "" {
					t.Fatalf("settled notice was still handed to the hook: %q", body)
				}
				return true
			})

			r.echo(tc.resendText, message)
			resend := wire.MemberNotice{SessionID: sid, NoticeID: tc.resendID, Text: tc.resendText, Generation: "g2"}
			noticeReceipt(resend, "injected")
			noticeReceipt(resend, "injected")

			user := wire.TermDeliver{SessionID: sid, DeliveryID: "user-message", Text: message, Source: "web"}
			receipt := func(outcome string) {
				t.Helper()
				await(func(f wire.Frame) bool {
					var r wire.TermDelivered
					return f.Type == wire.TypeTermDelivered && f.Decode(&r) == nil && r.DeliveryID == user.DeliveryID && r.Outcome == outcome
				})
			}
			dispatch(wire.TypeTermDeliver, user)
			receipt(wire.DeliverReady)
			user.Generation = "g3"
			dispatch(wire.TypeTermDeliver, user)
			receipt(wire.DeliverWritten)
			for _, body := range []string{tc.resendText, message} {
				if n := len(writesOf(&be.promptWriteRecorder, bracketedPasteStart+body+bracketedPasteEnd)); n != 1 {
					t.Fatalf("%q written %d times, want once", body, n)
				}
			}
		})
	}

	// 换批次时，上一批还在等钩子、或账本被旧提醒占满：每条事件只交一次，用户消息照常写进去。
	t.Run("older batch still waiting", func(t *testing.T) {
		r := setup(t)
		const second = "second member stopped"
		r.noticeReceipt(wire.MemberNotice{SessionID: sid, NoticeID: "notice:host:1", Text: notice, Generation: "g1", Join: true, NativeQueue: true}, "busy")
		r.noticeReceipt(wire.MemberNotice{SessionID: sid, NoticeID: "notice:host:1:2", Text: notice + "\n" + second, Generation: "g1", Join: true, NativeQueue: true}, "busy")
		var seen string
		r.sup.claimInterjects(sid, "fixture-hook", func(body string) bool { seen = body; return true })
		if strings.Count(seen, notice) != 1 || strings.Count(seen, second) != 1 {
			t.Fatalf("hook got %q, want each event once", seen)
		}
	})
	t.Run("full ledger", func(t *testing.T) {
		r := setup(t)
		now := time.Now()
		// 账本里还有 499 条：498 条已送达的历史，和一条往输入框里写过字的提醒。
		ledger := deliveryLedger{SessionID: sid, Entries: []deliveryEntry{{ID: "notice:host:touched", Source: memberNoticeSource, Stage: "waiting", EchoForm: "older update", AcceptedAt: now}}}
		for i := range deliveryLedgerMaxEntries - 2 {
			ledger.Entries = append(ledger.Entries, deliveryEntry{ID: fmt.Sprintf("old-%d", i), Stage: "entered", Outcome: wire.DeliverDelivered, AcceptedAt: now, TerminalAt: now})
		}
		if err := saveDeliveryLedger(r.sup.deliveryDir(sid), ledger); err != nil {
			t.Fatal(err)
		}
		r.noticeReceipt(wire.MemberNotice{SessionID: sid, NoticeID: "notice:host:1", Text: notice, Generation: "g1", Join: true, NativeQueue: true}, "busy")
		r.sup.settlePendingInterjects(r.ps, false, "")
		r.ps.memberWorking.Store(false)
		r.echo(message)
		user := wire.TermDeliver{SessionID: sid, DeliveryID: "user-message", Text: message, Source: "web"}
		for _, step := range []struct{ generation, want string }{{"", wire.DeliverReady}, {"g2", wire.DeliverWritten}} {
			user.Generation = step.generation
			r.dispatch(wire.TypeTermDeliver, user)
			r.await(func(f wire.Frame) bool {
				var got wire.TermDelivered
				if f.Type != wire.TypeTermDelivered || f.Decode(&got) != nil || got.DeliveryID != user.DeliveryID {
					return false
				}
				if got.Outcome != step.want {
					t.Fatalf("user message = %s/%s, want %s", got.Outcome, got.Reason, step.want)
				}
				return true
			})
		}
		after, err := loadDeliveryLedger(r.sup.deliveryDir(sid))
		if _, e := after.entry("notice:host:touched"); err != nil || e == nil {
			t.Fatalf("a notice with written text was dropped: %v", err)
		}
		if _, e := after.entry("notice:host:1"); e != nil {
			t.Fatalf("an unwritten notice still holds a ledger slot: %+v", e)
		}
	})
	t.Run("full ledger reuses untouched notice", func(t *testing.T) {
		r := setup(t)
		now := time.Now()
		ledger := deliveryLedger{SessionID: sid, Entries: []deliveryEntry{{ID: "notice:host:1", Source: memberNoticeSource, Stage: "waiting", Text: notice, AcceptedAt: now}}}
		for i := range deliveryLedgerMaxEntries - 1 {
			ledger.Entries = append(ledger.Entries, deliveryEntry{ID: fmt.Sprintf("old-%d", i), Stage: "entered", Outcome: wire.DeliverDelivered, AcceptedAt: now, TerminalAt: now})
		}
		if len(ledger.Entries) != deliveryLedgerMaxEntries {
			t.Fatalf("ledger entries = %d, want %d", len(ledger.Entries), deliveryLedgerMaxEntries)
		}
		if err := saveDeliveryLedger(r.sup.deliveryDir(sid), ledger); err != nil {
			t.Fatal(err)
		}
		r.echo(notice)
		r.ps.memberWorking.Store(false)
		r.noticeReceipt(wire.MemberNotice{SessionID: sid, NoticeID: "notice:host:1", Text: notice, Generation: "g2"}, "injected")
		after, err := loadDeliveryLedger(r.sup.deliveryDir(sid))
		if err != nil {
			t.Fatal(err)
		}
		if len(after.Entries) != deliveryLedgerMaxEntries {
			t.Fatalf("ledger entries after reuse = %d, want %d", len(after.Entries), deliveryLedgerMaxEntries)
		}
		if _, e := after.entry("notice:host:1"); e == nil {
			t.Fatal("reused notice entry disappeared")
		} else if e.Stage == "waiting" {
			t.Fatalf("reused notice still waiting: %+v", e)
		}
	})
}

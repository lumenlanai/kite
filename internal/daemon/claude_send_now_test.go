package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		deliver("ordinary", "original message", "")
		sup.settlePendingInterjects(ps, false)
		sup.settlePendingInterjects(ps, false)
		if len(fallback) != 1 || fallback[0].Text != "original message" || fallback[0].Join || fallback[0].NativeQueue {
			t.Fatalf("Stop must requeue the original message once: %+v", fallback)
		}
		// 退回时放弃的代际记进账本（I10）、仍发 waiting_turn 中间回执（I4）；带着放弃的代际再送回 ready、终端不写。
		drop := wire.TermDeliver{SessionID: sid, DeliveryID: "dropped", Text: "dropped body", Join: true, NativeQueue: true, WhenBusy: "interject", Generation: "g-old"}
		sup.deliverOnce(drop)
		sup.settlePendingInterjects(ps, false)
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
			link := &RelayLink{ctx: t.Context(), sup: sup, log: zap.NewNop(), send: make(chan wire.Frame, 16)}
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

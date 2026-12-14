//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func logClaudeDeliveryFailure(t *testing.T, r *realDeliveryRig, receipts []wire.TermDelivered) {
	t.Helper()
	ledger, err := loadDeliveryLedger(r.sup.deliveryDir(r.sid))
	t.Logf("native receipts=%+v ledger=%+v ledgerErr=%v record=%s running=%v screen:\n%s", receipts, ledger.Entries, err, r.ps.convSrcPath.Load(), nativeRigRunning(r), r.screen())
}

// Exercise the native queue and the optional tool-hook delivery path during an active turn.
func TestRealCLIThreeImmediateMessagesDuringClaudeTurn(t *testing.T) {
	requireRealCLI(t)
	if os.Getenv("KITE_REAL_CLI_INTERJECT") == "1" {
		t.Run("tool_hook", func(t *testing.T) { runRealClaudeHookInterjections(t, true) })
		t.Run("turn_end_fallback", func(t *testing.T) { runRealClaudeHookInterjections(t, false) })
		return
	}
	r := realClaudeDeliveryRig(t)
	startNativeBusyTurn(t, r, "x1-warm")
	r.mu.Lock()
	warmID := ""
	for _, turn := range r.turns {
		if turn.State == wire.ConvTurnRunning {
			warmID = turn.TurnID
		}
	}
	r.mu.Unlock()
	if warmID == "" {
		t.Fatal("missing actual native warm turn")
	}
	warmEnd := func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, turn := range r.turns {
			if turn.TurnID == warmID && turn.State == wire.ConvTurnDone {
				if turn.At > 0 {
					return time.UnixMilli(turn.At)
				}
				return time.Now()
			}
		}
		return time.Time{}
	}
	link := &RelayLink{sup: r.sup, ctx: r.sup.ctx, log: zap.NewNop(), send: make(chan wire.Frame, 128)}
	var queue termDeliveryQueue
	started := time.Now()
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("x1-immediate-%d", i)
		queue.enqueue(link, wire.TermDeliver{SessionID: r.sid, DeliveryID: id, Text: "Reply exactly " + id + ". Do not use tools.", Generation: "g-x1-warm", Source: "mcp", WhenBusy: "queue", Join: true, NativeQueue: true})
	}
	queued := map[string]bool{}
	var receipts []wire.TermDelivered
	seen := map[string]bool{}
	observe := func(result wire.TermDelivered) {
		key := result.DeliveryID + ":" + result.Outcome + ":" + result.Reason
		if !seen[key] {
			receipts = append(receipts, result)
			seen[key] = true
		}
		if result.Outcome == wire.DeliverFailed || result.Outcome == wire.DeliverNotConfirmed {
			logClaudeDeliveryFailure(t, r, receipts)
			t.Fatalf("native queue failed: %+v", result)
		}
		if result.Outcome == wire.DeliverWritten && result.Reason == "native_queued" {
			queued[result.DeliveryID] = true
		}
	}
	for len(queued) < 3 && time.Since(started) < 30*time.Second {
		select {
		case frame := <-link.send:
			if frame.Type == wire.TypeTermDelivered {
				var result wire.TermDelivered
				if err := frame.Decode(&result); err != nil {
					t.Fatal(err)
				}
				observe(result)
			}
		case <-time.After(100 * time.Millisecond):
		}
		for i := 0; i < 3; i++ {
			for _, result := range r.results(fmt.Sprintf("x1-immediate-%d", i)) {
				observe(result)
			}
		}
	}
	if len(queued) != 3 {
		logClaudeDeliveryFailure(t, r, receipts)
		t.Fatalf("three default queue sends not native_queued within30s: %v", queued)
	}
	if !warmEnd().IsZero() {
		t.Fatal("long turn ended before all three native queue receipts; busy case did not run")
	}
	t.Logf("three default queue sends native_queued in %s", time.Since(started))
	endWait := time.Now().Add(5 * time.Minute)
	ended := warmEnd()
	for ended.IsZero() && time.Now().Before(endWait) {
		time.Sleep(100 * time.Millisecond)
		ended = warmEnd()
	}
	if ended.IsZero() {
		logClaudeDeliveryFailure(t, r, receipts)
		t.Fatal("original long native turn did not finish")
	}
	deadline := ended.Add(30 * time.Second)
	for {
		complete := true
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("x1-immediate-%d", i)
			count := 0
			for _, result := range r.results(id) {
				if result.Outcome == wire.DeliverDelivered {
					count++
				}
			}
			if count > 1 {
				t.Fatalf("duplicate delivered receipt %s: %d", id, count)
			}
			complete = complete && count == 1
		}
		if complete {
			break
		}
		if !time.Now().Before(deadline) {
			logClaudeDeliveryFailure(t, r, receipts)
			t.Fatal("queued messages not all delivered within30s after native turn completion")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Check native records independently of daemon receipt pairing.
	var userTexts []string
	for _, line := range strings.Split(r.transcriptTail(4<<20), "\n") {
		var event struct {
			Type    string
			Message struct{ Content any }
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "user" {
			continue
		}
		var collect func(any) string
		collect = func(value any) string {
			switch v := value.(type) {
			case string:
				return v
			case []any:
				var b strings.Builder
				for _, child := range v {
					b.WriteString(collect(child))
				}
				return b.String()
			case map[string]any:
				if text, ok := v["text"].(string); ok {
					return text
				}
			}
			return ""
		}
		userTexts = append(userTexts, collect(event.Message.Content))
	}
	native := strings.Join(userTexts, "\n")
	previous := -1
	for i := 0; i < 3; i++ {
		body := fmt.Sprintf("Reply exactly x1-immediate-%d. Do not use tools.", i)
		at := strings.Index(native, body)
		if strings.Count(native, body) != 1 || at <= previous {
			t.Fatalf("native FIFO/count mismatch for %d: position=%d previous=%d count=%d", i, at, previous, strings.Count(native, body))
		}
		previous = at
	}
	t.Log("three native queue entries consumed in order exactly once within30s after the original turn")
}

func runRealClaudeHookInterjections(t *testing.T, useTool bool) {
	t.Helper()
	modelStopRealCLI(t, "claude")
	dir := os.Getenv("KITE_REAL_EVIDENCE_DIR")
	if dir == "" || os.Getenv("ANTHROPIC_API_KEY") != modelStopLocalAPIKey {
		t.Fatal("the hook fixture requires an isolated model endpoint and evidence directory")
	}
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.json"))
	vendor := "claude-code"
	original := agentRows[vendor]
	row := original
	row.tty.hookInterject = true
	agentRows[vendor] = row
	t.Cleanup(func() { agentRows[vendor] = original })
	r := startRealDeliveryRigWith(t, vendor, nil, func(r *realDeliveryRig) {
		modelStopWriteClaudeConfig(t, home, r.ws)
		if err := os.WriteFile(filepath.Join(r.ws, "input.txt"), []byte("isolated hook fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		link := &RelayLink{sup: r.sup, ctx: r.sup.ctx, cfg: r.sup.cfg, log: zap.NewNop(), remote: newRemoteInitiator()}
		endpoint, err := startMCPEndpoint(r.sup.ctx, link, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.sup.SetMCPEndpoint(endpoint.socketPath, r.sup.daemonBin)
		r.sup.SetMCPIdentities(endpoint.identities)
		r.sup.interjectFallback = func(msg wire.TermDeliver) {
			go r.deliverTo(r.sid, msg.DeliveryID, msg.Text, 20*time.Second)
		}
	})
	prompt := "Do not use tools. Reply with FALLBACK_READY."
	count := 1
	if useTool {
		prompt = "Read " + filepath.Join(r.ws, "input.txt") + " twice. Reply with the three messages you received."
		count = 3
	}
	if reply := r.deliver("warmup", prompt, 20*time.Second); reply.Outcome != wire.DeliverWritten {
		t.Fatalf("first message failed: %+v", reply)
	}
	modelStopPollContext(t, t.Context(), 10*time.Second, func() bool { return nativeRigRunning(r) }, func() { t.Log(r.screen()) })
	for i := range count {
		id := fmt.Sprintf("hook-message-%d", i)
		receipt := r.sup.deliverOnce(wire.TermDeliver{
			SessionID: r.sid, DeliveryID: id, Text: "fixture message " + id,
			Generation: "g-warmup", Join: true, WhenBusy: "interject", Source: "mcp",
		})
		if receipt.Reason != interjectPendingStage {
			t.Fatalf("message did not enter the hook inbox: %+v", receipt)
		}
	}
	if box, ok := r.box(); !ok || box != "" {
		t.Fatalf("hook changed the terminal input box: %q", box)
	}
	if err := os.WriteFile(filepath.Join(dir, "release-model"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	wantVia := "pty"
	if useTool {
		wantVia = "hook"
	}
	for i := range count {
		id := fmt.Sprintf("hook-message-%d", i)
		if outcome, ok := r.waitResult(id, wire.DeliverDelivered, 20*time.Second); !ok || outcome.Via != wantVia {
			t.Fatalf("unexpected result for %s: %+v (want %s)\n%s", id, outcome, wantVia, r.screen())
		}
	}
	waitRealIdle(t, r, 20*time.Second)
	if useTool && !strings.Contains(r.screen(), "Acknowledged fixture message") {
		t.Fatalf("the next model step did not receive all interjections\n%s", r.screen())
	}
}

type claudeEscWaitDelegate struct {
	remoteDelegate
	started chan context.Context
	exited  chan error
	called  atomic.Bool
}

func (d *claudeEscWaitDelegate) ActionCall(ctx context.Context, sid, method string, args json.RawMessage) (wire.ActionToolResponse, error) {
	if method != sessiontools.MethodWaitEvents {
		return d.remoteDelegate.ActionCall(ctx, sid, method, args)
	}
	var wait struct {
		Seconds int `json:"wait_seconds"`
	}
	if err := json.Unmarshal(args, &wait); err != nil || wait.Seconds != 120 {
		return wire.ActionToolResponse{}, fmt.Errorf("expected a 120-second wait, got %s", args)
	}
	if !d.called.CompareAndSwap(false, true) {
		return wire.ActionToolResponse{}, errors.New("wait_events already started")
	}
	d.started <- ctx
	timer := time.NewTimer(time.Duration(wait.Seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		d.exited <- ctx.Err()
		return wire.ActionToolResponse{}, ctx.Err()
	case <-timer.C:
		d.exited <- context.DeadlineExceeded
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"events":[],"timedOut":true}`)}, nil
	}
}

// 真机验证 Claude 能消费队列原文，并验证强制送达时阻塞的 MCP 调用转到后台继续。
func TestRealCLIEscWithNativeQueue(t *testing.T) {
	requireRealCLI(t)
	assertOriginal := func(t *testing.T, r *realDeliveryRig, text string) {
		t.Helper()
		transcript := r.transcriptTail(4 << 20)
		count := 0
		for _, original := range nativeUserTexts(r.vendor, []byte(transcript)) {
			if original == text {
				count++
			}
		}
		// Claude can record a mid-turn Send Now as a queued_command attachment.
		for line := range strings.SplitSeq(transcript, "\n") {
			var record struct {
				Type       string `json:"type"`
				Attachment struct {
					Type   string `json:"type"`
					Prompt string `json:"prompt"`
				} `json:"attachment"`
			}
			if json.Unmarshal([]byte(line), &record) == nil && record.Type == "attachment" &&
				record.Attachment.Type == "queued_command" && record.Attachment.Prompt == text {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("Claude original message record count=%d, want 1", count)
		}
	}
	// codex 的强制送达走官方接口（打断 + 下一轮发出），由 codex_proto 的回放用例守住。
	t.Run("claude-code", func(t *testing.T) {
		r := realClaudeDeliveryRig(t)
		startNativeBusyTurn(t, r, "esc-warm")
		cmd := wire.TermDeliver{SessionID: r.sid, DeliveryID: "esc-queued", Text: "Reply exactly X1_ESC_QUEUED_OK. Do not use tools.", Generation: "g-esc-warm", Source: "web", WhenBusy: "interject", Join: true, NativeQueue: true}
		started := time.Now()
		var result wire.TermDelivered
		for {
			result = r.sup.deliverOnce(cmd)
			if result.Outcome != wire.DeliverWaiting || time.Since(started) >= 30*time.Second {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if result.Outcome != wire.DeliverWritten {
			logClaudeDeliveryFailure(t, r, []wire.TermDelivered{result})
			t.Fatalf("排队的那条没写进终端：%+v", result)
		}
		r.mu.Lock()
		before := len(r.turns)
		r.mu.Unlock()
		// 单独验证手动按 ESC 时原生队列的行为。
		esc := time.Now()
		r.sup.WriteTermInput(wire.TermInput{SessionID: r.sid}, []byte{0x1b})
		paired, ok := r.waitPaired(cmd.DeliveryID, 120*time.Second)
		r.mu.Lock()
		after := append([]wire.ConvTurn(nil), r.turns[before:]...)
		r.mu.Unlock()
		for _, b := range after {
			t.Logf("ESC 之后的一轮边界：turn=%s key=%s state=%s", b.TurnID, b.TurnKey, b.State)
		}
		if !ok {
			logClaudeDeliveryFailure(t, r, append([]wire.TermDelivered{result}, r.results(cmd.DeliveryID)...))
			t.Fatalf("ESC 之后 120 秒内排着的那条没被取走（写入回执 %+v）", result)
		}
		t.Logf("写入回执 %s/%s；ESC 后 %s 取走（配对回执 %s/%s）；ESC 之后共 %d 个一轮边界", result.Outcome, result.Reason, time.Since(esc).Round(100*time.Millisecond), paired.Outcome, paired.Reason, len(after))
		assertOriginal(t, r, cmd.Text)
	})
	for _, tc := range []struct {
		name, keys string
		force      bool
	}{
		{"A_force", "\x1b", true},
		{"B_send_now", wire.ClaudeSendNowKeys, false},
		{"C_queue_only", "", false},
	} {
		t.Run("blocked_wait_events/"+tc.name, func(t *testing.T) {
			force := tc.force
			fixture := t.Logf
			if force {
				fixture = t.Fatalf
			}
			const vendor = "claude-code"
			original := agentRows[vendor]
			row := original
			row.tty.hookInterject = true
			agentRows[vendor] = row
			t.Cleanup(func() { agentRows[vendor] = original })
			started, exited := make(chan context.Context, 1), make(chan error, 1)
			replies := make(chan wire.TermInputResult, 1)
			r := startRealDeliveryRigWith(t, vendor, nil, func(r *realDeliveryRig) {
				r.permissionMode = "bypassPermissions"
				delegate := &claudeEscWaitDelegate{remoteDelegate: &RelayLink{sup: r.sup, ctx: r.sup.ctx, cfg: r.sup.cfg, log: zap.NewNop(), remote: newRemoteInitiator()}, started: started, exited: exited}
				endpoint, err := startMCPEndpoint(r.sup.ctx, delegate, nil)
				if err != nil {
					t.Fatal(err)
				}
				r.sup.SetMCPEndpoint(endpoint.socketPath, r.sup.daemonBin)
				r.sup.SetMCPIdentities(endpoint.identities)
				emit := r.sup.emit
				r.sup.emit = func(f wire.Frame) {
					emit(f)
					var res wire.TermInputResult
					if f.Type == wire.TypeTermInputResult && f.Decode(&res) == nil && res.RequestID == "probe-1" {
						replies <- res
					}
				}
			})
			prompt := fmt.Sprintf("Call mcp__%s__%s exactly once with {\"wait_seconds\":120}. Use no other tools.", mcpServerName, sessiontools.WaitEvents)
			if res := r.deliver("esc-wait", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
				fixture("start MCP turn: %+v", res)
				return
			}
			var call context.Context
			select {
			case call = <-started:
			case <-time.After(60 * time.Second):
				fixture("wait_events did not start\n%s", r.screen())
				return
			}
			began := time.Now()
			cmd := wire.TermDeliver{SessionID: r.sid, DeliveryID: "esc-wait-queued", Text: "Reply exactly X1_ESC_WAIT_OK. Do not use tools.", Generation: "g-esc-wait", Source: "web", WhenBusy: "interject", Join: true, NativeQueue: true}
			var res wire.TermDelivered
			if force {
				res = r.sup.deliverOnce(cmd)
			} else {
				res = r.sup.deliverNoHook(cmd)
			}
			nativeQueued := res.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(res.Reason)
			queued := nativeQueued || force && res.Reason == interjectPendingStage
			if !queued || call.Err() != nil {
				fixture("message did not enter the queue during the wait: %+v, wait=%v", res, call.Err())
				return
			}
			var waitEnd error
			within := 120 * time.Second
			switch {
			case force:
				window, cancel := context.WithTimeout(t.Context(), wire.DeliverReceiptWait)
				defer cancel()
				r.sup.WriteTermInput(wire.TermInput{SessionID: r.sid, DataB64: "Gw==", Intent: wire.TermInputIntentForceQueued, RequestID: "probe-1"}, []byte(tc.keys))
				select {
				case receipt := <-replies:
					if receipt.Result != "written" {
						t.Fatalf("force_queued did not write: %+v\n%s", receipt, r.screen())
					}
				case <-window.Done():
					t.Fatalf("missing force_queued receipt\n%s", r.screen())
				}
				deadline, _ := window.Deadline()
				within = time.Until(deadline)
			case tc.keys != "":
				r.sup.WriteTermInput(wire.TermInput{SessionID: r.sid}, []byte(tc.keys))
			}
			watch := r.ps
			if !force {
				within += wire.DeliverReceiptWait
				watch = nil // The controls may remain idle until the MCP wait times out.
			}
			paired := realCLIWait(t, watch, within, 200*time.Millisecond, func() bool {
				matched := slices.ContainsFunc(r.results(cmd.DeliveryID), func(res wire.TermDelivered) bool {
					return res.Outcome == wire.DeliverDelivered && res.Reason != "queued"
				})
				if force && matched && call.Err() != nil {
					t.Fatalf("wait_events ended before the forced message was paired: %v", call.Err())
				}
				return matched
			})
			elapsed := time.Since(began)
			if waitEnd == nil {
				select {
				case waitEnd = <-exited:
				default:
				}
			}
			background := paired && waitEnd == nil && call.Err() == nil
			if !force && waitEnd == nil && within > elapsed {
				select {
				case waitEnd = <-exited:
				case <-time.After(within - elapsed):
				}
			}
			var turn wire.ConvTurn
			r.mu.Lock()
			for _, edge := range r.turns {
				if turn.TurnID == "" || edge.TurnID == turn.TurnID {
					turn = edge
				}
			}
			r.mu.Unlock()
			t.Logf("wait_events_exit=%v (nil=pending) background_or_concurrent=%t; original_paired=%t observed_after=%s; original_turn=%q cancel_observed=%t",
				waitEnd, background, paired, elapsed, turn.State, turn.State == wire.ConvTurnInterrupted)
			if force {
				if !paired {
					logClaudeDeliveryFailure(t, r, r.results(cmd.DeliveryID))
					t.Fatal("the forced message was not paired within the delivery receipt window")
				}
				assertOriginal(t, r, cmd.Text)
			}
		})
	}
}

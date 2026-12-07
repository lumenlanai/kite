//go:build !windows

package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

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

// 强制送达 = 终端排队里有消息时向终端写一个 ESC（用户 2026-11-08 口径）。这条只在排查时手动跑，
// 记下两家真实怎么走：对话记录里报了哪些一轮边界、是「结束再开一轮」还是并在同一轮里、排着的那条多久被取走。
// 云鸢的轮次只跟这里看到的走（不变量 T1–T3），所以这里只记、不预设走法；唯一断言是排着的那条最终被取走。
func TestRealCLIEscWithNativeQueue(t *testing.T) {
	requireRealCLI(t)
	// codex 的强制送达走官方接口（打断 + 下一轮发出），由 codex_proto 的回放用例守住。
	for _, vendor := range []string{"claude-code"} {
		t.Run(vendor, func(t *testing.T) {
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
			// 与网页「强制送达」同一个入口：relay 下发的 term.input，内容只有一个 ESC。
			esc := time.Now()
			in := wire.TermInput{SessionID: r.sid}
			r.sup.WriteTermInput(in, []byte{0x1b})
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
			if vendor == "claude-code" {
				count := 0
				for _, line := range strings.Split(r.transcriptTail(4<<20), "\n") {
					var event struct {
						Type    string
						Message struct{ Content any }
					}
					if json.Unmarshal([]byte(line), &event) != nil || event.Type != "user" {
						continue
					}
					switch v := event.Message.Content.(type) {
					case string:
						if v == cmd.Text {
							count++
						}
					case []any:
						for _, part := range v {
							if item, ok := part.(map[string]any); ok && item["type"] == "text" && item["text"] == cmd.Text {
								count++
							}
						}
					}
				}
				if count != 1 {
					t.Fatalf("Claude user record count=%d, want 1", count)
				}
			}
		})
	}
}

//go:build !windows

package daemon

import (
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func nativeRigRunning(r *realDeliveryRig) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	running := false
	for _, turn := range r.turns {
		switch turn.State {
		case "running":
			running = true
		case "done", "interrupted", "ended":
			running = false
		}
	}
	return running
}

func startNativeBusyTurn(t *testing.T, r *realDeliveryRig, id string) {
	t.Helper()
	result := r.deliver(id, "Without tools, write at least 4000 words explaining prime numbers in detail.", 60*time.Second)
	if result.Outcome != wire.DeliverWritten {
		t.Fatalf("busy start: %+v", result)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if nativeRigRunning(r) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("native busy turn never started")
}

func runNativeInterruptThenSend(t *testing.T, vendor string) {
	t.Helper()
	var r *realDeliveryRig
	if vendor == "codex" {
		r = realCodexDeliveryRig(t)
	} else {
		r = realClaudeDeliveryRig(t)
	}
	startNativeBusyTurn(t, r, "interrupt-warm")
	if err := r.sup.Stop(wire.SessionStop{SessionID: r.sid}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	result := r.deliver("after-interrupt", "Reply exactly INTERRUPT_THEN_SEND_OK. Do not use tools.", 60*time.Second)
	if result.Outcome != wire.DeliverWritten {
		t.Fatalf("post-interrupt submission: %+v", result)
	}
	remaining := 60*time.Second - time.Since(began)
	if _, ok := r.waitPaired("after-interrupt", remaining); !ok {
		ledger, err := loadDeliveryLedger(r.sup.deliveryDir(r.sid))
		t.Logf("post-interrupt receipt=%+v native receipts=%+v ledger=%+v ledgerErr=%v record=%s running=%v screen:\n%s", result, r.results("after-interrupt"), ledger.Entries, err, r.ps.convSrcPath.Load(), nativeRigRunning(r), r.screen())
		t.Fatal("post-interrupt message not delivered within 60s")
	}
}
func TestRealCLIRelayGateInterruptThenSend_Claude(t *testing.T) {
	requireRealCLI(t)
	runNativeInterruptThenSend(t, "claude-code")
}
func TestRealCLIRelayGateInterruptThenSend_Codex(t *testing.T) {
	requireRealCLI(t)
	runNativeInterruptThenSend(t, "codex")
}

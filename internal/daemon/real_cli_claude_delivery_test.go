//go:build !windows

package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestRealCLIClaudeDeliveryWhileBusy(t *testing.T) {
	requireRealCLI(t)
	r := realClaudeDeliveryRig(t)
	warm := r.deliver("dab1-claude-busy", "Without tools, give a long detailed explanation of prime numbers, at least 2000 words.", 60*time.Second)
	if warm.Outcome != wire.DeliverWritten {
		t.Fatalf("busy start=%+v", warm)
	}
	end := time.Now().Add(60 * time.Second)
	for time.Now().Before(end) {
		r.mu.Lock()
		running := false
		for _, turn := range r.turns {
			if turn.State == "running" {
				running = true
			} else if turn.State == "done" || turn.State == "interrupted" || turn.State == "ended" {
				running = false
			}
		}
		r.mu.Unlock()
		if running {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.mu.Lock()
	running := false
	for _, turn := range r.turns {
		if turn.State == "running" {
			running = true
		}
	}
	r.mu.Unlock()
	if !running {
		t.Fatal("busy turn did not start; T-04 did not run")
	}
	l := &RelayLink{sup: r.sup, ctx: r.sup.ctx, log: zap.NewNop(), send: make(chan wire.Frame, 64)}
	var q termDeliveryQueue
	for _, id := range []string{"A", "B"} {
		q.enqueue(l, wire.TermDeliver{SessionID: r.sid, DeliveryID: "dab1-claude04-" + id, Text: fmt.Sprintf("Reply exactly DAB1_CLAUDE04_%s. Do not use tools.", id), Generation: "g-" + id, Source: "web", WhenBusy: "queue"})
	}
	waiting := false
	until := time.After(30 * time.Second)
	for !waiting {
		select {
		case f := <-l.send:
			var x wire.TermDelivered
			if f.Decode(&x) == nil && x.DeliveryID == "dab1-claude04-B" && x.Reason == wire.WaitPrevious {
				waiting = true
			}
		case <-until:
			t.Fatal("second message never reported waiting_previous")
		}
	}
	for _, id := range []string{"A", "B"} {
		if _, ok := r.waitPaired("dab1-claude04-"+id, 180*time.Second); !ok {
			t.Fatalf("%s not paired", id)
		}
	}
	tail := r.transcriptTail(1 << 20)
	a, b := strings.Index(tail, "DAB1_CLAUDE04_A"), strings.Index(tail, "DAB1_CLAUDE04_B")
	if a < 0 || b < 0 || a >= b {
		t.Fatalf("native record order A=%d B=%d", a, b)
	}
	t.Log("Claude busy queue: B reported waiting_previous before A paired; native record A then B")
}

func realClaudeDeliveryRig(t *testing.T) *realDeliveryRig {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") == "" {
		t.Skip("real CLI gate not requested")
	}
	if _, ok := resolveAgentBin("claude"); !ok {
		t.Fatal("Claude Code not installed; real CLI gate did not run")
	}
	return startRealDeliveryRig(t, "claude-code")
}

func TestRealCLIClaudeDeliveryPreservesDraft(t *testing.T) {
	requireRealCLI(t)
	r := realClaudeDeliveryRig(t)
	draft := "DAB1 user draft remains here"
	if err := r.ps.WriteInput([]byte(draft)); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.waitBox(func(box string) bool { return box == squeezeSpaces(draft) }, 30*time.Second); !ok {
		t.Fatal("draft was not visible")
	}
	got := r.deliver("dab1-claude-02", "Reply exactly DAB1_CLAUDE_02. Do not use tools.", 60*time.Second)
	if got.Outcome != wire.DeliverWritten {
		t.Fatalf("write=%+v", got)
	}
	if _, ok := r.waitPaired("dab1-claude-02", 120*time.Second); !ok {
		t.Fatal("message not paired")
	}
	if box, ok := r.waitBox(func(box string) bool { return box == squeezeSpaces(draft) }, 30*time.Second); !ok {
		t.Fatalf("draft not restored: %q", box)
	}
	count := 0
	for _, line := range strings.Split(r.transcriptTail(1<<20), "\n") {
		var event struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.Type == "user" && strings.Contains(string(event.Message.Content), "DAB1_CLAUDE_02") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("user messages containing DAB1_CLAUDE_02 = %d, want exactly 1", count)
	}
}

func TestRealCLIClaudeMultilineDelivery(t *testing.T) {
	requireRealCLI(t)
	r := realClaudeDeliveryRig(t)
	body := "Reply exactly DAB1_CLAUDE_01. Do not use tools.\n\nFirst paragraph.\n\nSecond paragraph."
	got := r.deliver("dab1-claude-01", body, 60*time.Second)
	if got.Outcome != wire.DeliverWritten {
		t.Fatalf("write=%+v", got)
	}
	if _, ok := r.waitPaired("dab1-claude-01", 120*time.Second); !ok {
		t.Fatal("native record did not pair the full message")
	}
}

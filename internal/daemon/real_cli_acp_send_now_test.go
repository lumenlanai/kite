package daemon

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestRealCLIACPSendNow(t *testing.T) {
	requireRealCLI(t)
	if runtime.GOOS != "linux" {
		t.Skip("ACP send-now real CLI fixtures run on Linux")
	}
	t.Run("antigravity", func(t *testing.T) {
		for _, name := range []string{"two_joins", "stop_after_join", "join_near_completion"} {
			t.Run(name, func(t *testing.T) {
				s, frames := startRealSendNowAGY(t)
				runRealACPSendNow(t, s, frames, "join", name)
			})
		}
	})
	t.Run("deepseek-harness", func(t *testing.T) {
		for _, name := range []string{"natural_finish", "force", "read_in_tool", "read_in_subtask"} {
			t.Run(name, func(t *testing.T) {
				rig := newDSHReal(t, "workspace-write")
				frames := &dshOut{}
				rig.s.outMu.Lock()
				rig.s.rawEmit = frames.emit
				rig.s.outMu.Unlock()
				runRealACPSendNow(t, rig.s, frames, "turn_end", name)
			})
		}
	})
}

func startRealSendNowAGY(t *testing.T) (*acpSession, *dshOut) {
	t.Helper()
	bin, err := exec.LookPath("agy")
	if err != nil {
		t.Skip("Antigravity ACP is not installed")
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, "--dangerously-skip-permissions", "acp")
	cmd.Dir, cmd.Stderr = root, io.Discard
	setProcGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	row, _ := rowFor("antigravity")
	frames := &dshOut{}
	s := newACPSession(dshOptions{SessionID: "real-agy-send-now", Agent: "antigravity", Vendor: "antigravity", Profile: row.acp,
		Workspace: root, LedgerDir: filepath.Join(root, "ledger"), RecordsDir: filepath.Join(root, "records"), Cmd: cmd,
		HandshakeTimeout: 30 * time.Second, Emit: frames.emit})
	s.peer = acp.NewPeer(in, out, s.handleRequest, s.handleNotification)
	s.peer.AfterRespond = s.afterACPResponse
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	go func() { _ = cmd.Wait(); s.markProcessDone(); s.onProcessExit(nil) }()
	go func() { _ = s.peer.Serve(ctx) }()
	if err := s.handshake(ctx, ""); err != nil {
		t.Fatalf("ACP handshake failed (%T)", err)
	}
	return s, frames
}

func runRealACPSendNow(t *testing.T, s *acpSession, frames *dshOut, mode, name string) {
	t.Helper()
	s.mu.Lock()
	got := s.sendNowMode
	s.mu.Unlock()
	if got != mode {
		t.Fatalf("agent reported mode %q, want %q", got, mode)
	}
	log := zap.NewNop()
	link := &RelayLink{log: log, sup: &ProcSupervisor{log: log, sessions: map[string]adapter.Session{s.id: s}, emit: frames.emit}}
	send := func(kind wire.Type, data any) {
		t.Helper()
		frame, err := wire.NewFrame(kind, data)
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
	}
	deliver := func(id, text, gen string, join bool) {
		t.Helper()
		cmd := wire.TermDeliver{SessionID: s.id, DeliveryID: id, Text: text, Source: "mcp", Generation: gen, Join: join, QueuePolicy: "wait"}
		if join {
			cmd.WhenBusy = "interject"
		} else {
			cmd.WhenBusy = "queue"
		}
		send(wire.TypeTermDeliver, cmd)
	}
	receipt := func(id, outcome string) {
		t.Helper()
		eventuallyWithin(t, 60*time.Second, id+" "+outcome, func() bool { return frames.last(id) == outcome })
	}
	prompt := "Use your shell tool to run sleep 12 now, then reply exactly DONE-A. Do not use any other tool."
	if name == "read_in_subtask" {
		prompt = "Start one subagent whose only job is to run sleep 40 in the shell. Wait for it to finish, then reply exactly DONE-A."
	}
	deliver("A", prompt, "real-turn", false)
	receipt("A", "written")
	toolRunning := func() {
		t.Helper()
		eventuallyWithin(t, 30*time.Second, "initial tool is running", func() bool {
			for _, f := range frames.ofType(wire.TypeConvEvent) {
				var event wire.ConvDelta
				if f.Decode(&event) == nil && event.Item != nil && event.Item.Kind == "action" && event.Item.State == "running" {
					return true
				}
			}
			return false
		})
	}
	switch name {
	case "read_in_tool", "read_in_subtask":
		toolRunning()
	case "join_near_completion":
		toolRunning()
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	deliver("B", "Acknowledge this message with DONE-B.", "real-turn", true)
	switch name {
	case "read_in_tool", "read_in_subtask":
		// Read after the current step: B settles while A's turn is still open.
		receipt("B", "delivered")
		receipt("A", "delivered")
		var order []string
		for _, f := range frames.ofType(wire.TypeTermDelivered) {
			var row wire.TermDelivered
			if f.Decode(&row) == nil && row.Outcome == wire.DeliverDelivered {
				order = append(order, row.DeliveryID)
			}
		}
		if len(order) != 2 || order[0] != "B" {
			t.Fatalf("delivery order %v, want B before the turn ended", order)
		}
		return
	case "two_joins":
		deliver("C", "Acknowledge this message with DONE-C.", "real-turn", true)
		receipt("C", "delivered")
	case "stop_after_join":
		eventuallyWithin(t, 40*time.Second, "B confirmed in projection", func() bool {
			for _, item := range s.snapshotDSH(wire.ConvSnapshotRequest{}).Items {
				if item.DeliveryID == "B" {
					return true
				}
			}
			return false
		})
		send(wire.TypeSessionStop, wire.SessionStop{SessionID: s.id})
	case "force":
		receipt("B", "written/native_queued")
		send(wire.TypeTermInput, wire.TermInput{SessionID: s.id, Intent: wire.TermInputIntentForceQueued})
	}
	receipt("A", "delivered")
	receipt("B", "delivered")
	if name == "force" || name == "stop_after_join" {
		eventually(t, "interrupted turn", func() bool {
			for _, state := range frames.turnStates() {
				if state == "interrupted" {
					return true
				}
			}
			return false
		})
	}
}

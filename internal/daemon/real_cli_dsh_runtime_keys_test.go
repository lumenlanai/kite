package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

func TestRealCLIDSHRuntimeWithoutKey(t *testing.T) { requireRealCLI(t); runRealDSHRuntime(t, false) }

// Run on an executor. Only the explicit local-key variant consumes an API call.
// A missing dependency under KITE_REAL_CLI_TEST=1 is a failure, never a skip.
func runRealDSHRuntime(t *testing.T, withKey bool) {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "1" {
		t.Skip("set KITE_REAL_CLI_TEST=1 for locked runtime verification")
	}
	node, entry := os.Getenv("KITE_TEST_DSH_NODE"), os.Getenv("KITE_TEST_DSH_ENTRY")
	if node == "" || entry == "" {
		t.Fatal("KITE_TEST_DSH_NODE and KITE_TEST_DSH_ENTRY must identify the locked runtime")
	}
	lock, err := agents.DSH()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "DSH_HOME=" + filepath.Join(root, "dsh"), "TMPDIR=" + root}
	if withKey {
		key := os.Getenv("DEEPSEEK_API_KEY")
		if key == "" {
			t.Fatal("valid local-key verification requires secret run to inject DEEPSEEK_API_KEY")
		}
		env = append(env, "DEEPSEEK_API_KEY="+key)
	}
	version := exec.CommandContext(ctx, node, entry, "--version")
	version.Env = env
	version.Dir = root
	raw, err := version.Output()
	if err != nil || strings.TrimSpace(string(raw)) != lock.Version {
		t.Fatal("runtime does not match the repository lock")
	}
	cmd := exec.CommandContext(ctx, node, entry, "--profile", "acp")
	cmd.Env = env
	cmd.Dir = root
	setProcGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cmd.Env = nil
	keys := newRuntimeRig(t)
	link := &RelayLink{runtimeKeys: keys.s, send: make(chan wire.Frame, 100), agents: []wire.AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true}}}
	keys.s.service.deps.Changed = link.emitRuntimeKeyFacts
	emitted := &dshOut{}
	s := newACPSession(dshOptions{SessionID: "la-real", Workspace: root, Agent: "deepseek", Emit: emitted.emit, LedgerDir: filepath.Join(root, "ledger"), RecordsDir: filepath.Join(root, "records")})
	s.runtimeVersion = lock.Version
	s.onLocalResult = keys.s.localObserver(lock.Version)
	s.peer = acp.NewPeer(in, out, s.handleRequest, s.handleNotification)
	go func() { _ = s.peer.Serve(ctx) }()
	t.Cleanup(func() { _ = s.Close(); _ = s.peer.Close(); killProcGroup(cmd); _ = cmd.Wait() })
	if err := s.handshake(ctx, ""); err != nil {
		t.Fatal("real ACP handshake failed")
	}
	s.Deliver(wire.TermDeliver{SessionID: s.id, DeliveryID: "la-real-delivery", Generation: "la-real-generation", Text: "Reply with OK only. Do not call any tools."})
	wantReason, wantLocal := "key_missing", wire.AgentRuntimeKeyLocalMissing
	if withKey {
		wantReason = ""
		wantLocal = wire.AgentRuntimeKeyLocalVerified
	}
	eventuallyWithin(t, 50*time.Second, "real turn complete", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, e := s.led.entry("la-real-delivery")
		return e != nil && e.Outcome != ""
	})
	s.mu.Lock()
	_, record := s.led.entry("la-real-delivery")
	result := *record
	closed := s.state == dshIdle && s.turn == nil && s.inflight == nil
	s.mu.Unlock()
	wantOutcome := wire.DeliverFailed
	if withKey {
		wantOutcome = wire.DeliverDelivered
	}
	if result.Outcome != wantOutcome || result.Reason != wantReason || !closed {
		t.Fatalf("receipt=%s/%s closed=%v", result.Outcome, result.Reason, closed)
	}
	if got := keys.s.localFact(); got != wantLocal {
		t.Fatalf("local=%s want %s", got, wantLocal)
	}
	eventually(t, "real agents-updated local fact", func() bool {
		select {
		case f := <-link.send:
			var v wire.AgentsUpdated
			return f.Decode(&v) == nil && len(v.Agents) == 1 && v.Agents[0].RuntimeKey != nil && v.Agents[0].RuntimeKey.Local == wantLocal
		default:
			return false
		}
	})
	disk, err := loadDeliveryLedger(s.ledgerDir)
	if err != nil {
		t.Fatal(err)
	}
	_, saved := disk.entry(result.ID)
	if saved == nil || saved.Outcome != wantOutcome || saved.Reason != wantReason {
		t.Fatal("real receipt missing from durable daemon ledger")
	}
	t.Logf("runtime=%s receipt=%s/%s turn_closed=%v agents-updated.local=%s ledger=confirmed", lock.Version, result.Outcome, result.Reason, closed, wantLocal)
}

func TestRealCLIDSHRuntimeLocalKey(t *testing.T) { requireRealCLI(t); runRealDSHRuntime(t, true) }

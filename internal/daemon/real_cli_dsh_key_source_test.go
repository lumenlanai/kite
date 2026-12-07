package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// The real runtime comes from installed public package metadata, never a
// credential file. An isolated HOME deliberately has no local inference value.
func TestRealCLIDSHLocalAndMissingKeySource(t *testing.T) {
	requireRealCLI(t)
	if runtime.GOOS != "linux" {
		t.Fatal("this gate executes on ubuntu only")
	}
	lock, err := agents.DSH()
	if err != nil {
		t.Fatal(err)
	}
	home, work, _, _ := dshRealDirs(t)
	t.Setenv("HOME", home)
	t.Setenv("DSH_HOME", filepath.Join(home, "dsh"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("DEEPSEEK_API_KEY", "")
	root := os.Getenv("KITE_TEST_DKD_RUNTIME_ROOT")
	if root == "" {
		root = filepath.Join(t.TempDir(), "agents", "dsh")
	}
	if !filepath.IsAbs(root) {
		t.Fatal("runtime preparation root must be absolute")
	}
	manager := newManagedDSHManager(root, lock)
	dshManagerMu.Lock()
	oldManager := dshManagerInst
	dshManagerInst = manager
	dshManagerMu.Unlock()
	t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = oldManager; dshManagerMu.Unlock() })
	// Reuse complete public bundles on later runs. Missing dependencies are
	// prepared with the product's verified downloader/unpacker, never Skip.
	if err := manager.runtime.install(t.Context(), "dk-d-real-runtime", "test", false); err != nil {
		t.Fatalf("locked runtime preparation failed: %v", err)
	}
	launch, err := resolveManagedLaunch("deepseek-harness")
	if err != nil {
		t.Fatalf("locked DSH runtime unavailable: %v", err)
	}
	if launch.RuntimeVersion != lock.Version || launch.Source == dshSourceOverride {
		t.Fatal("real gate requires the installed locked runtime")
	}
	t.Logf("actual locked DSH version=%s source=%s", launch.RuntimeVersion, launch.Source)
	ctx, cancel := context.WithTimeout(context.Background(), runtimeACPBudget)
	defer cancel()
	keys := newRuntimeKeys(runtimeKeyDeps{Context: ctx, Clock: realSecretClock{}}, nil, nil, "guard_unavailable")
	cfg := &Config{MachineID: "dk-d-real-local", Workspace: work, AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: launch.Exe}}}
	out := &dshOut{}
	sup := NewProcSupervisor(ctx, cfg, out.emit, nil, zap.NewNop())
	sup.runtimeKeys = keys
	sup.state = &sessionStateStore{path: filepath.Join(home, "session-state.json")}
	missing := wire.SessionStart{Agent: "deepseek", Workspace: work, Transport: wire.SessionTransportACP, RequestID: "real-missing-source"}
	if _, err := sup.StartAgent(missing); err == nil {
		t.Fatal("missing source started real DSH")
	}
	var reported wire.SessionError
	for _, f := range out.ofType(wire.TypeSessionError) {
		_ = f.Decode(&reported)
	}
	if reported.Code != "key_source_missing" {
		t.Fatalf("missing source code=%s", reported.Code)
	}
	missing.KeySource = wire.AgentKeySourceLocal
	missing.RequestID = "real-local"
	sid, err := sup.StartAgent(missing)
	if err != nil {
		t.Fatalf("explicit local did not start locked DSH: %v", err)
	}
	session := sup.acpSessionFor(sid)
	if session == nil {
		t.Fatal("local real session not registered")
	}
	t.Cleanup(func() {
		_ = session.Close()
		if !waitGroupTimeout(&sup.sessWG, closeAllSettleTimeout) {
			t.Error("real DSH did not settle")
		}
	})
	if session.cmd.Env != nil {
		t.Fatal("real process retained launch environment")
	}
	session.Deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "real-local-no-key", Generation: "g1", Text: "Reply with a brief receipt."})
	eventuallyWithin(t, 45*time.Second, "real first local turn fails without a key", func() bool { return out.last("real-local-no-key") == "failed/key_missing" })
	if keys.localFact() != wire.AgentRuntimeKeyLocalMissing {
		t.Fatal("real missing local value was not reported")
	}
	for _, state := range out.turnStates() {
		if state == wire.ConvTurnEnded {
			t.Fatal("real local failure ended reusable session")
		}
	}
	session.mu.Lock()
	idle := session.state == dshIdle
	session.mu.Unlock()
	if !idle {
		t.Fatal("real failed turn did not return to idle")
	}
	// A retry is another failed turn on the same process, not a new session.
	session.Deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "real-local-retry", Generation: "g2", Text: "Retry a brief receipt."})
	eventuallyWithin(t, 45*time.Second, "same real session accepts next turn", func() bool { return out.last("real-local-retry") == "failed/key_missing" })
	var keyErr *runtimeKeyUnavailable
	if err := sup.spawnACPSession("real-direct-missing", cfg.AgentSpecFor("deepseek-harness"), sessionMeta{agent: "deepseek", vendor: "deepseek-harness", workspace: work, transport: wire.SessionTransportACP}, false, true); !errors.As(err, &keyErr) || keyErr.Reason != "key_source_missing" {
		t.Fatal("direct ACP entry accepted a missing source")
	}
}

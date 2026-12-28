package daemon

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const readinessNodeFixture = "#!/bin/sh\nif [ \"$1\" = \"-e\" ]; then printf 'v24.11.1'; exit 0; fi\nif [ \"$1\" = \"--version\" ]; then printf 'v24.11.1\\n'; exit 0; fi\nprintf '0.2.1-rc.2\\n'\n"

func writeRetainedRuntimePair(t *testing.T, r *dshRuntime, locked runtimePairRecord, pairID, nodeVersion, dshVersion string, complete bool) runtimePairRecord {
	t.Helper()
	platform := runtimePlatform(runtime.GOOS, runtime.GOARCH)
	oldNode := filepath.Join(r.rt, "node", nodeVersion+"-"+platform+"-g1")
	oldDSH := filepath.Join(r.rt, "dsh", dshVersion+"-r2-"+platform+"-g1")
	if err := os.CopyFS(oldNode, os.DirFS(locked.NodeDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(oldDSH, os.DirFS(locked.DSHDir)); err != nil {
		t.Fatal(err)
	}
	exe := runtimeNodeExe(oldNode, r.manager.goos)
	script, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	script = bytes.ReplaceAll(script, []byte(locked.NodeVersion), []byte(nodeVersion))
	if err := os.WriteFile(exe, script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if !complete {
		if err := os.Remove(filepath.Join(oldDSH, ".kite-complete")); err != nil {
			t.Fatal(err)
		}
	}
	old := runtimePairRecord{
		PairID: pairID, NodeDir: oldNode, DSHDir: oldDSH,
		NodeVersion: nodeVersion, DSHVersion: dshVersion,
		LockDigest: "retained-lock-digest", InstalledAt: time.Now().Add(time.Hour),
	}
	if err := r.writePair(old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.rt, "current"), []byte(old.PairID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return old
}

// 按需更新（用户 11-04 定）：重启时本地不是锁定版本、旧版仍可用，就只记下「待更新」不下载；
// 真起 DeepSeek（交互会话或无人值守调用）时才在后台开始更新。
func TestDSHRuntimeUpgradeWaitsForUse(t *testing.T) {
	r, _ := runtimeFixture(t)
	runtimeInstall(t, r)
	// 模拟「锁定版本已经换了」：current 指向的不是锁里的那一对。
	if err := os.WriteFile(filepath.Join(r.rt, "current"), []byte("older-pair\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.start(ctx)
	r.manager.mu.Lock()
	pending := r.upgradeOnUse
	r.manager.mu.Unlock()
	if !pending {
		t.Fatal("restart with an outdated but usable runtime should defer the upgrade")
	}

	dshManagerMu.Lock()
	old := dshManagerInst
	dshManagerInst = r.manager
	dshManagerMu.Unlock()
	t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = old; dshManagerMu.Unlock() })

	done := dshUpgradeOnUse()
	if done == nil {
		t.Fatal("first real use should schedule the upgrade")
	}
	// The installed runtime can be usable before the background upgrade even acquires its lock.
	t.Cleanup(func() { <-done })
	r.manager.mu.Lock()
	pending = r.upgradeOnUse
	r.manager.mu.Unlock()
	if pending {
		t.Fatal("first real use should start the upgrade")
	}
	if duplicate := dshUpgradeOnUse(); duplicate != nil {
		t.Cleanup(func() { <-duplicate })
		t.Fatal("repeated use should not schedule another upgrade")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runtime upgrade did not finish")
	}
	if _, _, ok, _ := r.selected(true); !ok {
		t.Fatal("runtime not usable after upgrade on use")
	}
}

// 旧修订仍在 minVersion 内且待按需升级时，就绪探测不能卡在 PairID 不等，
// 要触发后台升级，并用旧包自己的 NodeVersion 完成真实自检。
func TestDSHRuntimeReadinessRetainedPairTriggersUpgrade(t *testing.T) {
	prevPinned := dshRuntimesPinned.Swap(false)
	t.Cleanup(func() { dshRuntimesPinned.Store(prevPinned) })
	r, _ := runtimeFixtureWithNode(t, []byte(readinessNodeFixture))
	locked := runtimeInstall(t, r)
	old := writeRetainedRuntimePair(t, r, locked, "retained-old-pair", "24.10.0", locked.DSHVersion, true)

	dshManagerMu.Lock()
	previous := dshManagerInst
	dshManagerInst = r.manager
	dshManagerMu.Unlock()
	t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })

	finished := make(chan wire.AgentInstallResult, 1)
	r.manager.mu.Lock()
	r.result = func(result wire.AgentInstallResult) { finished <- result }
	r.manager.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.start(ctx)
	r.manager.mu.Lock()
	pending := r.upgradeOnUse
	r.manager.mu.Unlock()
	if !pending {
		t.Fatal("restart with a usable retained pair should defer its upgrade")
	}

	item, launch, ready := dshRuntimeReadiness(ctx, r.manager)
	if !ready || item.State != wire.ReadinessOK || item.Code != "" {
		t.Fatalf("retained pair within minVersion was not ready: state=%s code=%s", item.State, item.Code)
	}
	if launch.Source != dshSourceRetained || launch.PairID != old.PairID || launch.NodeVersion != old.NodeVersion {
		t.Fatalf("readiness did not use the retained pair and its own Node version: %+v", launch)
	}
	r.manager.mu.Lock()
	pending = r.upgradeOnUse
	r.manager.mu.Unlock()
	if pending {
		t.Fatal("readiness check should trigger the on-use upgrade")
	}
	select {
	case result := <-finished:
		if !result.OK {
			t.Fatalf("on-use upgrade failed: %s", result.Reason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("on-use upgrade did not finish")
	}
	pair, source, ok, err := r.selected(true)
	if err != nil || !ok || source != dshSourceLocked || pair.PairID != r.manager.lock.PairID(runtimePlatform(runtime.GOOS, runtime.GOARCH)) {
		t.Fatalf("upgrade did not switch to the locked pair: pair=%+v source=%s ok=%v err=%v", pair, source, ok, err)
	}
}

func TestDSHRuntimeReadinessRejectsBelowMinOrIncompleteRetainedPair(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dshVersion string
		complete   bool
	}{
		{name: "below minVersion", dshVersion: "0.2.1-rc.1", complete: true},
		{name: "incomplete pair", dshVersion: "0.2.1-rc.2", complete: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := runtimeFixtureWithNode(t, []byte(readinessNodeFixture))
			locked := runtimeInstall(t, r)
			old := writeRetainedRuntimePair(t, r, locked, "rejected-old-pair", "24.10.0", tc.dshVersion, tc.complete)
			if err := os.Remove(filepath.Join(r.rt, "pairs", locked.PairID+".json")); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(locked.NodeDir); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(locked.DSHDir); err != nil {
				t.Fatal(err)
			}
			dshManagerMu.Lock()
			previous := dshManagerInst
			dshManagerInst = r.manager
			dshManagerMu.Unlock()
			t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })
			// Keep resolveManagedLaunch from starting a background repair during
			// the assertion; this test only checks that selection rejects it.
			ctx := t.Context()
			r.manager.mu.Lock()
			r.repairPending = true
			r.upgradeOnUse = true
			r.lifetime = ctx
			r.manager.mu.Unlock()

			item, _, ready := dshRuntimeReadiness(ctx, r.manager)
			if ready || item.State != wire.ReadinessFailed || item.Code != wire.DSRErrorRuntimeMissing {
				t.Fatalf("invalid retained pair was accepted: ready=%v state=%s code=%s old=%+v", ready, item.State, item.Code, old)
			}
			r.manager.mu.Lock()
			pending := r.upgradeOnUse
			r.manager.mu.Unlock()
			if !pending {
				t.Fatal("rejected retained pair should not trigger the on-use upgrade")
			}
		})
	}
	t.Run("locked pair checks compile-time node version", func(t *testing.T) {
		r, _ := runtimeFixtureWithNode(t, []byte(readinessNodeFixture))
		locked := runtimeInstall(t, r)
		exe := runtimeNodeExe(locked.NodeDir, r.manager.goos)
		script, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		script = bytes.ReplaceAll(script, []byte(locked.NodeVersion), []byte("24.10.0"))
		if err := os.WriteFile(exe, script, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(exe, 0o755); err != nil {
			t.Fatal(err)
		}
		locked.NodeVersion = "24.10.0"
		if err := r.writePair(locked); err != nil {
			t.Fatal(err)
		}
		dshManagerMu.Lock()
		previous := dshManagerInst
		dshManagerInst = r.manager
		dshManagerMu.Unlock()
		t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })

		item, launch, ready := dshRuntimeReadiness(t.Context(), r.manager)
		if ready || item.State != wire.ReadinessFailed || item.Code != wire.DSRErrorRuntimeUnsupported {
			t.Fatalf("locked pair trusted tampered NodeVersion: ready=%v state=%s code=%s launch=%+v", ready, item.State, item.Code, launch)
		}
	})
}

func TestDSHRuntimeCurrentPairOnlyRepairsLocally(t *testing.T) {
	r, d := runtimeFixture(t)
	runtimeInstall(t, r)
	total := func() int {
		d.mu.Lock()
		defer d.mu.Unlock()
		n := 0
		for _, c := range d.counts {
			n += c
		}
		return n
	}
	before := total()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.start(ctx)
	r.manager.mu.Lock()
	pending := r.upgradeOnUse
	r.manager.mu.Unlock()
	if pending {
		t.Fatal("current locked runtime must not be marked for upgrade")
	}
	time.Sleep(200 * time.Millisecond)
	if total() != before {
		t.Fatal("healthy locked runtime was downloaded again on restart")
	}
}

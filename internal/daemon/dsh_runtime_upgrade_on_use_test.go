package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

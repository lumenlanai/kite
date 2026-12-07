package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

// N4 PR-a is the official protocol at 8a6a6f3f. 原始原因码完整保留；
// legacy projection only derives Install here; the relay projects old recipients.
// N3 PR-a is official at 99d08c0f; lock and process lifetime hooks use it unchanged.
// this file only attaches the installer as the one authoritative state source.
func (r *dshRuntime) apply(info *wire.AgentInfo) {
	s := r.info()
	info.InstallState = s.State
	info.InstallReason = s.Reason
	info.InstallPlatform = s.Platform
	info.InstallNeedBytes = s.NeedBytes
	info.InstallRetryAt = s.RetryAt
	info.InstallProgress = s.Progress
	info.InstallPlan = s.Plan
	info.InstallDownload = s.Download
	info.Install, _ = wire.LegacyAgentInstallFields(s.State, s.Reason)
}
func (r *dshRuntime) start(ctx context.Context) {
	r.manager.mu.Lock()
	r.lifetime = ctx
	r.manager.mu.Unlock()
	// First installation always needs the existing relay confirmation path.
	pairs, _ := r.readPairs()
	installed := len(pairs) > 0 || len(r.manager.versionDirs()) > 0
	if installed {
		current, _ := os.ReadFile(filepath.Join(r.rt, "current"))
		if strings.TrimSpace(string(current)) == r.manager.lock.PairID(r.platform) {
			// 已是锁定版本：只在本地核对完整性，好的不下载。
			go func() { _ = r.install(ctx, "", "repair", false) }()
		} else if _, _, usable, err := r.selected(false); err != nil || !usable {
			// 本机旧版已不在锁定允许的范围内（用不了）：不能等，照旧马上下。
			go func() { _ = r.install(ctx, "", "upgrade", false) }()
		} else {
			// 按需更新（用户 11-04 定）：重启不下新版。发布后全机群同时重启，每台装过 DeepSeek 的电脑
			// 各下约 260 MB，CDN 上是几个 G 的尖峰，而多数电脑并没在用它。等真起 DeepSeek 时再下。
			r.manager.mu.Lock()
			r.upgradeOnUse = true
			r.manager.mu.Unlock()
		}
	}

}
func (r *dshRuntime) armRetry(requestID, trigger string) {
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	if r.retryTimer != nil {
		r.retryTimer.Stop()
		r.retryTimer = nil // 没排新的续下就不留旧计时器：retryPending 只认真正在等的那一个
	}
	if r.snapshot.RetryAt == 0 || r.snapshot.Reason != wire.AgentInstallReasonDownload {
		return
	}
	delay := time.UnixMilli(r.snapshot.RetryAt).Sub(r.now())
	if delay < 0 {
		delay = 0
	}
	ctx := r.lifetime
	if ctx == nil {
		ctx = context.Background()
	}
	r.retryRequestID, r.retryTrigger = requestID, trigger
	r.retryTimer = r.after(delay, func() {
		if ctx.Err() == nil {
			r.backgroundInstall(ctx, requestID, trigger)
		}
	})
}
func (r *dshRuntime) wake(ctx context.Context) {
	r.manager.mu.Lock()
	due := r.snapshot.RetryAt > 0 && r.snapshot.RetryAt <= r.now().UnixMilli()
	request, trigger := r.retryRequestID, r.retryTrigger
	r.manager.mu.Unlock()
	if due {
		r.wakeInstall(ctx, request, trigger)
	}
}
func (l *RelayLink) bindRuntime(ctx context.Context) {
	m := dshManaged()
	if m == nil || m.runtime == nil {
		return
	}
	r := m.runtime
	m.setOnChange(l.publishManagedInstallState)
	l.bindDSHResult(r)
	r.start(ctx)
	startInstallableAgentRuntimes(ctx, l)
}

// bindDSHResult 给 DSH 运行时接上完整性告警、结果帧与装好后的重探（幂等）。
func (l *RelayLink) bindDSHResult(r *dshRuntime) {
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	r.integrityAlert = func(e *runtimedl.Error) {
		l.log.Warn("runtime.integrity_mismatch", zap.String("source", e.Source), zap.String("file", e.File), zap.Int64("receivedBytes", e.Received))
	}
	r.result = func(result wire.AgentInstallResult) {
		l.log.Info("agent.install.result", zap.String("requestId", result.RequestID), zap.String("trigger", result.Trigger), zap.Bool("ok", result.OK), zap.String("reason", result.Reason), zap.Int64("bytes", result.Bytes), zap.Int64("millis", result.Millis))
		f, err := wire.NewFrame(wire.TypeAgentInstallResult, result)
		if err == nil {
			l.emit(f)
		}
	}
	r.afterReady = l.afterBackgroundInstall
}

// rejectInstall 回报一次「这一帧不该执行」的结局（帧里的 version 与本机锁定不同）：不下载、不动盘上的版本，
// 同一个 requestId 只回一次。
func (r *dshRuntime) rejectInstall(requestID, reason string) {
	_, _, usable, _ := r.selected(false)
	r.update(r.failureState(usable), reason, "", 0)
	r.manager.mu.Lock()
	cb := r.result
	r.manager.mu.Unlock()
	if cb != nil && r.markReported(requestID) {
		cb(wire.AgentInstallResult{Agent: agents.SelfVendor, RequestID: requestID, Trigger: "user", OK: false, Reason: reason})
	}
}
func uninstallManagedRuntime() error {
	legacy := dshAgentsRoot(os.Getenv, runtime.GOOS, homeDir())
	if legacy == "" {
		return nil
	}
	root := filepath.Dir(legacy)
	// An override must still point at its isolated .../agents/dsh test root; never
	// turn an arbitrary data-root override into a recursive parent deletion.
	if filepath.Base(legacy) != "dsh" {
		return os.RemoveAll(legacy)
	}
	return os.RemoveAll(root)
}

func (r *dshRuntime) queueRepair(ctx context.Context) {
	pairs, err := r.readPairs()
	if err != nil || len(pairs) == 0 {
		return
	}
	r.manager.mu.Lock()
	if r.repairPending {
		r.manager.mu.Unlock()
		return
	}
	r.repairPending = true
	r.manager.mu.Unlock()
	go func() {
		defer func() { r.manager.mu.Lock(); r.repairPending = false; r.manager.mu.Unlock() }()
		_ = r.install(ctx, "", "repair", false)
	}()
}

func runtimeConfirmedHealthy(ctx context.Context) {
	dshManagerMu.Lock()
	m := dshManagerInst
	dshManagerMu.Unlock()
	if m == nil || m.runtime == nil {
		return
	}
	r := m.runtime
	m.mu.Lock()
	r.healthConfirmed = true
	m.mu.Unlock()
	_ = r.gc(ctx)
}

// dshRuntimesPinned：装配的插件要求托管运行包固定版本（团队工作空间）时，用到 DeepSeek 也不升级；NewRelayLink 装配插件时写入。
var dshRuntimesPinned atomic.Bool

// dshUpgradeOnUse schedules an upgrade while DeepSeek starts with the installed runtime.
// It returns nil if no upgrade was scheduled, or a channel closed after the upgrade and its cleanup.
func dshUpgradeOnUse() <-chan struct{} {
	if dshRuntimesPinned.Load() {
		return nil
	}
	m := dshManaged()
	if m == nil || m.runtime == nil {
		return nil
	}
	r := m.runtime
	r.manager.mu.Lock()
	pending, ctx := r.upgradeOnUse, r.lifetime
	if pending && ctx != nil {
		r.upgradeOnUse = false
	}
	r.manager.mu.Unlock()
	if !pending || ctx == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.install(ctx, "", "upgrade", false); err != nil {
			r.manager.mu.Lock()
			r.upgradeOnUse = true
			r.manager.mu.Unlock()
		}
	}()
	return done
}

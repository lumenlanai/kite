package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

type runtimeInstallSnapshot struct {
	State     string
	Reason    string
	Platform  string
	NeedBytes int64
	RetryAt   int64
	Progress  *wire.AgentInstallProgress
	Plan      *wire.AgentInstallPlan
	Download  *wire.UpdateDownload
}
type runtimeTimer interface{ Stop() bool }

// Only the first execution of a newly unpacked Node gets a cold-start budget.
// A context marker keeps this scoped to that call, including diagnostic wrappers.
type runtimeInitialNodeCheckKey struct{}

const runtimeInitialNodeCheckTimeout = 60 * time.Second

type dshRuntime struct {
	manager          *dshManager
	rt               string
	platform         string
	now              func() time.Time
	free             func(string) (uint64, error)
	libcUnsupported  func(context.Context) bool
	download         runtimedl.Client
	newDownload      runtimedl.Constructor
	check            func(context.Context, string, string, string) (string, error)
	rename           func(string, string) error
	sleep            func(context.Context, time.Duration) error
	single           sync.Mutex
	snapshot         runtimeInstallSnapshot // guarded by manager.mu
	integrityAlert   func(*runtimedl.Error)
	result           func(wire.AgentInstallResult) // guarded by manager.mu
	beforeCommit     func() error
	beforeRecordSync func() error
	acquire          func(context.Context, string, bool, bool) (*runtimeLock, error)
	processCTime     func(int) (int64, error)
	remove           func(string) error
	healthWindow     time.Duration
	healthConfirmed  bool
	after            func(time.Duration, func()) runtimeTimer
	gcTimer          runtimeTimer
	retryTimer       runtimeTimer
	lifetime         context.Context
	retryRequestID   string
	repairPending    bool
	// upgradeOnUse：本地运行包不是锁定版本，等这台电脑真用到 DeepSeek 时才去下（按需更新，见 dshUpgradeOnUse）。
	upgradeOnUse   bool
	wakeInstall    func(context.Context, string, string)
	retryTrigger   string
	progressBase   int64
	progressOffset int64
	progressTotal  int64
	downloadRetry  bool
	// reported 记下已经回报过终态的安装请求编号（guarded by manager.mu）：同一个编号只回一个终态，
	// 重复到达的同号请求或后台续下的收尾不会再回第二条。
	reported      map[string]struct{}
	reportedOrder []string
	// afterReady 在后台续下装好之后调用（guarded by manager.mu）：重探本机智能体并读取可选模型。
	afterReady func()
}

const maxReportedInstallRequests = 256

func runtimePlatform(goos, arch string) string {
	if goos == "windows" {
		goos = "win"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	return goos + "-" + arch
}
func newDSHRuntime(m *dshManager) *dshRuntime {
	// poll-ok: 主信号为安装截止、退避到期与进程退出；此处只注入可替换计时器，不轮询状态。
	r := &dshRuntime{manager: m, rt: filepath.Join(filepath.Dir(m.root), "rt"), platform: runtimePlatform(m.goos, runtime.GOARCH), now: time.Now, free: runtimeFreeBytes, newDownload: runtimedl.New, rename: os.Rename, processCTime: runtimeProcessCTime, acquire: lockRuntimeFile, remove: os.RemoveAll, healthWindow: upgradeHealthWindow, after: func(d time.Duration, f func()) runtimeTimer { return time.AfterFunc(d, f) }}
	r.sleep = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	r.libcUnsupported = func(ctx context.Context) bool {
		if m.goos != "linux" {
			return false
		}
		ctx, cancel := r.withTimeout(ctx, 10*time.Second)
		defer cancel()
		out, _ := newSysCmd(ctx, "ldd", "--version").CombinedOutput()
		return strings.Contains(strings.ToLower(string(out)), "musl")
	}
	r.wakeInstall = func(ctx context.Context, request, trigger string) {
		go r.backgroundInstall(ctx, request, trigger)
	}
	r.check = r.selfCheck
	r.snapshot.State = wire.AgentInstallStateAbsent
	r.snapshot.Plan = r.plan("", "")
	if pair, _, ok, _ := r.selected(false); ok && pair.PairID != "" {
		r.snapshot.State = wire.AgentInstallStateReady
		r.snapshot.Download = runtimeLastDownload(m.root, m.lock.Version)
	}
	return r
}
func (r *dshRuntime) policy() runtimePairPolicy {
	return runtimePairPolicy{PairID: r.manager.lock.PairID(r.platform), LockDigest: r.manager.lock.LockDigest(), MinVersion: r.manager.lock.MinVersion, Version: r.manager.lock.Version}
}
func (r *dshRuntime) pairComplete(p runtimePairRecord, full bool) bool {
	nodeSHA, dshSHA := "", ""
	if p.PairID == r.manager.lock.PairID(r.platform) && p.LockDigest == r.manager.lock.LockDigest() {
		nodeSHA = r.manager.lock.Node.Platforms[r.platform].SHA256
		dshSHA = r.manager.lock.Bundle.Platforms[r.platform].SHA256
	}
	return checkRuntimeComplete(p.NodeDir, nodeSHA, full) && checkRuntimeComplete(p.DSHDir, dshSHA, full)
}
func (r *dshRuntime) selected(full bool) (runtimePairRecord, string, bool, error) {
	return selectRuntimePair(r.rt, r.policy(), func(p runtimePairRecord) bool { return r.pairComplete(p, full) })
}
func (r *dshRuntime) update(state, reason, platform string, need int64) {
	r.manager.mu.Lock()
	r.snapshot.State = state
	r.snapshot.Reason = reason
	r.snapshot.Platform = platform
	r.snapshot.NeedBytes = need
	if reason != wire.AgentInstallReasonDownload {
		r.snapshot.RetryAt = 0
		if r.retryTimer != nil {
			r.retryTimer.Stop()
			r.retryTimer = nil
		}
	}
	r.manager.state, _ = wire.LegacyAgentInstallFields(state, reason)
	r.manager.reason = reason
	r.manager.mu.Unlock()
	r.manager.notify()
}
func (r *dshRuntime) info() runtimeInstallSnapshot {
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	s := r.snapshot
	if s.Download != nil {
		v := *s.Download
		s.Download = &v
	}
	if s.Progress != nil {
		v := *s.Progress
		s.Progress = &v
	}
	if s.Plan != nil {
		v := *s.Plan
		s.Plan = &v
	}
	return s
}
func (r *dshRuntime) partialRemaining(digest string, size int64) int64 {
	name := filepath.Join(r.rt, ".dl", strings.ToLower(digest)+".part")
	st, err := os.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() > size {
		return size
	}
	if st.Size() == size {
		got, _, err := runtimeHashFile(name)
		if err == nil && strings.EqualFold(got, digest) {
			return 0
		}
		return size
	}
	raw, err := os.ReadFile(name + ".meta")
	if err != nil {
		return size
	}
	var meta struct {
		Size int64  `json:"size"`
		ETag string `json:"etag"`
	}
	if json.Unmarshal(raw, &meta) != nil || meta.Size != size || meta.ETag == "" || strings.HasPrefix(meta.ETag, "W/") {
		return size
	}
	return size - st.Size()
}

func (r *dshRuntime) plan(node, dsh string) *wire.AgentInstallPlan {
	return r.planWithContext(context.Background(), node, dsh)
}
func (r *dshRuntime) planWithContext(ctx context.Context, node, dsh string) *wire.AgentInstallPlan {
	l := r.manager.lock
	n, nok := l.Node.Platforms[r.platform]
	b, bok := l.Bundle.Platforms[r.platform]
	if !nok || !bok {
		return nil
	}
	var bytes, disk int64
	if node == "" {
		bytes += r.partialRemaining(n.SHA256, n.Size)
	}
	if dsh == "" {
		if missing, ok := r.storePlan(ctx); ok {
			bytes += missing
		} else {
			bytes += r.partialRemaining(b.SHA256, b.Size)
		}
		disk = (b.UnpackedSize*11 + 9) / 10
	}
	return &wire.AgentInstallPlan{DownloadBytes: bytes, DiskBytes: bytes + disk}
}
func (r *dshRuntime) client() (runtimedl.Client, error) {
	if err := runtimeRemoteBlocked(); err != nil {
		return nil, err
	}
	if r.download != nil {
		return r.download, nil
	}
	source, err := r.manager.lock.SourceURL(daemonUpdateChannel().RuntimeMirror)
	if err != nil {
		return nil, dshFail(err.Error(), err)
	}
	dl, err := r.newDownload(runtimedl.Options{Source: source, DownloadDir: filepath.Join(r.rt, ".dl"), AttemptStateDir: r.rt, Now: r.now, OnProgress: func(p runtimedl.Progress) {
		r.manager.mu.Lock()
		r.snapshot.Progress = &wire.AgentInstallProgress{DoneBytes: r.progressBase + max(0, p.Received-r.progressOffset), TotalBytes: r.progressTotal}
		r.manager.mu.Unlock()
		r.manager.notify()
	}})
	if err != nil {
		return nil, err
	}
	r.download = dl
	return dl, nil
}
func (r *dshRuntime) install(ctx context.Context, requestID, trigger string, retry bool) (err error) {
	ctx, cancel := r.withTimeout(ctx, 4*time.Hour)
	defer cancel()
	if requestID == "" {
		requestID = uuid.NewString()
	}
	started := r.now()
	r.single.Lock()
	defer r.single.Unlock()
	r.downloadRetry = retry
	var meter *runtimeDownloadMeter
	defer func() {
		r.manager.mu.Lock()
		cb := r.result
		r.manager.mu.Unlock()
		if err != nil {
			r.armRetry(requestID, trigger)
		}
		var downloaded int64
		if meter != nil {
			downloaded = meter.current().Bytes

		}
		// 下载中断而后台已排好续下：这一次不是终态，等续下收尾再回；其余结局回一次，同号不重复。
		if cb != nil && !(err != nil && r.retryPending()) && r.markReported(requestID) {
			cb(wire.AgentInstallResult{Agent: agents.SelfVendor, RequestID: requestID, Trigger: trigger, OK: err == nil, Reason: dshInstallReasonOfOrEmpty(err), Bytes: downloaded, Millis: r.now().Sub(started).Milliseconds()})
		}
	}()
	if err := os.MkdirAll(r.rt, 0700); err != nil {
		return r.fail(err, false)
	}
	install, err := lockRuntimeFile(ctx, filepath.Join(r.rt, "install.lock"), true, false)
	if err != nil {
		return r.fail(err, false)
	}
	if install == nil {
		_, _, retained, _ := r.selected(false)
		waiting := wire.AgentInstallStatePreparing
		if retained {
			waiting = wire.AgentInstallStateUpdating
		}
		r.update(waiting, "", "", 0)
		install, err = lockRuntimeFile(ctx, filepath.Join(r.rt, "install.lock"), true, true)
		if err != nil {
			return r.fail(err, retained)
		}
	}
	defer func() {
		_ = install.Close()
		if err == nil {
			_ = r.gc(ctx)
		}
	}()
	// Always re-evaluate after the cross-process lock; another daemon may have finished.
	pair, _, usable, selectErr := r.selected(false)
	if selectErr != nil {
		return r.fail(selectErr, false)
	}
	background := usable
	if pair.PairID == r.manager.lock.PairID(r.platform) && pair.LockDigest == r.manager.lock.LockDigest() && r.pairComplete(pair, true) {
		r.cleanDownloads()
		r.update(wire.AgentInstallStateReady, "", "", 0)
		return nil
	}
	state := wire.AgentInstallStatePreparing
	if usable {
		state = wire.AgentInstallStateUpdating
	} else if trigger == "repair" {
		state = wire.AgentInstallStateRepairing
	}
	r.update(state, "", "", 0)
	l := r.manager.lock
	switch r.platform {
	case "linux-x64", "linux-arm64", "darwin-x64", "darwin-arm64", "win-x64":
	default:
		return r.unsupported("arch", background)
	}
	if _, ok := l.Node.Platforms[r.platform]; !ok {
		return r.unsupported("not_verified", background)
	}
	if _, ok := l.Bundle.Platforms[r.platform]; !ok {
		return r.unsupported("not_verified", background)
	}
	if r.libcUnsupported(ctx) {
		return r.unsupported("libc", background)
	}
	// 不再要求真机门回执：可信由锁定清单里的哈希与签名保证，下载时逐字节校验。
	// 回执是发版前的人工检查记录；把它做成运行时硬闸，曾让一次漏填就在所有平台装不上 DeepSeek，
	// 已装好的旧版又被判不受支持，用户那边整个断掉。
	if trigger == "repair" && !retry {
		lastPath := filepath.Join(r.rt, "repairs", l.PairID(r.platform)+".json")
		var last time.Time
		raw, readErr := os.ReadFile(lastPath)
		if readErr == nil && json.Unmarshal(raw, &last) != nil {
			return r.fail(errors.New("invalid repair timestamp"), background)
		}
		if readErr != nil && !os.IsNotExist(readErr) {
			return r.fail(readErr, background)
		}
		if !last.IsZero() && r.now().Sub(last) < 24*time.Hour {
			reason := dshReasonInstall
			if r.manager.goos == "windows" {
				reason = wire.AgentInstallReasonBlocked
			}
			return r.fail(dshFail(reason, errors.New("automatic repair daily limit")), background)
		}
		if err := runtimeAtomicJSON(lastPath, r.now()); err != nil {
			return r.fail(err, background)
		}
	}
	nodeID := l.Node.Version + "-" + r.platform
	dshID := fmt.Sprintf("%s-r%d-%s", l.Version, l.Bundle.Revision, r.platform)
	node := r.findDir("node", nodeID, l.Node.Platforms[r.platform].SHA256)
	dsh := r.findDir("dsh", dshID, l.Bundle.Platforms[r.platform].SHA256)
	ctx, meter = runtimeTrackDownload(ctx, r.manager.lock.Version, &r.manager.mu, &r.snapshot)
	plan := r.planWithContext(ctx, node, dsh)
	if plan == nil {
		return r.unsupported("not_verified", background)
	}
	r.manager.mu.Lock()
	r.snapshot.Plan = plan
	r.progressBase = 0
	r.progressOffset = 0
	r.progressTotal = plan.DownloadBytes
	if dsh == "" {
		r.progressTotal += l.Bundle.Platforms[r.platform].UnpackedSize
	}
	r.snapshot.RetryAt = 0
	r.manager.mu.Unlock()
	free, err := r.free(r.rt)
	if err != nil {
		return r.fail(err, background)
	}
	if free < uint64(plan.DiskBytes) {
		r.update(r.failureState(background), wire.AgentInstallReasonDiskSpace, "", plan.DiskBytes)
		return dshFail(wire.AgentInstallReasonDiskSpace, syscall.ENOSPC)
	}
	staging, err := r.newStaging()
	if err != nil {
		return r.fail(err, background)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	nextNode := r.nextDir("node", nodeID)
	nextDSH := r.nextDir("dsh", dshID)
	if r.manager.goos == "windows" {
		actual := max(runtimePathLen(nextNode), runtimePathLen(nextDSH), runtimePathLen(filepath.Join(staging, "dsh")), runtimePathLen(filepath.Join(staging, "node"))) + 1 + l.Bundle.Platforms[r.platform].MaxRelPath
		if actual > 250 {
			return r.fail(dshFail(dshReasonInstall, fmt.Errorf("runtime path length %d exceeds 250", actual)), background)
		}
	}
	dl, err := r.client()
	if err != nil {
		return r.fail(err, background)
	}
	if retry {
		for _, a := range []string{l.Node.Platforms[r.platform].SHA256, l.Bundle.Platforms[r.platform].SHA256} {
			if err := dl.Reset(a); err != nil {
				return r.fail(err, background)
			}
		}
	}
	if node == "" {
		a := l.Node.Platforms[r.platform]
		r.manager.mu.Lock()
		r.progressOffset = a.Size - r.partialRemaining(a.SHA256, a.Size)
		r.manager.mu.Unlock()
		archive, err := dl.Download(ctx, runtimedl.Artifact{Path: l.NodePath(r.platform), SHA256: a.SHA256, Size: a.Size})
		if err != nil {
			return r.downloadFailure(err, dl, a.SHA256, background)
		}
		r.manager.mu.Lock()
		r.progressBase += a.Size - r.progressOffset
		r.manager.mu.Unlock()
		stage := filepath.Join(staging, "node")
		if err := unpackRuntime(archive, stage, r.manager.goos, runtimeUnpackNode, dshNodeFormat(r.manager.goos), 256<<20, 2); err != nil {
			return r.fail(dshFail(dshReasonIntegrity, err), background)
		}
		out, err := r.check(context.WithValue(ctx, runtimeInitialNodeCheckKey{}, true), stage, "", "")
		if err != nil {
			return r.checkFailure(err, background)
		}
		if strings.TrimPrefix(strings.TrimSpace(out), "v") != l.Node.Version {
			return r.fail(dshFail(dshReasonSelfCheck, errors.New("Node version differs from lock")), background)
		}
		complete, err := nodeRuntimeComplete(stage, r.manager.goos, a.SHA256)
		if err != nil {
			return r.fail(err, background)
		}
		if err := runtimeAtomicJSON(filepath.Join(stage, ".kite-complete"), complete); err != nil {
			return r.fail(err, background)
		}
		if err := r.commitDir(ctx, stage, nextNode); err != nil {
			return r.fail(dshFail(dshReasonSwitchFailed, err), background)
		}
		node = nextNode
	}
	if dsh == "" {
		a := l.Bundle.Platforms[r.platform]
		stage := filepath.Join(staging, "dsh")
		fromStore := false
		if idx, indexErr := r.index(ctx); indexErr == nil {
			if storeErr := r.installFromStore(ctx, stage, idx, a); storeErr == nil {
				fromStore = true
			} else {
				runtimeDownloadMode(ctx, wire.UpdateDownloadFull)
				zap.L().Warn("runtime store failed; downloading full bundle", zap.Error(storeErr))
				if err := os.RemoveAll(stage); err != nil {
					return r.fail(err, background)
				}
			}
		}
		if !fromStore {
			r.manager.mu.Lock()
			r.progressOffset = a.Size - r.partialRemaining(a.SHA256, a.Size)
			r.manager.mu.Unlock()
			archive, err := dl.Download(ctx, runtimedl.Artifact{Path: l.BundlePath(r.platform), SHA256: a.SHA256, Size: a.Size})
			if err != nil {
				return r.downloadFailure(err, dl, a.SHA256, background)
			}
			if err := unpackRuntime(archive, stage, r.manager.goos, runtimeUnpackAll, runtimeFormatTarGz, a.UnpackedSize, a.Files); err != nil {
				return r.fail(dshFail(dshReasonIntegrity, err), background)
			}
		}
		complete, err := verifyRuntimeBundle(stage, a)
		if err != nil {
			return r.fail(dshFail(dshReasonIntegrity, err), background)
		}
		home := filepath.Join(staging, "home")
		if err := os.MkdirAll(home, 0700); err != nil {
			return r.fail(err, background)
		}
		out, err := r.check(ctx, node, stage, home)
		if err != nil {
			if _, verifyErr := verifyRuntimeBundle(stage, a); verifyErr != nil {
				reason := dshReasonInstall
				if r.manager.goos == "windows" {
					reason = wire.AgentInstallReasonBlocked
				}
				return r.fail(dshFail(reason, errors.Join(err, verifyErr)), background)
			}
			return r.checkFailure(err, background)
		}
		if strings.TrimSpace(out) != l.Version {
			return r.fail(dshFail(dshReasonSelfCheck, errors.New("DeepSeek version differs from lock")), background)
		}
		if err := runtimeAtomicJSON(filepath.Join(stage, ".kite-complete"), complete); err != nil {
			return r.fail(err, background)
		}
		if err := r.commitDir(ctx, stage, nextDSH); err != nil {
			return r.fail(dshFail(dshReasonSwitchFailed, err), background)
		}
		dsh = nextDSH
	}
	pair = runtimePairRecord{PairID: l.PairID(r.platform), NodeDir: node, DSHDir: dsh, NodeVersion: l.Node.Version, DSHVersion: l.Version, LockDigest: l.LockDigest(), InstalledAt: r.now()}
	if err := r.commitPair(ctx, pair); err != nil {
		return r.fail(dshFail(dshReasonSwitchFailed, err), background)
	}
	meter.persist(r.manager.root)
	r.manager.mu.Lock()
	r.snapshot.Progress = &wire.AgentInstallProgress{DoneBytes: r.progressTotal, TotalBytes: r.progressTotal}
	r.manager.mu.Unlock()
	r.cleanDownloads()
	r.update(wire.AgentInstallStateReady, "", "", 0)
	return nil
}

// retryPending 说明后台是否已排好一次续下。
func (r *dshRuntime) retryPending() bool {
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	return r.retryTimer != nil
}

// markReported 登记一个请求编号的终态；该编号已经回报过则返回 false。
func (r *dshRuntime) markReported(requestID string) bool {
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	if _, done := r.reported[requestID]; done {
		return false
	}
	if r.reported == nil {
		r.reported = make(map[string]struct{})
	}
	if len(r.reportedOrder) >= maxReportedInstallRequests {
		delete(r.reported, r.reportedOrder[0])
		r.reportedOrder = r.reportedOrder[1:]
	}
	r.reported[requestID] = struct{}{}
	r.reportedOrder = append(r.reportedOrder, requestID)
	return true
}

// cleanDownloads 在装好之后删掉这一版的下载临时文件（安装包本体已经解开，留着只占磁盘）。
// 失败的安装不会走到这里，续传所需的部分文件因此保留；删不掉的留给下一次 GC。
func (r *dshRuntime) cleanDownloads() {
	l := r.manager.lock
	for _, a := range []string{l.Node.Platforms[r.platform].SHA256, l.Bundle.Platforms[r.platform].SHA256} {
		if a == "" {
			continue
		}
		part := filepath.Join(r.rt, ".dl", strings.ToLower(a)+".part")
		_ = r.remove(part)
		_ = r.remove(part + ".meta")
	}
}

// backgroundInstall 是后台续下的入口：装好之后通知上层重探并读取可选模型。
func (r *dshRuntime) backgroundInstall(ctx context.Context, requestID, trigger string) {
	if err := r.install(ctx, requestID, trigger, false); err != nil {
		return
	}
	r.manager.mu.Lock()
	cb := r.afterReady
	r.manager.mu.Unlock()
	if cb != nil {
		cb()
	}
}
func dshInstallReasonOfOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return dshInstallReasonOf(err)
}
func (r *dshRuntime) failureState(usable bool) string {
	if usable {
		return wire.AgentInstallStateUpdateFailed
	}
	return wire.AgentInstallStateFailed
}
func (r *dshRuntime) fail(err error, usable bool) error {
	reason := dshInstallReasonOf(err)
	var dlerr *runtimedl.Error
	if errors.As(err, &dlerr) {
		reason = dlerr.Reason
		if reason == wire.AgentInstallReasonIntegrity {
			r.manager.mu.Lock()
			alert := r.integrityAlert
			r.manager.mu.Unlock()
			if alert != nil {
				alert(dlerr)
			}
		}
	}
	if errors.Is(err, syscall.ENOSPC) {
		reason = wire.AgentInstallReasonDiskSpace
	}
	if runtimeSecurityFailure(r.manager.goos, err) {
		reason = wire.AgentInstallReasonBlocked
	}
	need := int64(0)
	if reason == wire.AgentInstallReasonDiskSpace {
		if p := r.info().Plan; p != nil {
			need = p.DiskBytes
		}
	}
	r.update(r.failureState(usable), reason, "", need)
	return dshFail(reason, err)
}
func (r *dshRuntime) unsupported(platform string, usable bool) error {
	r.update(r.failureState(usable), wire.AgentInstallReasonUnsupported, platform, 0)
	return dshFail(wire.AgentInstallReasonUnsupported, errors.New(platform))
}
func (r *dshRuntime) downloadFailure(err error, dl runtimedl.Client, digest string, usable bool) error {
	next, nextErr := dl.NextRetry(digest)
	r.manager.mu.Lock()
	if nextErr == nil && !next.IsZero() {
		r.snapshot.RetryAt = next.UnixMilli()
	}
	r.manager.mu.Unlock()
	return r.fail(err, usable)
}
func (r *dshRuntime) checkFailure(err error, usable bool) error {
	if runtimeOSTooOld(r.manager.goos, err) {
		return r.unsupported("os_too_old", usable)
	}
	return r.fail(dshFail(dshReasonSelfCheck, err), usable)
}
func (r *dshRuntime) findDir(kind, id, digest string) string {
	entries, _ := os.ReadDir(filepath.Join(r.rt, kind))
	best := ""
	generation := 0
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), id+"-g") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), id+"-g"))
		dir := filepath.Join(r.rt, kind, e.Name())
		if err == nil && n > generation && checkRuntimeComplete(dir, digest, true) {
			best = dir
			generation = n
		}
	}
	return best
}
func (r *dshRuntime) nextDir(kind, id string) string {
	entries, _ := os.ReadDir(filepath.Join(r.rt, kind))
	generation := 0
	for _, e := range entries {
		if n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), id+"-g")); strings.HasPrefix(e.Name(), id+"-g") && err == nil && n > generation {
			generation = n
		}
	}
	return filepath.Join(r.rt, kind, fmt.Sprintf("%s-g%d", id, generation+1))
}
func (r *dshRuntime) newStaging() (string, error) {
	base := filepath.Join(r.rt, ".st")
	if err := os.RemoveAll(base); err != nil {
		return "", err
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	var token [4]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	dir := filepath.Join(base, hex.EncodeToString(token[:]))
	return dir, os.Mkdir(dir, 0700)
}
func runtimePathLen(s string) int { return len(utf16.Encode([]rune(s))) }
func (r *dshRuntime) commitDir(ctx context.Context, stage, final string) error {
	lock, err := lockRuntimeFile(ctx, filepath.Join(r.rt, ".lock"), true, true)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if r.beforeCommit != nil {
		if err := r.beforeCommit(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(final), 0700); err != nil {
		return err
	}
	for attempt := 0; attempt < 5; attempt++ {
		err = r.rename(stage, final)
		if err == nil {
			return nil
		}
		if r.manager.goos != "windows" {
			break
		}
		if attempt < 4 {
			if err := r.sleep(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return err
}

type runtimePrevious struct {
	PairID     string    `json:"pairId"`
	SwitchedAt time.Time `json:"switchedAt"`
}

func (r *dshRuntime) commitPair(ctx context.Context, pair runtimePairRecord) error {
	lock, err := lockRuntimeFile(ctx, filepath.Join(r.rt, ".lock"), true, true)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	current, err := os.ReadFile(filepath.Join(r.rt, "current"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if r.beforeCommit != nil {
		if err := r.beforeCommit(); err != nil {
			return err
		}
	}
	if err := r.writePair(pair); err != nil {
		return err
	}
	if old := strings.TrimSpace(string(current)); old != "" && old != pair.PairID {
		if err := runtimeAtomicJSON(filepath.Join(r.rt, "prev"), runtimePrevious{PairID: old, SwitchedAt: r.now()}); err != nil {
			return err
		}
	}
	return runtimeAtomicWrite(filepath.Join(r.rt, "current"), []byte(pair.PairID+"\n"))
}
func runtimeAtomicJSON(name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return runtimeAtomicWrite(name, raw)
}
func runtimeAtomicWrite(name string, raw []byte) error {
	return runtimeAtomicWriteWithHook(name, raw, nil)
}
func runtimeAtomicWriteWithHook(name string, raw []byte, beforeSync func() error) error {
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(name), ".runtime-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer func() { _ = os.Remove(temp) }()
	if _, err = f.Write(raw); err == nil && beforeSync != nil {
		err = beforeSync()
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := os.Rename(temp, name); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(name)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// stagingLaunch uses the official N3 command/marker lifetime contract.
// This constructor performs zero pair/marker I/O and never requests runtime keys.
func stagingLaunch(nodeDir, dshDir string) managedLaunch {
	launch := managedLaunch{Exe: runtimeNodeExe(nodeDir, runtime.GOOS), NodeDir: nodeDir, DSHDir: dshDir, Source: dshSourceStaging}
	if dshDir != "" {
		launch.Prefix = []string{runtimeDSHEntry(dshDir)}
	}
	return launch
}
func (r *dshRuntime) selfCheck(ctx context.Context, node, dsh, home string) (string, error) {
	timeout := 10 * time.Second
	if initial, _ := ctx.Value(runtimeInitialNodeCheckKey{}).(bool); initial && dsh == "" {
		timeout = runtimeInitialNodeCheckTimeout
	}
	args := []string{"-e", "process.stdout.write(process.version)"}
	if dsh != "" {
		timeout = 60 * time.Second
		args = []string{"--version"}
	}
	ctx, cancel := r.withTimeout(ctx, timeout)
	defer cancel()
	cmd, err := stagingLaunch(node, dsh).command(ctx, args...)
	if err != nil {
		return "", err
	}
	if home != "" {
		env := cmd.Cmd.Env
		if env == nil {
			env = os.Environ()
		}
		cmd.Cmd.Env = nil
		for _, e := range env {
			if !strings.HasPrefix(strings.ToUpper(e), "DSH_HOME=") {
				cmd.Cmd.Env = append(cmd.Cmd.Env, e)
			}
		}
		// N3 filters managed paths at Start; preserve this isolated staging home
		// through its explicit last-appended environment contract.
		cmd.ephemeralEnv = append(cmd.ephemeralEnv, "DSH_HOME="+home)
	}
	out, err := cmd.Output()
	return string(out), err
}

func (r *dshRuntime) writePair(pair runtimePairRecord) error {
	raw, err := json.Marshal(pair)
	if err != nil {
		return err
	}
	return runtimeAtomicWriteWithHook(filepath.Join(r.rt, "pairs", pair.PairID+".json"), raw, r.beforeRecordSync)
}
func (r *dshRuntime) withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	timer := r.after(d, cancel)
	return ctx, func() { timer.Stop(); cancel() }
}

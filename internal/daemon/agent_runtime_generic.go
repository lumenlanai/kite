package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

// 安装表里非 DSH 那几家的通用安装流水线。
//
// DSH 保留它自己的 node + bundle 配对安装（dsh_runtime_install.go）：那是「一个入口 + 它自己那份 Node」
// 的复合体，与「一家一个归档 / 一棵 npm 依赖树」不是同一种形态，硬合成一条会把已经稳定跑了一年的
// 升级、回收、标记生命周期全部重写。这里只新增通用形态，DSH 的行为一个字节都不动。
//
// 状态词表与原因码沿用 internal/wire/agent_install.go：daemon 是安装事实的唯一来源，
// relay 只透传，界面按码查文案。

// agentVendorRuntime 是「一家非 DSH 的受管安装」的全部本机事实。
type agentVendorRuntime struct {
	vendor string
	root   string
	lock   agents.Lock
	spec   agentInstallSpec
	goos   string
	now    func() time.Time
	free   func(string) (uint64, error)

	newDownload runtimedl.Constructor
	download    runtimedl.Client
	after       func(time.Duration, func()) runtimeTimer
	// nodeFrom 给出自带 Node 的锁定记录（版本、各平台归档与 CDN 源）；生产 = 编译进的 DSH 锁定。
	nodeFrom func() (agents.Lock, error)

	// single 串行化同一家在本进程内的安装；跨进程由 root/install.lock 守。
	single sync.Mutex

	// mu 保护下面的进度与状态；所有读都要经过 snapshotInfo()。
	mu         sync.Mutex
	snapshot   runtimeInstallSnapshot
	onChange   func()
	result     func(wire.AgentInstallResult)
	afterReady func()

	retryTimer    runtimeTimer
	retryRequest  string
	retryTrigger  string
	lifetime      context.Context
	upgradeQueued bool
	repairPending bool

	progressBase   int64
	progressOffset int64
	progressTotal  int64
	downloadRetry  bool

	reported      map[string]struct{}
	reportedOrder []string
}

const maxReportedVendorInstalls = 256

func managedVendorDirName(vendor string) string {
	vendor = wire.VendorOf(vendor)
	if isSelfRuntime(vendor) {
		return agentRows[vendor].self.dirName
	}
	return vendor
}

// agentsBaseDir 是自管前缀的根（各家再往下分目录）；KITE_DAEMON_AGENTS_DIR 覆盖它（测试与真机门用）。
func agentsBaseDir(getenv func(string) string, goos, home string) string {
	if dir := strings.TrimSpace(getenv(dshAgentsDirEnv)); dir != "" {
		// 历史变量名指向的是 DSH 自己的目录；它仍是 <base>/dsh。
		base := filepath.Dir(dir)
		runtimePath := filepath.Join(base, selfRuntimeDir())
		if filepath.Clean(dir) == runtimePath {
			return base
		}
		return dir
	}
	return filepath.Dir(dshAgentsRoot(getenv, goos, home))
}

// managedVendorRoot 返回一家受管安装的目录：<base>/<vendor>。
func managedVendorRoot(vendor string) (string, bool) {
	base := agentsBaseDir(os.Getenv, runtime.GOOS, homeDir())
	if base == "" || base == "." {
		return "", false
	}
	return filepath.Join(base, managedVendorDirName(vendor)), true
}

func managedMarkerPath(vendor string) (string, bool) {
	root, ok := managedVendorRoot(vendor)
	if !ok {
		return "", false
	}
	return filepath.Join(root, ".managed"), true
}

// hasManagedMarker 报告用户在这台电脑上对某一家点过安装（受管标记只在装好之后写）。
func hasManagedMarker(vendor string) bool {
	path, ok := managedMarkerPath(vendor)
	if !ok {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

var (
	agentVendorMu       sync.Mutex
	agentVendorRuntimes = map[string]*agentVendorRuntime{}
)

// agentRuntimeFor 返回一家非 DSH 受管安装的运行时；不在安装表里时返回 nil。
//
// 缓存按「厂商 + 前缀根」两个键：同一进程里测试会把 KITE_DAEMON_AGENTS_DIR 指到不同隔离目录，
// 只按厂商缓存会让后一个测试拿到前一个测试的根。生产里根不会变，等价于每家一个单例。
func agentRuntimeFor(vendor string) *agentVendorRuntime {
	vendor = wire.VendorOf(vendor)
	if isSelfRuntime(vendor) {
		return nil
	}
	lock, ok := agents.Lookup(vendor)
	if !ok {
		return nil
	}
	root, ok := managedVendorRoot(vendor)
	if !ok || root == "" {
		return nil
	}
	key := vendor + "\x00" + root
	agentVendorMu.Lock()
	defer agentVendorMu.Unlock()
	if r, ok := agentVendorRuntimes[key]; ok {
		return r
	}
	// poll-ok: 构造器只注入可替换计时器，不起定时任务；安装截止/退避到期才用 r.after。
	r := newAgentVendorRuntime(vendor, lock, root)
	agentVendorRuntimes[key] = r
	return r
}

func newAgentVendorRuntime(vendor string, lock agents.Lock, root string) *agentVendorRuntime {
	// poll-ok: 主信号是安装截止、退避到期与进程退出；构造器只注入可替换时钟。
	r := &agentVendorRuntime{
		vendor: vendor, root: root, lock: lock, spec: agentInstallSpecFor(vendor),
		goos: runtime.GOOS, now: time.Now, free: runtimeFreeBytes, newDownload: runtimedl.New, nodeFrom: agents.DSH,
		// poll-ok: 主信号是安装截止与退避到期；计时器只在 armRetry / withTimeout 里按到期触发。
		after: func(d time.Duration, f func()) runtimeTimer { return time.AfterFunc(d, f) },
	}
	r.snapshot.State = wire.AgentInstallStateAbsent
	r.snapshot.Plan = r.plan()
	// ready 只在「点过安装（受管标记在）且有可用版本」时成立：目录在而标记不在（例如提交后写标记失败），
	// 这台电脑用的仍是用户自己装的那份，不能报成已由云鸢装好。
	if _, _, ok := r.selected(); ok && r.hasMarker() {
		r.snapshot.State = wire.AgentInstallStateReady
		r.snapshot.Download = runtimeLastDownload(r.root, r.lock.Version)
	}
	return r
}

func (r *agentVendorRuntime) markerPath() string { return filepath.Join(r.root, ".managed") }

// hasMarker 报告这一家在这台电脑上点过安装（受管标记只在装好之后写）。
func (r *agentVendorRuntime) hasMarker() bool {
	st, err := os.Stat(r.markerPath())
	return err == nil && st.Mode().IsRegular()
}

// ensureMarker 补齐受管标记：已提交的版本目录在、标记却没写成时，下一次安装（含幂等快路径）负责补上。
func (r *agentVendorRuntime) ensureMarker() error {
	if r.hasMarker() {
		return nil
	}
	return runtimeAtomicJSON(r.markerPath(), map[string]any{"vendor": r.vendor, "version": r.lock.Version, "managedAt": r.now().UTC()})
}

// managedUsable 报告受管那份此刻能不能用：标记在、且有不低于 minVersion 的版本目录（只核文件在且大小对，
// 不逐字节算摘要——它在每次启动与探测前都会被问到）。用不了就照旧用电脑上自己装的那份。
func (r *agentVendorRuntime) managedUsable() bool {
	if !r.hasMarker() {
		return false
	}
	for _, name := range r.versionDirs() {
		v := vendorDirVersion(name)
		if r.lock.MinVersion != "" && semver.Compare("v"+v, "v"+r.lock.MinVersion) < 0 {
			continue
		}
		if vendorDirComplete(r.dirFor(name), "", false) {
			return true
		}
	}
	return false
}

func (r *agentVendorRuntime) platform() string { return runtimePlatform(r.goos, runtime.GOARCH) }

// 版本目录按「版本 + 代」命名：第一代就是 <version>，同一版本因损坏而重装的后续各代是 <version>+g<N>
// （semver 的构建元数据，比较版本时被忽略）。重装永远落到新的一代，绝不覆盖、也不就地改写在用的那一代；
// 旧的一代在没有进程引用之后才回收。
var vendorDirGenerationSuffix = regexp.MustCompile(`^(.+)\+g([0-9]+)$`)

func vendorDirVersion(name string) string {
	if m := vendorDirGenerationSuffix.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return name
}

// vendorDirGeneration 返回目录名里的代；0 = 不是我们写的代（例如 +g1、+g0），不认。
func vendorDirGeneration(name string) int {
	m := vendorDirGenerationSuffix.FindStringSubmatch(name)
	if m == nil {
		return 1
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n < 2 {
		return 0
	}
	return n
}

func vendorDirName(version string, generation int) string {
	if generation <= 1 {
		return version
	}
	return version + "+g" + strconv.Itoa(generation)
}

// versionDirs 列出版本目录名：版本从高到低，同一版本里代从新到旧。
func (r *agentVendorRuntime) versionDirs() []string {
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !semver.IsValid("v"+e.Name()) || vendorDirGeneration(e.Name()) == 0 {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Slice(out, func(i, j int) bool {
		if c := semver.Compare("v"+vendorDirVersion(out[i]), "v"+vendorDirVersion(out[j])); c != 0 {
			return c > 0
		}
		return vendorDirGeneration(out[i]) > vendorDirGeneration(out[j])
	})
	return out
}

func (r *agentVendorRuntime) dirFor(name string) string { return filepath.Join(r.root, name) }

// bestDir 返回某个版本最新的完整一代。
func (r *agentVendorRuntime) bestDir(version, digest string, full bool) (string, bool) {
	for _, name := range r.versionDirs() {
		if vendorDirVersion(name) == version && vendorDirComplete(r.dirFor(name), digest, full) {
			return r.dirFor(name), true
		}
	}
	return "", false
}

// nextDir 是某个版本下一代的目录（比已有的任何一代都新，完整与否都算）。
func (r *agentVendorRuntime) nextDir(version string) string {
	generation := 0
	for _, name := range r.versionDirs() {
		if vendorDirVersion(name) == version {
			generation = max(generation, vendorDirGeneration(name))
		}
	}
	return r.dirFor(vendorDirName(version, generation+1))
}

// selected 返回当前可用的受管版本目录：版本不低于 minVersion、完整标记自洽的最高一版。
func (r *agentVendorRuntime) selected() (dir, version string, ok bool) {
	for _, name := range r.versionDirs() {
		v := vendorDirVersion(name)
		if r.lock.MinVersion != "" && semver.Compare("v"+v, "v"+r.lock.MinVersion) < 0 {
			continue
		}
		d := r.dirFor(name)
		if vendorDirComplete(d, "", true) {
			return d, v, true
		}
	}
	return "", "", false
}

// expectedDigest 是「这一版装对了没有」的判据：archive 是归档 sha256，
// npm_tree 是依赖树锁定的 sha256（没有单一归档可以核）。
func (r *agentVendorRuntime) expectedDigest() string {
	if r.lock.KindName() == agents.KindNPMTree {
		if len(r.lock.Lockfile) == 0 {
			return ""
		}
		sum := sha256.Sum256(r.lock.Lockfile)
		return hex.EncodeToString(sum[:])
	}
	a, ok := r.archive()
	if !ok {
		return ""
	}
	return a.SHA256
}

func (r *agentVendorRuntime) lockedDir() (string, bool) {
	digest := r.expectedDigest()
	if digest == "" {
		return "", false
	}
	return r.bestDir(r.lock.Version, digest, true)
}

func (r *agentVendorRuntime) archive() (agents.Artifact, bool) {
	a, ok := r.lock.Archive[r.platform()]
	if !ok {
		return agents.Artifact{}, false
	}
	return a, true
}

// plan 是预览用的下载与磁盘预算。通用归档没有 manifest 里的 unpackedSize，
// 磁盘按压缩包大小的 5 倍估（tar.gz 的常见展开比），宁可多留余量也不在解包到一半时爆盘。
func (r *agentVendorRuntime) plan() *wire.AgentInstallPlan {
	if r.lock.KindName() == agents.KindNPMTree {
		return r.planNPM()
	}
	a, ok := r.archive()
	if !ok {
		return nil
	}
	bytes := a.Size
	if remaining := r.partialRemaining(a.SHA256, a.Size); remaining < a.Size {
		bytes = remaining
	}
	return &wire.AgentInstallPlan{DownloadBytes: bytes, DiskBytes: bytes + a.Size*5}
}

func (r *agentVendorRuntime) partialRemaining(digest string, size int64) int64 {
	name := filepath.Join(r.root, ".dl", strings.ToLower(digest)+".part")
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
	return size - st.Size()
}

func (r *agentVendorRuntime) update(state, reason, platform string, need int64) {
	r.mu.Lock()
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
	r.mu.Unlock()
	r.notify()
}

func (r *agentVendorRuntime) snapshotInfo() runtimeInstallSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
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

func (r *agentVendorRuntime) notify() {
	r.mu.Lock()
	fn := r.onChange
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// apply 把这一家的安装事实写进一条 AgentInfo（探测结果与安装中的增量上报共用）。
func (r *agentVendorRuntime) apply(info *wire.AgentInfo) {
	s := r.snapshotInfo()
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

func (r *agentVendorRuntime) installReason(err error) string {
	var dl *runtimedl.Error
	if errors.As(err, &dl) {
		return dl.Reason
	}
	if errors.Is(err, syscall.ENOSPC) {
		return wire.AgentInstallReasonDiskSpace
	}
	if errors.Is(err, os.ErrPermission) {
		return wire.AgentInstallReasonPermission
	}
	var ie *dshInstallError
	if errors.As(err, &ie) {
		return ie.reason
	}
	if runtimeSecurityFailure(r.goos, err) {
		return wire.AgentInstallReasonBlocked
	}
	return wire.AgentInstallReasonInstall
}

func vendorInstallReasonOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	var dl *runtimedl.Error
	if errors.As(err, &dl) {
		return dl.Reason
	}
	if errors.Is(err, syscall.ENOSPC) {
		return wire.AgentInstallReasonDiskSpace
	}
	if errors.Is(err, os.ErrPermission) {
		return wire.AgentInstallReasonPermission
	}
	var ie *dshInstallError
	if errors.As(err, &ie) {
		return ie.reason
	}
	return wire.AgentInstallReasonInstall
}

func (r *agentVendorRuntime) failureState(usable bool) string {
	if usable {
		return wire.AgentInstallStateUpdateFailed
	}
	return wire.AgentInstallStateFailed
}

func (r *agentVendorRuntime) fail(err error, usable bool) error {
	reason := r.installReason(err)
	var dl *runtimedl.Error
	if errors.As(err, &dl) {
		// 完整性失败要显式记下来，便于运维核对镜像是否被改动；审计由上层结果帧带出。
		reason = dl.Reason
	}
	need := int64(0)
	if reason == wire.AgentInstallReasonDiskSpace {
		if p := r.snapshotInfo().Plan; p != nil {
			need = p.DiskBytes
		}
	}
	r.update(r.failureState(usable), reason, "", need)
	return dshFail(reason, err)
}

func (r *agentVendorRuntime) unsupported(platform string, usable bool) error {
	r.update(r.failureState(usable), wire.AgentInstallReasonUnsupported, platform, 0)
	return dshFail(wire.AgentInstallReasonUnsupported, errors.New(platform))
}

func (r *agentVendorRuntime) withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	timer := r.after(d, cancel)
	return ctx, func() { timer.Stop(); cancel() }
}

func (r *agentVendorRuntime) client() (runtimedl.Client, error) {
	if err := runtimeRemoteBlocked(); err != nil {
		return nil, err
	}
	if r.download != nil {
		return r.download, nil
	}
	source, err := r.lock.SourceURL(daemonUpdateChannel().RuntimeMirror)
	if err != nil {
		return nil, dshFail(err.Error(), err)
	}
	dl, err := r.newDownload(runtimedl.Options{
		Source:          source,
		DownloadDir:     filepath.Join(r.root, ".dl"),
		AttemptStateDir: r.root,
		Now:             r.now,
		AllowedHosts:    r.lock.Hosts,
		OnProgress: func(p runtimedl.Progress) {
			r.mu.Lock()
			r.snapshot.Progress = &wire.AgentInstallProgress{DoneBytes: r.progressBase + max(0, p.Received-r.progressOffset), TotalBytes: r.progressTotal}
			r.mu.Unlock()
			r.notify()
		},
	})
	if err != nil {
		return nil, err
	}
	r.download = dl
	return dl, nil
}

// install 是把锁定版本装进受管前缀的唯一入口。幂等：已装好直接成功（并补齐受管标记），重复请求不起第二份。
func (r *agentVendorRuntime) install(ctx context.Context, requestID, trigger string, retry bool) (err error) {
	ctx, cancel := r.withTimeout(ctx, 4*time.Hour)
	defer cancel()
	if requestID == "" {
		requestID = uuid.NewString()
	}
	started := r.now()
	r.single.Lock()
	defer r.single.Unlock()
	var meter *runtimeDownloadMeter
	defer func() {
		r.mu.Lock()
		cb := r.result
		r.mu.Unlock()
		if err != nil {
			r.armRetry(requestID, trigger)
		}
		var downloaded int64
		if meter != nil {
			downloaded = meter.current().Bytes

		}
		if cb != nil && !(err != nil && r.retryPending()) && r.markReported(requestID) {
			cb(wire.AgentInstallResult{Agent: r.vendor, RequestID: requestID, Trigger: trigger, OK: err == nil, Reason: vendorInstallReasonOrEmpty(err), Bytes: downloaded, Millis: r.now().Sub(started).Milliseconds()})
		}
	}()
	if err := os.MkdirAll(r.root, 0700); err != nil {
		return r.fail(err, false)
	}
	install, err := lockRuntimeFile(ctx, filepath.Join(r.root, "install.lock"), true, false)
	if err != nil {
		return r.fail(err, false)
	}
	if install == nil {
		_, _, retained := r.selected()
		waiting := wire.AgentInstallStatePreparing
		if retained {
			waiting = wire.AgentInstallStateUpdating
		}
		r.update(waiting, "", "", 0)
		install, err = lockRuntimeFile(ctx, filepath.Join(r.root, "install.lock"), true, true)
		if err != nil {
			return r.fail(err, retained)
		}
	}
	defer func() { _ = install.Close() }()
	if _, ok := r.lockedDir(); ok {
		// 幂等快路径：锁定版本已经完整在盘上。上一次可能是「目录提交了、标记没写成」，这里补齐，
		// 否则会回成功、实际用的却仍是用户自己装的那份。
		if err := r.ensureMarker(); err != nil {
			return r.fail(err, true)
		}
		r.cleanDownloads()
		r.collect(ctx)
		r.update(wire.AgentInstallStateReady, "", "", 0)
		r.flushUpgrade()
		return nil
	}
	_, _, usable := r.selected()
	state := wire.AgentInstallStatePreparing
	if usable {
		state = wire.AgentInstallStateUpdating
	}
	if trigger == "repair" {
		state = wire.AgentInstallStateRepairing
	}
	ctx, meter = runtimeTrackDownload(ctx, r.lock.Version, &r.mu, &r.snapshot)
	r.update(state, "", "", 0)
	if r.lock.KindName() == agents.KindNPMTree {
		r.downloadRetry = retry
		return r.installNPMTree(ctx, usable)
	}
	a, ok := r.archive()
	if !ok {
		return r.unsupported("not_verified", usable)
	}
	entry, ok := r.lock.EntryPath(r.platform())
	if !ok {
		return r.unsupported("not_verified", usable)
	}
	plan := r.plan()
	if plan == nil {
		return r.unsupported("not_verified", usable)
	}
	r.mu.Lock()
	r.snapshot.Plan = plan
	r.progressBase, r.progressOffset, r.progressTotal = 0, 0, a.Size
	r.mu.Unlock()
	if err := r.precheckDisk(plan, usable); err != nil {
		return err
	}
	dl, err := r.client()
	if err != nil {
		return r.fail(err, usable)
	}
	if retry {
		if err := dl.Reset(a.SHA256); err != nil {
			return r.fail(err, usable)
		}
	}
	staging, err := r.newStaging()
	if err != nil {
		return r.fail(err, usable)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	r.mu.Lock()
	r.progressOffset = a.Size - r.partialRemaining(a.SHA256, a.Size)
	r.mu.Unlock()
	archive, err := dl.Download(ctx, runtimedl.Artifact{Path: a.File, SHA256: a.SHA256, Size: a.Size})
	if err != nil {
		r.noteRetry(err, dl, a.SHA256)
		return r.fail(err, usable)
	}
	r.mu.Lock()
	r.progressBase += a.Size - r.progressOffset
	r.mu.Unlock()
	if err := r.unpack(archive, staging, entry); err != nil {
		return r.fail(dshFail(wire.AgentInstallReasonIntegrity, err), usable)
	}
	out, err := r.selfCheck(ctx, staging)
	if err != nil {
		return r.fail(err, usable)
	}
	got, ok := r.lock.VersionFromSelfCheck(out)
	if !ok || got != r.lock.Version {
		return r.fail(dshFail(wire.AgentInstallReasonSelfCheck, fmt.Errorf("%s: --version printed %q, lock says %q", r.vendor, strings.TrimSpace(out), r.lock.Version)), usable)
	}
	if err := r.finish(ctx, staging, entry, a.SHA256, usable); err != nil {
		return err
	}
	r.mu.Lock()
	r.snapshot.Progress = &wire.AgentInstallProgress{DoneBytes: r.progressTotal, TotalBytes: r.progressTotal}
	r.mu.Unlock()
	r.cleanDownloads()
	r.update(wire.AgentInstallStateReady, "", "", 0)
	r.flushUpgrade()
	return nil
}

// precheckDisk 在下载之前核对磁盘：不够就直接回 disk_space（附需要的字节数），不在解包到一半时爆盘。
func (r *agentVendorRuntime) precheckDisk(plan *wire.AgentInstallPlan, usable bool) error {
	free, err := r.free(r.root)
	if err != nil {
		return r.fail(err, usable)
	}
	if free < uint64(plan.DiskBytes) {
		r.update(r.failureState(usable), wire.AgentInstallReasonDiskSpace, "", plan.DiskBytes)
		return dshFail(wire.AgentInstallReasonDiskSpace, syscall.ENOSPC)
	}
	return nil
}

// finish 写完整标记、按代提交（同一把运行时锁里回收无引用的旧版本），再写受管标记。
func (r *agentVendorRuntime) finish(ctx context.Context, staging, entry, digest string, usable bool) error {
	complete, err := r.completeMarker(staging, entry, digest)
	if err != nil {
		return r.fail(err, usable)
	}
	if err := runtimeAtomicJSON(filepath.Join(staging, ".kite-complete"), complete); err != nil {
		return r.fail(err, usable)
	}
	if _, err := r.commit(ctx, staging, r.lock.Version); err != nil {
		return r.fail(dshFail(wire.AgentInstallReasonSwitch, err), usable)
	}
	if err := r.ensureMarker(); err != nil {
		return r.fail(err, true)
	}
	if meter, _ := ctx.Value(runtimeDownloadKey{}).(*runtimeDownloadMeter); meter != nil {
		meter.persist(r.root)
	}
	return nil
}

func (r *agentVendorRuntime) noteRetry(err error, dl runtimedl.Client, digest string) {
	next, nextErr := dl.NextRetry(digest)
	r.mu.Lock()
	defer r.mu.Unlock()
	if nextErr == nil && !next.IsZero() {
		r.snapshot.RetryAt = next.UnixMilli()
	}
}

// unpack 按锁定文件名判格式：下载缓存交回来的是 <sha256>.part，它的后缀说明不了任何事。
func (r *agentVendorRuntime) unpack(archive, staging, entry string) error {
	a, _ := r.archive()
	budget := a.Size*20 + 256<<20
	if format := runtimeArchiveFormat(a.File); format != "" {
		if err := unpackRuntime(archive, staging, r.goos, runtimeUnpackAll, format, budget, 200000); err != nil {
			return err
		}
	} else {
		// 单文件发布物：原样放到入口路径，补上可执行位。
		dest := filepath.Join(staging, filepath.FromSlash(entry))
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		src, err := os.Open(archive) //nolint:gosec // 路径来自本次安装自己建的下载目录
		if err != nil {
			return err
		}
		defer func() { _ = src.Close() }()
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, src); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
	}
	if r.goos != "windows" {
		if err := os.Chmod(filepath.Join(staging, filepath.FromSlash(entry)), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (r *agentVendorRuntime) completeMarker(dir, entry, digest string) (runtimeComplete, error) {
	name := filepath.ToSlash(entry)
	hash, size, err := runtimeHashFile(filepath.Join(dir, filepath.FromSlash(entry)))
	if err != nil {
		return runtimeComplete{}, err
	}
	return runtimeComplete{ArchiveSHA256: digest, Files: []runtimeManifestFile{{Path: name, SHA256: hash, Size: size}}}, nil
}

// selfCheck 用隔离的 HOME 跑一次 --version：既不读用户的配置，也不在用户目录里留下任何东西。
func (r *agentVendorRuntime) selfCheck(ctx context.Context, dir string) (string, error) {
	entry, ok := r.lock.EntryPath(r.platform())
	if !ok {
		return "", errors.New("missing entry")
	}
	ctx, cancel := r.withTimeout(ctx, 60*time.Second)
	defer cancel()
	args := r.lock.SelfCheckArgs()
	if len(r.spec.VersionArgs) > 0 {
		args = r.spec.VersionArgs
	}
	bin := filepath.Join(dir, filepath.FromSlash(entry))
	if r.lock.KindName() == agents.KindNPMTree {
		node, err := r.nodeRuntime(ctx, false)
		if err != nil {
			return "", dshFail(wire.AgentInstallReasonRuntime, err)
		}
		args = append([]string{bin}, args...)
		bin = runtimeNodeExe(node, r.goos)
	}
	cmd := newSysCmd(ctx, bin, args...)
	home := filepath.Join(dir, ".selfcheck-home")
	if err := os.MkdirAll(home, 0700); err != nil {
		return "", dshFail(wire.AgentInstallReasonSelfCheck, err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	cmd.Env = selfCheckEnv(os.Environ(), home, r.spec.Env)
	out, err := cmd.Output()
	if err != nil {
		if runtimeOSTooOld(r.goos, err) {
			return "", dshFail(wire.AgentInstallReasonUnsupported, err)
		}
		return "", dshFail(wire.AgentInstallReasonSelfCheck, err)
	}
	return string(out), nil
}

// selfCheckEnv 把 HOME / USERPROFILE 指到隔离目录，其余变量原样保留（代理、语言、证书都在里面）。
func selfCheckEnv(env []string, home string, extra []string) []string {
	out := make([]string, 0, len(env)+len(extra)+2)
	for _, e := range env {
		upper := strings.ToUpper(e)
		if strings.HasPrefix(upper, "HOME=") || strings.HasPrefix(upper, "USERPROFILE=") || strings.HasPrefix(upper, "DSH_HOME=") {
			continue
		}
		out = append(out, e)
	}
	out = append(out, "HOME="+home, "USERPROFILE="+home)
	out = append(out, extra...)
	return out
}

func (r *agentVendorRuntime) newStaging() (string, error) {
	base := filepath.Join(r.root, ".st")
	if err := os.RemoveAll(base); err != nil {
		return "", err
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, "agent-")
	if err != nil {
		return "", err
	}
	return dir, nil
}

func (r *agentVendorRuntime) cleanDownloads() {
	a, ok := r.archive()
	if !ok {
		return
	}
	part := filepath.Join(r.root, ".dl", strings.ToLower(a.SHA256)+".part")
	_ = os.Remove(part)
	_ = os.Remove(part + ".meta")
}

func (r *agentVendorRuntime) retryPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retryTimer != nil
}

func (r *agentVendorRuntime) markReported(requestID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, done := r.reported[requestID]; done {
		return false
	}
	if r.reported == nil {
		r.reported = make(map[string]struct{})
	}
	if len(r.reportedOrder) >= maxReportedVendorInstalls {
		delete(r.reported, r.reportedOrder[0])
		r.reportedOrder = r.reportedOrder[1:]
	}
	r.reported[requestID] = struct{}{}
	r.reportedOrder = append(r.reportedOrder, requestID)
	return true
}

func (r *agentVendorRuntime) armRetry(requestID, trigger string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.retryTimer != nil {
		r.retryTimer.Stop()
		r.retryTimer = nil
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
	r.retryRequest, r.retryTrigger = requestID, trigger
	r.retryTimer = r.after(delay, func() {
		if ctx.Err() == nil {
			r.backgroundInstall(ctx, requestID, trigger)
		}
	})
}

func (r *agentVendorRuntime) backgroundInstall(ctx context.Context, requestID, trigger string) {
	if err := r.install(ctx, requestID, trigger, false); err != nil {
		return
	}
	r.mu.Lock()
	cb := r.afterReady
	r.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (r *agentVendorRuntime) lifetimeContext() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lifetime == nil {
		return context.Background()
	}
	return r.lifetime
}

// start 接住 daemon 的存活上下文，并在「受管标记在、锁定版本没装」时排一次后台更新。
func (r *agentVendorRuntime) start(ctx context.Context) {
	r.mu.Lock()
	r.lifetime = ctx
	r.mu.Unlock()
	if !r.hasMarker() {
		return
	}
	if _, ok := r.lockedDir(); ok {
		return
	}
	_, version, usable := r.selected()
	if !usable {
		go func() { _ = r.install(ctx, "", "upgrade", false) }()
		return
	}
	if r.lock.MinVersion != "" && semver.Compare("v"+version, "v"+r.lock.MinVersion) < 0 {
		go func() { _ = r.install(ctx, "", "upgrade", false) }()
		return
	}
	// 已装版本仍可用：按需更新，等这一家真的被用到时再下。
	r.mu.Lock()
	r.upgradeQueued = true
	r.mu.Unlock()
}

// wakeUpgrade 是「用到时更新」的入口：解析到旧受管版本时后台装新版，本次照常启动旧版。
func (r *agentVendorRuntime) wakeUpgrade() {
	if !r.hasMarker() {
		return
	}
	r.mu.Lock()
	if !r.upgradeQueued {
		r.mu.Unlock()
		return
	}
	r.upgradeQueued = false
	r.mu.Unlock()
	ctx := r.lifetimeContext()
	go func() { _ = r.install(ctx, "", "upgrade", false) }()
}

func (r *agentVendorRuntime) flushUpgrade() {
	r.mu.Lock()
	r.upgradeQueued = false
	r.mu.Unlock()
}

// queueRepair 在解析发现受管那份不可用时排一次后台修复（同一时间只排一次）。
func (r *agentVendorRuntime) queueRepair() {
	if !r.hasMarker() {
		return
	}
	r.mu.Lock()
	if r.repairPending {
		r.mu.Unlock()
		return
	}
	r.repairPending = true
	r.mu.Unlock()
	ctx := r.lifetimeContext()
	go func() {
		defer func() { r.mu.Lock(); r.repairPending = false; r.mu.Unlock() }()
		_ = r.install(ctx, "", "repair", false)
	}()
}

// managedRuntimeLockPath 是解析受管启动时持的那把共享锁的位置。
// DSH 用它既有的 rt/.lock；其余各家在自己的目录里各有一把。
func managedRuntimeLockPath(vendor string) (string, bool) {
	key := wire.VendorOf(vendor)
	if isSelfRuntime(key) {
		return agentRows[key].self.lockPath()
	}
	root, ok := managedVendorRoot(vendor)
	if !ok || root == "" {
		return "", false
	}
	return filepath.Join(root, ".lock"), true
}

// vendorPrepareBudget 是启动前「先装再起」最多等多久；超出就按启动失败如实回报，不无限等下载。
const vendorPrepareBudget = 15 * time.Minute

// prepareManagedLaunch 是起会话 / 无人值守调用之前共用的准备入口（持运行时锁之前调用）：
//   - DSH：沿用「用到时更新」；
//   - 其余各家：点过安装、但本机没有一版能用（全部低于 minVersion，或都损坏了）时，在预算内先装好再起；
//     已有可用旧版时什么都不等，解析时照常起旧版、后台更新（见 resolveVendorManagedLaunch）。
//
// 准备失败不阻断启动：受管那份仍不可用时，调用方照旧用电脑上用户自己装的那份。
func prepareManagedLaunch(ctx context.Context, vendor string) error {
	vendor = wire.VendorOf(vendor)
	if isSelfRuntime(vendor) {
		agentRows[vendor].self.prepare()
		return nil
	}
	r := agentRuntimeFor(vendor)
	if r == nil || !r.hasMarker() {
		return nil
	}
	if _, _, ok := r.selected(); ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, vendorPrepareBudget)
	defer cancel()
	trigger := "upgrade"
	for _, name := range r.versionDirs() {
		if vendorDirVersion(name) == r.lock.Version {
			trigger = "repair" // 锁定版本在盘上但不完整：修复
		}
	}
	return r.install(ctx, "", trigger, false)
}

// resolveVendorManagedLaunch 解析一家的受管入口。选中旧版（>= minVersion）时本次照常启动它，
// 同时在后台排一次新版安装——这就是「用到时更新」。解析发现没有可用版本时排一次修复。
func resolveVendorManagedLaunch(vendor string) (managedLaunch, error) {
	r := agentRuntimeFor(vendor)
	if r == nil {
		return managedLaunch{}, errRuntimeUnavailable
	}
	dir, version, ok := r.selected()
	if !ok {
		r.queueRepair()
		return managedLaunch{}, errRuntimeUnavailable
	}
	entry, ok := r.lock.EntryPath(r.platform())
	if !ok {
		return managedLaunch{}, errRuntimeUnavailable
	}
	if version != r.lock.Version {
		r.wakeUpgrade()
	}
	launch := managedLaunch{Exe: filepath.Join(dir, filepath.FromSlash(entry)), RuntimeVersion: version, Source: dshSourceVendor, VendorDir: dir}
	if r.lock.KindName() == agents.KindNPMTree {
		node, err := r.nodeRuntime(context.Background(), false)
		if err != nil {
			return managedLaunch{}, errRuntimeUnavailable
		}
		launch.Exe, launch.Prefix = runtimeNodeExe(node, r.goos), []string{filepath.Join(dir, filepath.FromSlash(entry))}
	}
	if launch.validate() != nil {
		return managedLaunch{}, errRuntimeUnavailable
	}
	return launch, nil
}

// rejectInstall 回报一次「这一帧不该执行」的结局（例如 version 与本机锁定不同），
// 让 relay 的请求空窗立即结束，而不是白等三分钟。不下载、不动盘上的任何版本。
func (r *agentVendorRuntime) rejectInstall(requestID, reason string) {
	_, _, usable := r.selected()
	r.update(r.failureState(usable), reason, "", 0)
	r.mu.Lock()
	cb := r.result
	r.mu.Unlock()
	if cb != nil && r.markReported(requestID) {
		cb(wire.AgentInstallResult{Agent: r.vendor, RequestID: requestID, Trigger: "user", OK: false, Reason: reason})
	}
}

// bindVendorRuntime 给一家非 DSH 的受管运行时接上状态上报与结果帧（幂等）。
func (l *RelayLink) bindVendorRuntime(r *agentVendorRuntime) {
	r.mu.Lock()
	r.onChange = l.publishManagedInstallState
	r.result = func(result wire.AgentInstallResult) {
		l.log.Info("agent.install.result", zap.String("agent", result.Agent), zap.String("requestId", result.RequestID),
			zap.String("trigger", result.Trigger), zap.Bool("ok", result.OK), zap.String("reason", result.Reason),
			zap.Int64("bytes", result.Bytes), zap.Int64("millis", result.Millis))
		if f, err := wire.NewFrame(wire.TypeAgentInstallResult, result); err == nil {
			l.emit(f)
		}
	}
	r.afterReady = l.afterBackgroundInstall
	r.mu.Unlock()
}

// startInstallableAgentRuntimes 给安装表里每一家非 DSH 的受管运行时接上状态上报与生命周期。
func startInstallableAgentRuntimes(ctx context.Context, l *RelayLink) {
	for _, vendor := range agents.VendorNames() {
		if isSelfRuntime(vendor) {
			continue
		}
		r := agentRuntimeFor(vendor)
		if r == nil {
			continue
		}
		l.bindVendorRuntime(r)
		r.start(ctx)
	}
}

// isManagedAgentVendor 报告这一家现在是不是由云鸢装的那一份在提供服务。
//
// DSH 永远只认自管前缀（DS-T23：绝不回退到 PATH 里用户那份）；安装表里的其余几家
// 只有用户在这台电脑上点过安装、写下受管标记、且受管那份此刻可用时才走受管前缀，
// 否则照旧用电脑上自己装的那份（安装失败、目录损坏都不能让用户自己装的那份失效）。
func isManagedAgentVendor(vendor string) bool {
	vendor = wire.VendorOf(vendor)
	if !agents.Installable(vendor, "") {
		return false
	}
	if isSelfRuntime(vendor) {
		return true
	}
	if !hasManagedMarker(vendor) {
		return false
	}
	r := agentRuntimeFor(vendor)
	return r != nil && r.managedUsable()
}

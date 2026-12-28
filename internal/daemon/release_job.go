package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// 执行发布机上可续查的发布任务。
//
// 一次任务 = 一个 systemd 用户单元里跑一次登记入口脚本的某个模式。任务目录
// （<conf 目录>/release-jobs/<任务号>/）保存：
//
//	meta.json     任务元信息与终态（原子写，带单调 seq）
//	stdout.log    脚本合并输出
//	events.jsonl  脚本合同 v1 的事件行（脚本写，--events 指向这里）
//	exitcode      包装层在脚本退出后原子写入的退出码（单元内写，daemon 不在也能落盘）
//
// daemon 重启后按任务号现读目录 + 问 systemd 单元是否还活着即可续查，不依赖任何内存态。
//
// 安全边界（与 wire/release_job.go 的红线一致）：
//   - 入口路径只来自本机配置（KITE_DAEMON_RELEASE_ENTRIES），relay 只能选名字，且必须位于专用发布 checkout 内；
//   - 执行前核对：属主 / 权限 / 父目录链可信；入口所在 git 工作树 HEAD == sourceCommit 且工作树干净；
// 入口 sha256 == 验收应用登记摘要。执行的就是被核对的那个解析后路径；
//   - 参数只有 wire.ValidateJobStart 的封闭集合，argv 直接传 exec、不经 shell 拼接；
//   - 单元在 `env -i` 下只拿到白名单环境变量，TMPDIR 指向任务目录（不落 /tmp）。
//
// 锁约定：m.mu 只保护内存表且从不跨 systemd / git / 文件摘要调用持有；每个任务有自己的互斥锁
// （lockJob），读改写 meta 都在任务锁内，终态一旦写入不再被改。

const (
	releaseJobsDirName     = "release-jobs"
	releaseJobMetaFile     = "meta.json"
	releaseJobStdoutFile   = "stdout.log"
	releaseJobEventsFile   = "events.jsonl"
	releaseJobExitFile     = "exitcode"
	releaseJobPollInterval = 2 * time.Second
	releaseJobRetention    = 30 * 24 * time.Hour
	releaseJobResendWindow = 6 * time.Hour

	releaseJobDefaultMemMB   = 8192
	releaseJobMinMemMB       = 512
	releaseJobMaxMemMB       = 16384
	releaseJobDefaultTimeout = 2 * time.Hour
	releaseJobMinTimeout     = 60 * time.Second
	releaseJobMaxTimeout     = 6 * time.Hour
	// observe 的运行时限 = 观察分钟 + 余量（预检、收尾），超出 releaseJobMaxTimeout 的观察时长在校验时拒绝。
	releaseJobObserveMargin = 30 * time.Minute

	releaseJobEventsMaxBytes = 64 << 10
	releaseJobEventLineMax   = 64 << 10 // 单行超过它的事件用占位替代
	releaseJobTailWindow     = 128 << 10
	releaseJobRejectKeep     = 64 // 内存里保留最近多少条拒绝回执
	releaseJobStartGrace     = 3 * time.Second
	// 单元状态长期查不到：超过「运行时限 + 此宽限」就不再无限当作仍在跑，收口为 lost 交给人。
	releaseJobUnknownGrace = 10 * time.Minute
)

// releaseJobWrapper 是单元里真正执行的固定外壳：位置参数依次是 输出文件、退出码文件、入口、入口参数……
// 它不拼接任何用户输入，只负责把脚本退出码原子地落到任务目录。
const releaseJobWrapper = `out=$1; ec=$2; shift 2; "$@" >>"$out" 2>&1 </dev/null; rc=$?; printf '%s' "$rc" >"$ec.tmp" && mv "$ec.tmp" "$ec"; exit "$rc"`

var releaseEnvKey = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// releaseUnitState 是对单元存活的三态判断。unknown 表示「没问成」（systemctl 出错 / 超时），
// 调用方必须按仍在跑处理——把查询失败当成单元不在，会让在跑的发布被判失踪、忙碌门放行并发生产发布。
type releaseUnitState int

const (
	unitActive releaseUnitState = iota
	unitGone
	unitUnknown
)

// releaseJobLauncher 抽象「起一个脱离 daemon 生命周期的受限单元」。生产实现是 systemd 用户单元，
// 测试实现用脱离进程组的子进程（同样不随 daemon 退出）。
type releaseJobLauncher interface {
	Launch(spec releaseJobLaunch) error
	State(unit string) releaseUnitState
	Stop(unit string) error
}

type releaseJobLaunch struct {
	Unit           string
	WorkDir        string
	Out            string // stdout.log
	ExitFile       string // exitcode
	Script         string // 已解析的真实路径
	Args           []string
	MemoryMaxMB    int
	TimeoutSeconds int
	Env            []string // KEY=VALUE，已按白名单过滤；单元在 env -i 下只会看到这些
}

// releaseJobMeta 是 meta.json 的内容。
type releaseJobMeta struct {
	JobID          string `json:"jobId"`
	Seq            int64  `json:"seq"`
	Entry          string `json:"entry"`
	Mode           string `json:"mode"`
	Version        string `json:"version"`
	RC             string `json:"rc,omitempty"`
	To             string `json:"to,omitempty"`
	Stage          string `json:"stage,omitempty"`
	ObserveMinutes int    `json:"observeMinutes,omitempty"`
	ScriptSHA256   string `json:"scriptSha256"`
	SourceCommit   string `json:"sourceCommit"`
	Unit           string `json:"unit,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`

	StartedAtUnixMs int64 `json:"startedAtUnixMs,omitempty"`
	CancelRequested bool  `json:"cancelRequested,omitempty"`

	// CheckoutSync：起任务前把发布 checkout 切到本次提交的记录（没切为空）。
	CheckoutSync *wire.JobCheckoutSync `json:"checkoutSync,omitempty"`
	// Tree 是起任务时算好的互斥键（见 treeKey）：重启接回时照用，不按那时的登记表重算。旧记录没有。
	Tree string `json:"tree,omitempty"`

	// 终态（一旦写入不再改变）。
	State            string `json:"state,omitempty"`
	Message          string `json:"message,omitempty"`
	ExitCode         *int   `json:"exitCode,omitempty"`
	FinishedAtUnixMs int64  `json:"finishedAtUnixMs,omitempty"`
	// Purged 表示日志与事件已按保留期清理，meta 作为墓碑保留：同一任务号永远不会被重跑。
	Purged bool `json:"purged,omitempty"`
}

// releaseJobManager 管理本机的发布任务。零值不可用，用 newReleaseJobManager 建。
type releaseJobManager struct {
	root         string                            // 任务根目录
	entries      atomic.Pointer[map[string]string] // 入口名 → 路径；重连时整份替换
	checkoutRoot string                            // 专用发布 checkout 根；空 = 不做包含检查（仅测试）
	ignoredAllow []string                          // 工作树里允许存在的被忽略路径（相对路径前缀，来自 daemon 配置，不读仓内 exclude）
	boot         atomic.Pointer[func() time.Time]  // 开机时间（区分重启导致的任务消失）；零值 = 未知。原子：测试会在任务运行中改时钟
	envPass      []string                          // 透传给单元的环境变量名白名单（内置白名单之外）
	launcher     releaseJobLauncher
	log          *zap.Logger
	clock        atomic.Pointer[func() time.Time] // 时钟；用 now() 读、setNow() 换
	poll         time.Duration
	minTimeout   time.Duration

	mu       sync.Mutex
	running  map[string]string // 非终态任务号（含正在起的占位）→ 入口所在的工作树（见 treeKey）
	jobLocks map[string]*sync.Mutex
	rejects  map[string]wire.JobStatus // 最近的持久性拒绝回执（只在内存，限量）
	rejectQ  []string
	emit     func(wire.JobStatus)
	done     chan struct{}
	stopped  bool
	wg       sync.WaitGroup
}

func newReleaseJobManager(root string, entries map[string]string, checkoutRoot string, envPass []string, launcher releaseJobLauncher, log *zap.Logger) *releaseJobManager {
	if log == nil {
		log = zap.NewNop()
	}
	m := &releaseJobManager{
		root: root, checkoutRoot: checkoutRoot, envPass: envPass, launcher: launcher, log: log,
		poll: releaseJobPollInterval, minTimeout: releaseJobMinTimeout,
		running: map[string]string{}, jobLocks: map[string]*sync.Mutex{}, rejects: map[string]wire.JobStatus{},
		done: make(chan struct{}),
	}
	m.setEntries(entries)
	m.setNow(time.Now)
	m.setBootTime(readBootTime)
	return m
}

// registered 读当前登记的入口；setEntries 整份换掉（在跑的任务不受影响）。
func (m *releaseJobManager) registered() map[string]string {
	if p := m.entries.Load(); p != nil {
		return *p
	}
	return nil
}
func (m *releaseJobManager) setEntries(entries map[string]string) { m.entries.Store(&entries) }

// now 读时钟；setNow / setBootTime 换时钟（测试在任务运行中改时间，监视协程同时在读，所以用原子指针）。
func (m *releaseJobManager) now() time.Time {
	if f := m.clock.Load(); f != nil {
		return (*f)()
	}
	return time.Now()
}
func (m *releaseJobManager) setNow(f func() time.Time)      { m.clock.Store(&f) }
func (m *releaseJobManager) setBootTime(f func() time.Time) { m.boot.Store(&f) }

// Supported 报告本机能否执行发布任务：有登记入口、有任务根目录、有可用的单元启动器。
func (m *releaseJobManager) Supported() bool {
	return m != nil && m.launcher != nil && m.root != "" && len(m.registered()) > 0
}

// SetEmitter 注入状态上报出口（RelayLink.emit 的包装）。
func (m *releaseJobManager) SetEmitter(fn func(wire.JobStatus)) {
	m.mu.Lock()
	m.emit = fn
	m.mu.Unlock()
}

// Close 停止所有监视协程；不影响已经在跑的单元。
func (m *releaseJobManager) Close() {
	m.mu.Lock()
	if !m.stopped {
		m.stopped = true
		close(m.done)
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Running 返回在跑的任务号（升级避让门与 MachineBusy 的判据；含正在起的占位）。
func (m *releaseJobManager) Running() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runningLocked()
}

func (m *releaseJobManager) runningLocked() []string {
	if len(m.running) == 0 {
		return nil
	}
	ids := make([]string, 0, len(m.running))
	for id := range m.running {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (m *releaseJobManager) jobDir(id string) string { return filepath.Join(m.root, id) }

// treeKey 是入口所在的 git 工作树（真实路径）：同一工作树上一次只跑一个任务。演练与发布共用发布机上的专用
// checkout，一个任务在切提交、跑脚本时，另一个不能同时在同一棵树上动；两个入口指向同一棵树也一样。
// 取不到工作树（入口不存在、不在 git 里）就按入口名——这样的任务随后会在核对时被拒。
func (m *releaseJobManager) treeKey(entry, script string) string {
	if script == "" {
		return "entry:" + entry
	}
	resolved, err := filepath.EvalSymlinks(script)
	if err != nil {
		return "entry:" + entry
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	top, err := syncGit(ctx, filepath.Dir(resolved), false, "rev-parse", "--show-toplevel")
	top = strings.TrimSpace(top)
	if err != nil || top == "" {
		return "entry:" + entry
	}
	if real, err := filepath.EvalSymlinks(top); err == nil {
		top = real
	}
	return "tree:" + top
}

// lockJob 取任务锁；返回解锁函数。只给合法任务号用。
func (m *releaseJobManager) lockJob(id string) func() {
	m.mu.Lock()
	jl := m.jobLocks[id]
	if jl == nil {
		jl = &sync.Mutex{}
		m.jobLocks[id] = jl
	}
	m.mu.Unlock()
	jl.Lock()
	return jl.Unlock
}

// ── 启动 / 续查 / 补报 ────────────────────────────────────────────────────────────

// Resume 在 daemon 启动时调：扫任务目录，把仍未结束的任务接回监视，并把过期的终态任务清成墓碑。
func (m *releaseJobManager) Resume() {
	if m == nil || m.root == "" {
		return
	}
	ents, err := os.ReadDir(m.root)
	if err != nil {
		return
	}
	for _, e := range ents {
		id := e.Name()
		if !e.IsDir() || !validJobID(id) {
			continue
		}
		unlock := m.lockJob(id)
		meta, err := m.readMeta(id)
		if err != nil || meta.Purged {
			unlock()
			continue
		}
		if meta.State == "" {
			m.reconcile(&meta)
		}
		if meta.State == "" {
			unlock()
			m.watch(id, meta.Entry, meta.Tree)
			continue
		}
		if meta.FinishedAtUnixMs > 0 && m.now().Sub(time.UnixMilli(meta.FinishedAtUnixMs)) > releaseJobRetention {
			m.purge(&meta)
		}
		unlock()
	}
}

// purge 清掉日志与事件，只留墓碑 meta（保证同一任务号永不重跑）。调用方持任务锁。
func (m *releaseJobManager) purge(meta *releaseJobMeta) {
	dir := m.jobDir(meta.JobID)
	for _, f := range []string{releaseJobStdoutFile, releaseJobEventsFile, releaseJobExitFile, "tmp"} {
		_ = os.RemoveAll(filepath.Join(dir, f))
	}
	meta.Purged = true
	_ = m.writeMeta(meta)
}

// ResendActive 在每次连上 relay 之后调：把在跑的任务和近期结束的任务各报一次，让 relay 重启 / 断线期间
// 错过的状态变化得到补报（relay 按任务号 + seq 幂等处理）。
func (m *releaseJobManager) ResendActive() {
	if m == nil || m.root == "" {
		return
	}
	ents, err := os.ReadDir(m.root)
	if err != nil {
		return
	}
	for _, e := range ents {
		id := e.Name()
		if !e.IsDir() || !validJobID(id) {
			continue
		}
		meta, err := m.readMetaLocked(id)
		if err != nil || meta.Purged || meta.State == wire.JobStateRejected {
			continue
		}
		if meta.State != "" {
			if meta.FinishedAtUnixMs == 0 || m.now().Sub(time.UnixMilli(meta.FinishedAtUnixMs)) > releaseJobResendWindow {
				continue
			}
		}
		m.pushStatus(id)
	}
}

// acquireTree reserves tree for jobID when no other job is on it. A job that
// finished between polls still sits in running until its watcher looks; it is
// reconciled here first so a finished probe never blocks the next job.
func (m *releaseJobManager) acquireTree(jobID, tree string) bool {
	for {
		m.mu.Lock()
		if _, exists := m.running[jobID]; exists {
			m.mu.Unlock()
			return false
		}
		var others []string
		for id, t := range m.running {
			if t == tree && id != jobID {
				others = append(others, id)
			}
		}
		if len(others) == 0 {
			m.running[jobID] = tree
			m.mu.Unlock()
			return true
		}
		m.mu.Unlock()
		released := false
		for _, id := range others {
			if m.trySettleStale(id) {
				released = true
			}
		}
		if !released {
			return false
		}
	}
}

// trySettleStale reconciles one running job; true when it is now terminal and
// no longer occupies its tree. A job without meta yet is still starting (or a
// placeholder from another start) and keeps its claim.
func (m *releaseJobManager) trySettleStale(id string) bool {
	if _, err := os.Stat(filepath.Join(m.jobDir(id), releaseJobMetaFile)); err != nil {
		return false
	}
	unlock := m.lockJob(id)
	meta, err := m.readMeta(id)
	if err != nil {
		unlock()
		return false
	}
	m.reconcile(&meta)
	unlock()
	return meta.State != ""
}

// Start 处理 job.start。被拒的请求返回 rejected 回执；只有真正起了单元的任务才会在磁盘上留痕。
func (m *releaseJobManager) Start(req wire.JobStart) wire.JobStatus {
	st := m.start(req)
	st.ReqID = req.ReqID
	return st
}

func (m *releaseJobManager) start(req wire.JobStart) wire.JobStatus {
	// 已有记录的任务号先按记录回答：入口后来被删、本机不再能起新任务，也取得回结果。
	if m.root != "" && validJobID(req.JobID) {
		unlock := m.lockJob(req.JobID)
		defer unlock()
		// 幂等：同一任务号已存在（含已清理的墓碑）就返回它的当前状态，绝不重跑。
		if meta, err := m.readMeta(req.JobID); err == nil {
			m.reconcile(&meta)
			return m.statusOf(meta, 0, true)
		}
		if st, ok := m.recordedReject(req.JobID); ok {
			return m.withBusy(st)
		}
	}
	if !m.Supported() {
		return m.transientReject(req, wire.JobRejectUnsupported, "这台电脑不能执行发布任务")
	}
	if code, msg := wire.ValidateJobStart(req); code != "" {
		return m.transientReject(req, code, msg)
	}
	timeoutSecs, code, msg := m.effectiveTimeout(req)
	if code != "" {
		return m.transientReject(req, code, msg)
	}

	script, ok := m.registered()[req.Entry]
	if !ok {
		return m.persistentReject(req, wire.JobRejectUnknownEntry, "这台电脑没有登记该发布入口")
	}

	// 先占位再做慢检查：占位让「同一工作树只一个任务」与升级避让门立刻生效，且不必持 m.mu 去碰磁盘 / systemd。
	tree := m.treeKey(req.Entry, script) // 与核对、启动用同一份登记
	if !m.acquireTree(req.JobID, tree) {
		return m.transientReject(req, wire.JobRejectBusy, "该发布入口已有任务在进行")
	}
	launched := false
	release := func() { // 拒绝 / 失败时先摘掉占位再组装回执，免得回执把自己算成「忙碌」
		if !launched {
			m.settle(req.JobID)
		}
	}
	defer release()

	resolved, sync, code, msg := m.verifyEntry(script, req)
	if code == wire.JobRejectStartFailed {
		release()
		return m.transientReject(req, code, msg)
	}
	if code != "" {
		release()
		return m.persistentRejectSynced(req, code, msg, sync)
	}

	dir := m.jobDir(req.JobID)
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		release()
		return m.transientReject(req, wire.JobRejectStartFailed, "无法创建任务目录")
	}
	unit := releaseJobUnitName(req.JobID)
	meta := releaseJobMeta{
		JobID: req.JobID, Entry: req.Entry, Mode: req.Mode, Version: req.Version, RC: req.RC, To: req.To,
		Stage: req.Stage, ObserveMinutes: req.ObserveMinutes, ScriptSHA256: req.ScriptSHA256,
		SourceCommit: req.SourceCommit, Unit: unit, TimeoutSeconds: timeoutSecs,
		StartedAtUnixMs: m.now().UnixMilli(), CheckoutSync: sync, Tree: tree,
	}
	// 先落盘再起单元：起单元成功但写盘失败会留下查不到的孤儿，反过来最多留下一个 lost 记录。
	if err := m.writeMeta(&meta); err != nil {
		_ = os.RemoveAll(dir)
		release()
		return m.transientReject(req, wire.JobRejectStartFailed, "无法记录任务")
	}
	err := m.launcher.Launch(releaseJobLaunch{
		Unit: unit, WorkDir: filepath.Dir(resolved),
		Out: filepath.Join(dir, releaseJobStdoutFile), ExitFile: filepath.Join(dir, releaseJobExitFile),
		Script: resolved, Args: releaseJobArgs(req, filepath.Join(dir, releaseJobEventsFile)),
		MemoryMaxMB:    clampInt(req.MemoryMaxMB, releaseJobDefaultMemMB, releaseJobMinMemMB, releaseJobMaxMemMB),
		TimeoutSeconds: timeoutSecs,
		Env:            m.unitEnv(dir),
	})
	if err != nil {
		// 起单元报错不等于没起成：单元可能已建立（超时、输出解析失败…）。只有确认不在才算失败，
		// 否则按在跑处理，免得留下一个无人监视的发布。
		if m.launcher.State(unit) == unitGone && !m.ranAlready(dir) {
			m.log.Warn("发布任务起单元失败", zap.String("jobId", req.JobID), zap.Error(err))
			_ = os.RemoveAll(dir)
			release()
			return m.transientReject(req, wire.JobRejectStartFailed, "发布任务没能启动")
		}
		m.log.Warn("发布任务起单元报错但单元已存在或已有运行痕迹，按正常任务对账", zap.String("jobId", req.JobID), zap.Error(err))
	}
	launched = true
	m.wg.Add(1)
	go m.watchLoop(req.JobID)
	return m.statusOf(meta, 0, true)
}

// ranAlready 判任务目录里是否已有脚本跑过的痕迹（退出码或输出）：有就说明单元其实起来过又很快结束了，
// 不能当作「没起成」删掉目录，而应按正常任务对账收口。
func (m *releaseJobManager) ranAlready(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, releaseJobExitFile)); err == nil {
		return true
	}
	fi, err := os.Stat(filepath.Join(dir, releaseJobStdoutFile))
	return err == nil && fi.Size() > 0
}

// effectiveTimeout 算单元运行时限：observe 的时限必须容得下观察时长，放不下就在校验时拒绝，
// 而不是让系统在观察窗中途把它杀掉。
func (m *releaseJobManager) effectiveTimeout(req wire.JobStart) (secs int, code, msg string) {
	lo, hi := int(m.minTimeout/time.Second), int(releaseJobMaxTimeout/time.Second)
	secs = clampInt(req.TimeoutSeconds, int(releaseJobDefaultTimeout/time.Second), lo, hi)
	if req.Mode == wire.JobModeObserve && req.ObserveMinutes > 0 {
		need := req.ObserveMinutes*60 + int(releaseJobObserveMargin/time.Second)
		if need > hi || req.ObserveMinutes > wire.JobObserveMaxMinutes {
			return 0, wire.JobRejectBadRequest, "观察时长超过允许的运行时限"
		}
		if secs < need {
			secs = need
		}
	}
	return secs, "", ""
}

// Cancel 处理 job.cancel：登记取消意图后请求停止单元；状态在对账时收口为 cancelled。
func (m *releaseJobManager) Cancel(req wire.JobCancel) wire.JobStatus {
	st := wire.JobStatus{ReqID: req.ReqID, JobID: req.JobID}
	if m == nil || m.root == "" || !validJobID(req.JobID) {
		st.State = wire.JobStateUnknown
		return m.withBusy(st)
	}
	unlock := m.lockJob(req.JobID)
	meta, err := m.readMeta(req.JobID)
	if err != nil {
		unlock()
		if rec, ok := m.recordedReject(req.JobID); ok {
			rec.ReqID = req.ReqID
			return m.withBusy(rec)
		}
		st.State = wire.JobStateUnknown
		return m.withBusy(st)
	}
	stop := meta.State == ""
	if stop && !meta.CancelRequested {
		meta.CancelRequested = true
		_ = m.writeMeta(&meta)
	}
	unlock()
	if stop && m.launcher != nil && meta.Unit != "" {
		if err := m.launcher.Stop(meta.Unit); err != nil {
			m.log.Warn("停止发布任务单元失败", zap.String("jobId", req.JobID), zap.Error(err))
		}
	}
	out := m.Status(wire.JobStatus{ReqID: req.ReqID, JobID: req.JobID})
	return out
}

// Status 处理 job.status 查询。
func (m *releaseJobManager) Status(q wire.JobStatus) wire.JobStatus {
	st := wire.JobStatus{ReqID: q.ReqID, JobID: q.JobID}
	if m == nil || m.root == "" || !validJobID(q.JobID) {
		st.State = wire.JobStateUnknown
		return m.withBusy(st)
	}
	unlock := m.lockJob(q.JobID)
	meta, err := m.readMeta(q.JobID)
	if err != nil {
		unlock()
		if rec, ok := m.recordedReject(q.JobID); ok {
			rec.ReqID = q.ReqID
			return m.withBusy(rec)
		}
		st.State = wire.JobStateUnknown
		return m.withBusy(st)
	}
	m.reconcile(&meta)
	unlock()
	out := m.statusOf(meta, q.EventsFrom, true)
	out.ReqID = q.ReqID
	return out
}

// ── 对账与监视 ─────────────────────────────────────────────────────────────────

func (m *releaseJobManager) watch(id, entry, tree string) {
	if tree == "" {
		tree = m.treeKey(entry, m.registered()[entry])
	}
	m.mu.Lock()
	if _, ok := m.running[id]; ok || m.stopped {
		m.mu.Unlock()
		return
	}
	m.running[id] = tree
	m.wg.Add(1)
	m.mu.Unlock()
	go m.watchLoop(id)
}

func (m *releaseJobManager) watchLoop(id string) {
	defer m.wg.Done()
	t := time.NewTicker(m.poll)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-t.C:
			if m.finalizeIfDone(id) {
				return
			}
		}
	}
}

// finalizeIfDone 对账一次；到终态则落盘、摘出监视、主动上报，返回 true。
func (m *releaseJobManager) finalizeIfDone(id string) bool {
	unlock := m.lockJob(id)
	meta, err := m.readMeta(id)
	if err != nil {
		unlock()
		m.mu.Lock()
		delete(m.running, id)
		m.mu.Unlock()
		return true
	}
	m.reconcile(&meta)
	unlock()
	if meta.State == "" {
		return false
	}
	m.pushStatus(id)
	return true
}

func (m *releaseJobManager) readExit(id string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(m.jobDir(id), releaseJobExitFile))
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return code, true
}

// reconcile 依据退出码文件与单元存活情况给非终态任务定状态；到终态时落盘并从忙碌表摘除。
// 调用方持任务锁。判定顺序里最重要的一条：单元「确认不在」之后必须**再读一次**退出码——
// 脚本恰好在两次检查之间结束时，退出码文件已经在了，不能把成功的发布判成失踪。
func (m *releaseJobManager) reconcile(meta *releaseJobMeta) {
	if meta.State != "" {
		m.settle(meta.JobID)
		return
	}
	if code, ok := m.readExit(meta.JobID); ok {
		m.finishWithExit(meta, code)
		return
	}
	if m.launcher != nil && meta.Unit != "" {
		switch m.launcher.State(meta.Unit) {
		case unitActive:
			return
		case unitUnknown:
			// 没问成：按仍在跑处理，等下一拍再问——但不能无限等：超过「运行时限 + 宽限」仍查不到，
			// 说明状态查询已长期失灵，收口为 lost 交给人，而不是让任务永远挂在 running 上占着忙碌门。
			if !m.unknownTooLong(meta) {
				m.log.Warn("查询发布单元状态失败，按仍在跑处理", zap.String("jobId", meta.JobID))
				return
			}
			meta.State = wire.JobStateLost
			meta.Message = "长时间无法确认任务状态"
			meta.FinishedAtUnixMs = m.now().UnixMilli()
			_ = m.writeMeta(meta)
			m.settle(meta.JobID)
			return
		}
	}
	if code, ok := m.readExit(meta.JobID); ok { // 单元确认不在之后再读一次
		m.finishWithExit(meta, code)
		return
	}
	// 单元已不在且没有退出码。刚起的任务给一个很短的缓冲，避免和单元启动竞态。
	if meta.StartedAtUnixMs > 0 && m.now().Sub(time.UnixMilli(meta.StartedAtUnixMs)) < releaseJobStartGrace {
		return
	}
	switch {
	case meta.CancelRequested:
		meta.State = wire.JobStateCancelled
	case m.rebootedSince(meta):
		// 开机时间晚于任务开始：单元是随机器重启一起没的，不是被运行时限终止。
		meta.State = wire.JobStateLost
		meta.Message = "机器重启，任务被中断"
	case m.timeoutElapsed(meta):
		meta.State = wire.JobStateTimedOut
		meta.Message = "任务超过运行时限，已被终止"
	default:
		meta.State = wire.JobStateLost
		meta.Message = "任务意外中断，没有留下结果"
	}
	meta.FinishedAtUnixMs = m.now().UnixMilli()
	_ = m.writeMeta(meta)
	m.settle(meta.JobID)
}

func (m *releaseJobManager) finishWithExit(meta *releaseJobMeta, code int) {
	meta.ExitCode = &code
	switch {
	case code == 0:
		meta.State = wire.JobStateSucceeded
	case meta.CancelRequested:
		meta.State = wire.JobStateCancelled
	case (code == 137 || code == 143) && m.timeoutElapsed(meta):
		meta.State = wire.JobStateTimedOut
		meta.Message = "任务超过运行时限，已被终止"
	default:
		meta.State = wire.JobStateFailed
	}
	meta.FinishedAtUnixMs = m.fileTimeMs(filepath.Join(m.jobDir(meta.JobID), releaseJobExitFile))
	_ = m.writeMeta(meta)
	m.settle(meta.JobID)
}

// unknownTooLong 判「单元状态查不到」是否已超过运行时限 + 宽限。
func (m *releaseJobManager) unknownTooLong(meta *releaseJobMeta) bool {
	if meta.TimeoutSeconds <= 0 || meta.StartedAtUnixMs <= 0 {
		return false
	}
	limit := time.Duration(meta.TimeoutSeconds)*time.Second + releaseJobUnknownGrace
	return m.now().Sub(time.UnixMilli(meta.StartedAtUnixMs)) > limit
}

// rebootedSince 判机器是否在任务开始之后重启过（开机时间晚于任务开始时间）。
func (m *releaseJobManager) rebootedSince(meta *releaseJobMeta) bool {
	bt := m.boot.Load()
	if bt == nil || meta.StartedAtUnixMs <= 0 {
		return false
	}
	boot := (*bt)()
	return !boot.IsZero() && boot.After(time.UnixMilli(meta.StartedAtUnixMs))
}

// readBootTime 从 /proc/stat 的 btime 读开机时间；读不到返回零值。
func readBootTime() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			if sec, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil && sec > 0 {
				return time.Unix(sec, 0)
			}
		}
	}
	return time.Time{}
}

// timeoutElapsed 判任务是否已跑满运行时限（systemd 的 RuntimeMaxSec 会终止它，留 5 秒时钟容差）。
func (m *releaseJobManager) timeoutElapsed(meta *releaseJobMeta) bool {
	if meta.TimeoutSeconds <= 0 || meta.StartedAtUnixMs <= 0 {
		return false
	}
	limit := time.Duration(meta.TimeoutSeconds) * time.Second
	slack := 5 * time.Second
	if limit < 20*time.Second {
		slack = limit / 10
	}
	return !m.now().Before(time.UnixMilli(meta.StartedAtUnixMs).Add(limit - slack))
}

func (m *releaseJobManager) settle(id string) {
	m.mu.Lock()
	delete(m.running, id)
	m.mu.Unlock()
}

func (m *releaseJobManager) fileTimeMs(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime().UnixMilli()
	}
	return m.now().UnixMilli()
}

// pushStatus 主动上报一次任务状态（ReqID 为空）。
func (m *releaseJobManager) pushStatus(id string) {
	meta, err := m.readMetaLocked(id)
	if err != nil {
		return
	}
	m.mu.Lock()
	emit := m.emit
	m.mu.Unlock()
	if emit != nil {
		emit(m.statusOf(meta, 0, true))
	}
}

// ── 状态组装 ───────────────────────────────────────────────────────────────────

// transientReject 是暂时性 / 请求本身不合法的拒绝：不落盘、不记忆，同一任务号稍后可以重试。
func (m *releaseJobManager) transientReject(req wire.JobStart, code, msg string) wire.JobStatus {
	return m.withBusy(wire.JobStatus{
		ReqID: req.ReqID, JobID: req.JobID, State: wire.JobStateRejected, RejectCode: code, Message: msg,
		Entry: req.Entry, Mode: req.Mode, Version: req.Version,
	})
}

// persistentReject 是「入口 / 摘要 / 提交 / 权限」类拒绝：不建目录，只在内存里限量记最近 N 条，
// 使同一任务号重复下发得到同一个答案。
func (m *releaseJobManager) persistentReject(req wire.JobStart, code, msg string) wire.JobStatus {
	return m.persistentRejectSynced(req, code, msg, nil)
}

// persistentRejectSynced：发布目录已切到本次提交、随后的核对没过——回执与重复下发的答案都带上切换记录。
func (m *releaseJobManager) persistentRejectSynced(req wire.JobStart, code, msg string, sync *wire.JobCheckoutSync) wire.JobStatus {
	st := wire.JobStatus{
		JobID: req.JobID, Seq: 1, State: wire.JobStateRejected, RejectCode: code, Message: msg,
		Entry: req.Entry, Mode: req.Mode, Version: req.Version, CheckoutSync: sync,
	}
	m.mu.Lock()
	if _, ok := m.rejects[req.JobID]; !ok {
		m.rejectQ = append(m.rejectQ, req.JobID)
		if len(m.rejectQ) > releaseJobRejectKeep {
			delete(m.rejects, m.rejectQ[0])
			m.rejectQ = m.rejectQ[1:]
		}
	}
	m.rejects[req.JobID] = st
	m.mu.Unlock()
	st.ReqID = req.ReqID
	return m.withBusy(st)
}

func (m *releaseJobManager) recordedReject(id string) (wire.JobStatus, bool) {
	if m == nil {
		return wire.JobStatus{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.rejects[id]
	return st, ok
}

func (m *releaseJobManager) withBusy(st wire.JobStatus) wire.JobStatus {
	if m == nil {
		return st
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ids := m.runningLocked(); len(ids) > 0 {
		st.RunningJobs, st.MachineBusy = ids, true
	}
	return st
}

// statusOf 由 meta 组装状态；withDetail 决定是否带事件页与输出末尾。不持任何锁（只读文件）。
func (m *releaseJobManager) statusOf(meta releaseJobMeta, eventsFrom int, withDetail bool) wire.JobStatus {
	st := wire.JobStatus{
		JobID: meta.JobID, Seq: meta.Seq, Entry: meta.Entry, Mode: meta.Mode, Version: meta.Version,
		State: meta.State, Message: meta.Message,
		StartedAtUnixMs: meta.StartedAtUnixMs, FinishedAtUnixMs: meta.FinishedAtUnixMs, ExitCode: meta.ExitCode,
		CheckoutSync: meta.CheckoutSync,
	}
	if st.State == "" {
		st.State = wire.JobStateRunning
	}
	if withDetail && !meta.Purged {
		dir := m.jobDir(meta.JobID)
		st.Events, st.EventsTotal = readEventLines(filepath.Join(dir, releaseJobEventsFile), eventsFrom)
		st.EventsFrom = eventsFrom
		st.StdoutTail = readRedactedTail(filepath.Join(dir, releaseJobStdoutFile), wire.JobTailMaxBytes)
	}
	return m.withBusy(st)
}

// ── meta 读写 ──────────────────────────────────────────────────────────────────

func (m *releaseJobManager) readMetaLocked(id string) (releaseJobMeta, error) {
	if !validJobID(id) {
		return releaseJobMeta{}, errors.New("bad job id")
	}
	unlock := m.lockJob(id)
	defer unlock()
	return m.readMeta(id)
}

// readMeta 读 meta.json，并核对其中的任务号与目录名一致（防被替换 / 复制的目录）。
func (m *releaseJobManager) readMeta(id string) (releaseJobMeta, error) {
	var meta releaseJobMeta
	if !validJobID(id) {
		return meta, errors.New("bad job id")
	}
	b, err := os.ReadFile(filepath.Join(m.jobDir(id), releaseJobMetaFile))
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		return meta, err
	}
	if meta.JobID != id {
		return releaseJobMeta{}, fmt.Errorf("meta 任务号 %q 与目录 %q 不符", meta.JobID, id)
	}
	return meta, nil
}

// writeMeta 原子写 meta 并推进 seq。终态之后不再允许改写（purge 的墓碑除外：它只加 Purged）。
func (m *releaseJobManager) writeMeta(meta *releaseJobMeta) error {
	meta.Seq++
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(m.jobDir(meta.JobID), releaseJobMetaFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ── 入口核对与参数拼装 ─────────────────────────────────────────────────────────

func validJobID(id string) bool {
	code, _ := wire.ValidateJobStart(wire.JobStart{
		JobID: id, Entry: "x", Mode: wire.JobModeProbe, ScriptSHA256: strings.Repeat("0", 64),
		SourceCommit: strings.Repeat("0", 40), Version: "v0.0.0",
	})
	return code == ""
}

// verifyEntry 核对登记入口并返回应当执行的**解析后路径**：
//  1. 解析符号链接后位于专用发布 checkout 内；
//  2. 属主为本用户或 root、整条父目录链不可被组 / 其他用户写、自身是可执行常规文件；
//  3. 入口所在 git 工作树的 HEAD == sourceCommit 且 `git status --porcelain --untracked-files=all` 为空
//     （HEAD 不是本次提交时先按 RC 标签核对后切过去，见 release_job_checkout.go）；
//  4. 入口内容 sha256 == 验收应用登记的摘要。
//
// 任何一项不过都不执行。code == start_failed 表示暂时性失败（取不到远端），其余拒绝都是持久的。
func (m *releaseJobManager) verifyEntry(configured string, req wire.JobStart) (resolved string, sync *wire.JobCheckoutSync, code, msg string) {
	resolved, code, msg = m.verifyEntryPath(configured, req)
	if code != "" {
		return "", nil, code, msg
	}
	sync, code, msg, err := m.syncReleaseCheckout(resolved, req)
	if errors.Is(err, errSyncTransient) {
		return "", nil, wire.JobRejectStartFailed, "暂时取不到发布代码，稍后重试"
	}
	if code != "" {
		return "", nil, code, msg
	}
	// 切过去之后照旧走全部核对：入口文件随提交变了，属主权限与摘要都要按切换后的文件重看。
	// 此后的拒绝也带上切换记录：目录已经切过了，relay 要能据此记审计。
	resolved, code, msg = m.verifyEntryPath(configured, req)
	if code != "" {
		return "", sync, code, msg
	}
	if code, msg := m.verifyReleaseTree(resolved, req.SourceCommit); code != "" {
		return "", sync, code, msg
	}
	if code, msg := verifyEntryDigest(resolved, req.ScriptSHA256); code != "" {
		return "", sync, code, msg
	}
	return resolved, sync, "", ""
}

// verifyEntryPath 是与提交无关的入口核对：路径、专用目录包含、常规可执行文件、属主与父目录链。
func (m *releaseJobManager) verifyEntryPath(configured string, req wire.JobStart) (resolved, code, msg string) {
	resolved, err := filepath.EvalSymlinks(configured)
	if err != nil {
		return "", wire.JobRejectScriptMissing, "发布入口不存在"
	}
	if m.checkoutRoot != "" {
		root := m.checkoutRoot
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
		if !pathWithin(root, resolved) {
			return "", wire.JobRejectUntrusted, "发布入口不在专用发布目录内"
		}
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return "", wire.JobRejectScriptMissing, "发布入口不是常规文件"
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return "", wire.JobRejectScriptMissing, "发布入口不可执行"
	}
	if err := checkTrustedReleasePath(resolved); err != nil {
		m.log.Warn("发布入口信任检查未通过", zap.String("entry", req.Entry), zap.Error(err))
		return "", wire.JobRejectUntrusted, "发布入口的属主或权限不可信"
	}
	return resolved, "", ""
}

// verifyEntryDigest：入口内容 sha256 == 登记的摘要。
func verifyEntryDigest(resolved, want string) (code, msg string) {
	f, err := os.Open(resolved)
	if err != nil {
		return wire.JobRejectScriptMissing, "发布入口无法读取"
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return wire.JobRejectScriptMissing, "发布入口无法读取"
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return wire.JobRejectDigest, "发布入口与登记的版本不一致"
	}
	return "", ""
}

func pathWithin(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// verifyReleaseTree 要求入口所在 git 工作树满足全部条件，否则 tree_mismatch / script_untrusted：
//  1. HEAD == sourceCommit；
//  2. `git status --porcelain --untracked-files=all --ignored=matching` 输出为空——被忽略的文件也算不干净
//     （仓内 .gitignore / .git/info/exclude 不能用来藏东西）；确需保留的忽略路径只能来自 daemon 配置的白名单；
//  3. `git ls-files -v` 没有 assume-unchanged（小写）或 skip-worktree（S）标记——这两个标记会让 status 看不见改动；
//  4. 决定 git 行为的仓内元数据（.git、config、info/attributes、info/exclude）属主可信且不可被他人写。
//
// git 在最小环境下运行：只有 PATH / HOME 与几个固定开关，清除所有继承来的 GIT_*，不读系统 / 全局配置，
// 不读 attributes / excludes 的外部文件。
func (m *releaseJobManager) verifyReleaseTree(resolved, wantCommit string) (code, msg string) {
	dir := filepath.Dir(resolved)
	git := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		full := append([]string{
			"-C", dir,
			"-c", "core.fsmonitor=false",
			"-c", "core.attributesFile=/dev/null",
			"-c", "core.excludesFile=/dev/null",
		}, args...)
		cmd := newSysCmd(ctx, "git", full...)
		cmd.Env = minimalGitEnv()
		out, err := cmd.Output()
		return strings.TrimRight(string(out), "\n"), err
	}
	top, err := git("rev-parse", "--show-toplevel")
	top = strings.TrimSpace(top)
	if err != nil || top == "" {
		return wire.JobRejectTreeMismatch, "发布入口不在 git 工作树内"
	}
	topReal, err := filepath.EvalSymlinks(top)
	if err != nil || !pathWithin(topReal, resolved) {
		return wire.JobRejectTreeMismatch, "发布入口不在 git 工作树内"
	}
	gitDir, err := git("rev-parse", "--absolute-git-dir")
	gitDir = strings.TrimSpace(gitDir)
	if err != nil || gitDir == "" {
		return wire.JobRejectTreeMismatch, "无法确认发布目录的 git 目录"
	}
	if err := checkTrustedGitMeta(filepath.Join(topReal, ".git"), gitDir, filepath.Join(gitDir, "config"),
		filepath.Join(gitDir, "info"), filepath.Join(gitDir, "info", "attributes"), filepath.Join(gitDir, "info", "exclude")); err != nil {
		m.log.Warn("发布目录的 git 元数据信任检查未通过", zap.Error(err))
		return wire.JobRejectUntrusted, "发布目录的 git 配置属主或权限不可信"
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(head) != wantCommit {
		return wire.JobRejectTreeMismatch, "发布目录的提交与本次发布不一致"
	}
	tags, err := git("ls-files", "-v")
	if err != nil {
		return wire.JobRejectTreeMismatch, "无法确认发布目录是否干净"
	}
	for _, line := range strings.Split(tags, "\n") {
		if line != "" && line[0] != 'H' {
			return wire.JobRejectTreeMismatch, "发布目录有被隐藏的改动标记"
		}
	}
	status, err := git("status", "--porcelain", "--untracked-files=all", "--ignored=matching")
	if err != nil {
		return wire.JobRejectTreeMismatch, "无法确认发布目录是否干净"
	}
	for _, line := range strings.Split(status, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "!! ") && m.ignoredAllowed(strings.TrimPrefix(line, "!! ")) {
			continue
		}
		return wire.JobRejectTreeMismatch, "发布目录有未提交的改动或多余文件"
	}
	return "", ""
}

// ignoredAllowed 判一个被忽略的路径是否在 daemon 配置的白名单里（相对发布 checkout 根的路径前缀）。
func (m *releaseJobManager) ignoredAllowed(path string) bool {
	path = strings.TrimSuffix(filepath.ToSlash(path), "/")
	for _, allow := range m.ignoredAllow {
		if path == allow || strings.HasPrefix(path, allow+"/") {
			return true
		}
	}
	return false
}

// minimalGitEnv 是 git 子进程的最小环境：不继承任何 GIT_*，不读系统 / 全局配置。
func minimalGitEnv() []string {
	env := []string{
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0",
	}
	for _, k := range []string{"PATH", "HOME"} {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// releaseJobArgs 按脚本合同 v1 拼 `<模式> --version … [--rc …] [--to …] [--stage …] [--minutes …] --events …`。
func releaseJobArgs(req wire.JobStart, eventsPath string) []string {
	args := []string{req.Mode, "--version", req.Version}
	if req.RC != "" {
		args = append(args, "--rc", req.RC)
	}
	if req.To != "" {
		args = append(args, "--to", req.To)
	}
	if req.Stage != "" {
		args = append(args, "--stage", req.Stage)
	}
	if req.ObserveMinutes > 0 {
		args = append(args, "--minutes", strconv.Itoa(req.ObserveMinutes))
	}
	return append(args, "--events", eventsPath)
}

func releaseJobUnitName(id string) string { return "kite-release-" + id }

func clampInt(v, def, lo, hi int) int {
	if v <= 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// 单元环境白名单：生产 SSH 的共享连接路径必须透传（整次发布只用一条连接），其余按需配置。
var releaseJobBaseEnv = []string{"PATH", "HOME", "LANG", "SSH_AUTH_SOCK", "KITE_PROD_SSH_CONTROL_PATH"}

func (m *releaseJobManager) unitEnv(jobDir string) []string {
	var env []string
	seen := map[string]bool{}
	for _, k := range append(append([]string{}, releaseJobBaseEnv...), m.envPass...) {
		if seen[k] || k == "TMPDIR" || !releaseEnvKey.MatchString(k) {
			continue
		}
		seen[k] = true
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	return append(env, "TMPDIR="+filepath.Join(jobDir, "tmp"))
}

// ── 事件与输出读取 ─────────────────────────────────────────────────────────────

// readEventLines 返回 events.jsonl 从 from 行起的至多 JobEventsMaxLines 行（总字节受限、已脱敏）与总行数。
// 超长行（>64KB）用占位 {"truncated":true,"bytes":N} 替代但仍正确计数；脱敏发生在截断 / 计字节之前。
func readEventLines(path string, from int) (lines []string, total int) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	if from < 0 {
		from = 0
	}
	r := bufio.NewReaderSize(f, 64<<10)
	size := 0
	for {
		line, tooLong, n, err := readBoundedLine(r, releaseJobEventLineMax)
		if n > 0 {
			text := strings.TrimSpace(line)
			if tooLong {
				text = fmt.Sprintf(`{"truncated":true,"bytes":%d}`, n)
			} else {
				text = redact.String(text)
			}
			if text != "" {
				if total >= from && len(lines) < wire.JobEventsMaxLines && size+len(text) <= releaseJobEventsMaxBytes {
					lines = append(lines, text)
					size += len(text)
				}
				total++
			}
		}
		if err != nil {
			return lines, total
		}
	}
}

// readBoundedLine 读一行；只保留前 max 字节，超出的部分读掉丢弃，返回整行长度 n 与是否超长。
func readBoundedLine(r *bufio.Reader, max int) (line string, tooLong bool, n int, err error) {
	var sb strings.Builder
	for {
		chunk, isPrefix, e := r.ReadLine()
		n += len(chunk)
		if sb.Len() < max {
			room := max - sb.Len()
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			sb.Write(chunk)
		}
		if e != nil {
			return sb.String(), n > max, n, e
		}
		if !isPrefix {
			return sb.String(), n > max, n, nil
		}
	}
}

// readRedactedTail 读文件末尾一个较大的窗口，**先脱敏再截断**到 n 字节——先截断会把一枚密钥劈成两半，
// 让残片躲过脱敏规则。
func readRedactedTail(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := fi.Size() - releaseJobTailWindow
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return ""
	}
	text := redact.String(strings.ToValidUTF8(string(buf), ""))
	if off > 0 {
		// 窗口起点可能落在一行中间，丢掉第一个不完整行。
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	if len(text) > n {
		text = strings.ToValidUTF8(text[len(text)-n:], "")
	}
	return text
}

// ── 配置解析 ───────────────────────────────────────────────────────────────────

// parseReleaseEntries 解析 KITE_DAEMON_RELEASE_ENTRIES：`名字=绝对路径,名字=绝对路径`。
// 非法项（名字不合规、路径非绝对、不在专用发布 checkout 根内）直接报错，不静默丢弃——
// 发布入口的配置错误必须在启动时可见。checkoutRoot 为空时不做包含检查（仅测试）。
func parseReleaseEntries(raw, checkoutRoot string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range splitCSV(raw) {
		name, path, ok := strings.Cut(item, "=")
		name, path = strings.TrimSpace(name), strings.TrimSpace(path)
		if !ok || !wire.ValidJobEntryName(name) {
			return nil, fmt.Errorf("KITE_DAEMON_RELEASE_ENTRIES: 入口项 %q 格式应为 名字=绝对路径", item)
		}
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("KITE_DAEMON_RELEASE_ENTRIES: 入口 %q 的路径必须是绝对路径", name)
		}
		path = filepath.Clean(path)
		if checkoutRoot != "" && !pathWithin(checkoutRoot, path) {
			return nil, fmt.Errorf("KITE_DAEMON_RELEASE_ENTRIES: 入口 %q 必须位于专用发布目录 %s 内（不得指向开发 checkout）", name, checkoutRoot)
		}
		out[name] = path
	}
	return out, nil
}

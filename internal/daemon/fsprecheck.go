package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 受保护目录授权预检（macOS TCC）─────────────────────────────────────────
//
// 根因（用户 mac 真机闭环确认）：macOS TCC「文件与文件夹」保护对 daemon（launchd 上下文）进程的
// 受保护目录访问是**挂起形态**——syscall 挂到用户在弹窗上应答为止。远程用户看不到那块屏 →
// 首次远程扫描 ~/Documents 就永久卡圈。
//
// 修法：daemon 启动早期主动对常用受保护目录各做一次试探访问（真 ReadDir，会触发 TCC 弹窗），
// 把授权弹窗**提前到接入时**（此刻人在 mac 前）；试探结果（通过/待授权/被拒）作为机器能力随
// hello / fs.auth.updated 上报 relay，web 在新开终端与选目录面显示授权待办 + 修复指引。
//
// 边界：daemon 不绕过/伪造 TCC（预检只是把系统弹窗提前到有人在场的时机）；非 darwin 无此预检路
// （no-op）；受保护目录不进扫描剪枝表（授权后应能扫到）。

const (
	// fsPrecheckObserve 试探观察窗：窗口内没归位即先标「待授权」（弹窗待决 / 无人应答）。
	fsPrecheckObserve = 2 * time.Second
	// fsPrecheckRecheck 未通过目录的周期复检间隔：用户经「系统设置」放行（而非点弹窗）时没有
	// syscall 归位信号可等，靠周期复检收敛到已通过、免重启。已通过目录不复检（零成本稳态）。
	fsPrecheckRecheck = 60 * time.Second
	// fsPrecheckMaxParked 每目录并行在途（含挂死未归位）试探上限：挂死试探永不归位时，复检仍能
	// 发起新试探（否则「经系统设置放行」永远收敛不了——新 ReadDir 会立即成功），但泄漏必须有界：
	// 达上限后不再叠加，等已挂的归位。上限小（挂死 syscall 归位即全部回收）。
	fsPrecheckMaxParked = 3
)

// 目录授权三态。
const (
	fsAuthGranted = "granted" // 可访问（或目录不存在——无需授权，不当待办）
	fsAuthPending = "pending" // 观察窗超时未归位：弹窗待决（或挂载无响应），待用户应答
	fsAuthDenied  = "denied"  // 明确权限拒绝（用户点了「不允许」/ 系统策略拒）
)

// fsPrecheckDirs 返回本机需预检的受保护常用目录（展示名 → 绝对路径）。与真机实测挂死点对齐：
// ~/Documents、~/Downloads 实测无限阻塞，~/Desktop 同属 TCC「文件与文件夹」保护组。
func fsPrecheckDirs() map[string]string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return map[string]string{
		"~/Documents": filepath.Join(home, "Documents"),
		"~/Downloads": filepath.Join(home, "Downloads"),
		"~/Desktop":   filepath.Join(home, "Desktop"),
	}
}

// fsPrecheck 维护受保护目录的授权状态机。所有试探走真 syscall（不裹 guardedFS）——观察超时由
// 本结构自己做，syscall 留在 worker goroutine 里等**真实归位**（用户点弹窗）后据结果收敛状态；
// 每目录至多一枚在途试探（inflight 守门），泄漏有界。
type fsPrecheck struct {
	fs       fsOps
	log      *zap.Logger
	onChange func([]string) // 待办集变化回调（已排序快照）；nil 安全

	mu       sync.Mutex
	state    map[string]string // 展示名 → fsAuth*（初始无键 = 未探测过）
	inflight map[string]int    // 展示名 → 在途试探数（≤ fsPrecheckMaxParked，泄漏有界）
	dirs     map[string]string // 展示名 → 绝对路径
}

func newFSPrecheck(dirs map[string]string, fs fsOps, log *zap.Logger, onChange func([]string)) *fsPrecheck {
	return &fsPrecheck{
		fs: fs, log: log, onChange: onChange,
		state: map[string]string{}, inflight: map[string]int{}, dirs: dirs,
	}
}

// Pending 返回当前待办目录展示名（pending + denied，排序稳定），作 hello.FsAuthPending /
// fs.auth.updated 的口径。空切片时回 nil（wire omitempty 省略）。
func (p *fsPrecheck) Pending() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pendingLocked()
}

func (p *fsPrecheck) pendingLocked() []string {
	var out []string
	for name, st := range p.state {
		if st == fsAuthPending || st == fsAuthDenied {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// setState 落一个目录的新状态；待办集变化时**持锁**回调 onChange——序化保证多枚并发试探的
// 上报帧按状态演进顺序发出（乱序会让 relay 端以旧盖新、永久丢待办项）。onChange 只做帧构造 +
// 入发送队列（不回调回本结构），无死锁面。
func (p *fsPrecheck) setState(name, st string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.pendingLocked()
	p.state[name] = st
	after := p.pendingLocked()
	if !slices.Equal(before, after) && p.onChange != nil {
		p.onChange(after)
	}
}

// emitCurrent 无条件重报现态（周期自愈）：上行队列满时 emit 会静默丢帧，而授权待办是状态边沿
// （丢了就再无事件纠正）——每个复检周期重报一次，relay 侧幂等（只在真变化时广播）。
func (p *fsPrecheck) emitCurrent() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onChange != nil {
		p.onChange(p.pendingLocked())
	}
}

// runOnce 对所有「未通过且在途试探未达上限」的目录各发起一次试探。
func (p *fsPrecheck) runOnce() {
	p.mu.Lock()
	var todo [][2]string
	for name, path := range p.dirs {
		if p.state[name] == fsAuthGranted || p.inflight[name] >= fsPrecheckMaxParked {
			continue
		}
		p.inflight[name]++
		todo = append(todo, [2]string{name, path})
	}
	p.mu.Unlock()
	for _, t := range todo {
		go p.probe(t[0], t[1])
	}
}

// probe 试探一个目录：真 ReadDir（触发 TCC 弹窗）→ 观察窗内归位按结果落态；超窗先标 pending
// （此刻 web 已可显示待办 + 指引），继续等 syscall 真归位（用户应答弹窗）后按最终结果收敛。
func (p *fsPrecheck) probe(name, path string) {
	defer func() {
		p.mu.Lock()
		if p.inflight[name] > 0 {
			p.inflight[name]--
		}
		p.mu.Unlock()
	}()
	ch := make(chan error, 1)
	go func() {
		_, err := p.fs.ReadDir(path)
		ch <- err
	}()
	timer := time.NewTimer(fsPrecheckObserve)
	defer timer.Stop()
	var err error
	select {
	case err = <-ch:
	case <-timer.C:
		p.setState(name, fsAuthPending)
		if p.log != nil {
			p.log.Info("受保护目录访问待授权（弹窗待决）", zap.String("dir", name))
		}
		err = <-ch // 等 syscall 真归位：用户点「允许」→ nil；点「不允许」→ 权限错
	}
	switch {
	case err == nil:
		p.setState(name, fsAuthGranted)
	case os.IsNotExist(err):
		p.setState(name, fsAuthGranted) // 目录不存在：无需授权，不当待办
	case os.IsPermission(err):
		p.setState(name, fsAuthDenied)
		if p.log != nil {
			p.log.Warn("受保护目录访问被拒（需在系统设置放行）", zap.String("dir", name))
		}
	default:
		// 其它 IO 错（非权限语义）：不确定是授权问题，不误报待办。
		p.setState(name, fsAuthGranted)
	}
}

// loop 启动即预检一轮，之后按 fsPrecheckRecheck 周期复检未通过目录（含 pending 挂死中——经系统
// 设置放行时挂死试探可能永不归位，新试探会立即成功收敛；含 denied——同样无归位信号可等）+
// 周期重报现态（自愈队列满丢帧）。全通过后 runOnce 零 FS IO，只剩每分钟一帧幂等重报。
func (p *fsPrecheck) loop(ctx context.Context) {
	p.runOnce()
	ticker := time.NewTicker(fsPrecheckRecheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.runOnce()
			p.emitCurrent()
		}
	}
}

// startFSPrecheck 在 darwin 上装配并启动预检；其余平台 no-op（fsPre 保持 nil，
// hello 不带 fsAuthPending——与旧 daemon 同形）。状态变化即上报 relay（断连时丢弃无妨：重连 hello
// 必携带全量现态，收敛有保证）。
func (l *RelayLink) startFSPrecheck(ctx context.Context) {
	if runtime.GOOS != "darwin" {
		return
	}
	dirs := fsPrecheckDirs()
	if len(dirs) == 0 {
		return
	}
	l.fsPre = newFSPrecheck(dirs, osFS{}, l.log, func(pending []string) {
		if f, err := wire.NewFrame(wire.TypeFsAuthUpdated, wire.FsAuthUpdated{Pending: pending}); err == nil {
			l.emit(f)
		}
	})
	go l.fsPre.loop(ctx)
}

// fsAuthPendingSnapshot 取当前待办快照给 hello（非 darwin / 未启用时 nil → omitempty 省略）。
func (l *RelayLink) fsAuthPendingSnapshot() []string {
	if l.fsPre == nil {
		return nil
	}
	return l.fsPre.Pending()
}

package daemon

import (
	"errors"
	"os"
	"sync"
	"time"
)

// ── 带超时的 FS 访问原语（远程 FS 抗挂死）────────────────────────────────
//
// 根因：单次 os.Stat / os.ReadDir 在 macOS TCC 授权待决（弹窗等用户应答）、断连网络挂载、
// 休眠外置盘等场景可**无限阻塞**——任何「循环顶部查预算」的写法都拦不住循环体内的一次挂死
// syscall，扫描 goroutine 永不返回、响应永不发出；若挂死发生在 relay link 读循环内联路径上，
// 更会拖停 ping → relay 判死 → 整机断链（次生灾难）。
//
// 修法：所有面向用户请求的 FS 读一律走本文件的超时原语——worker goroutine 真跑 syscall，
// 调用方 select 观察结果或定时器。超时后调用方立刻拿到 errFSOpTimeout 继续推进；挂死的
// worker goroutine 属**有界泄漏**（每个挂死目录至多一条，调用方须据 errFSOpTimeout 跳过该
// 子树、不再重试同一目录），syscall 终归返回（用户点了授权 / 挂载恢复）时自然回收。

// errFSOpTimeout 表示单次 FS 操作超出 deadline（目录不可达：授权待决 / 挂载无响应）。
// 调用方据此把该目录按「不可访问」跳过并诚实标注截断，**不得**对同一目录重试（防泄漏无界）。
var errFSOpTimeout = errors.New("文件系统操作超时")

// fsOps 抽象本包用到的阻塞型 FS 读操作，供单测注入可控挂死实现（不依赖真挂死目录）。
type fsOps interface {
	Stat(path string) (os.FileInfo, error)
	ReadDir(path string) ([]os.DirEntry, error)
}

// osFS 是生产实现：直通 os 包。
type osFS struct{}

func (osFS) Stat(p string) (os.FileInfo, error)      { return os.Stat(p) }
func (osFS) ReadDir(p string) ([]os.DirEntry, error) { return os.ReadDir(p) }

// fsCall 在 worker goroutine 里跑 fn，最多等 d：超时回 errFSOpTimeout（worker 有界泄漏，见文件头）。
func fsCall[T any](d time.Duration, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1) // 缓冲 1：超时后 worker 仍可无阻塞归位退出
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-timer.C:
		var zero T
		return zero, errFSOpTimeout
	}
}

// guardedHandler 把整个 FS 请求 handler 裹上整体硬顶：超窗回 onTimeout 构造的诚实错误响应
// （带 ReqID 关联），响应协议无黑洞——这是逐操作 deadline 之外的兜底（handler 内部含
// EvalSymlinks 等未逐一裹超时的路径时仍必回包）。
func guardedHandler[Req, Resp any](hardCap time.Duration, handler func(Req) Resp, onTimeout func(Req) Resp) func(Req) Resp {
	return func(req Req) Resp {
		resp, err := fsCall(hardCap, func() (Resp, error) { return handler(req), nil })
		if err != nil {
			return onTimeout(req)
		}
		return resp
	}
}

// hungFSPaths 记录「已有一枚挂死 worker 在途」的路径（全局，跨请求）：同一挂死目录被反复请求
// （用户点重试 / 多面板 / 周期扫描）时**快速失败**而不再叠加新 worker——把泄漏上界从「每次请求
// 各泄漏一批」收敛为「每挂死路径全局至多一条」。挂死 syscall 终归位（授权 / 挂载恢复）时移除
// 标记，下一次请求真探测、自然恢复。
var hungFSPaths sync.Map // path → struct{}

// guardedFS 给内层 fsOps 的每次操作加逐操作 deadline。零值不可用，必须带 inner + opTimeout。
type guardedFS struct {
	inner     fsOps
	opTimeout time.Duration
}

func (g guardedFS) Stat(p string) (os.FileInfo, error) {
	return guardedOp(p, g.opTimeout, func() (os.FileInfo, error) { return g.inner.Stat(p) })
}

func (g guardedFS) ReadDir(p string) ([]os.DirEntry, error) {
	return guardedOp(p, g.opTimeout, func() ([]os.DirEntry, error) { return g.inner.ReadDir(p) })
}

// guardedOp 是带「挂死路径登记」的 fsCall：已知挂死路径直接快速失败（零新泄漏）；新超时的路径
// 登记进 hungFSPaths，其 worker 归位时注销。
func guardedOp[T any](path string, d time.Duration, fn func() (T, error)) (T, error) {
	if _, hung := hungFSPaths.Load(path); hung {
		var zero T
		return zero, errFSOpTimeout // 已有挂死 worker 在途：快速失败，不叠加
	}
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		hungFSPaths.Delete(path) // 归位（无论多晚）：撤挂死标记，后续请求真探测。Delete 先于 ch 发送
		ch <- result{v, err}
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-timer.C:
		hungFSPaths.Store(path, struct{}{})
		// 归位/超时竞态收口：Store 后再非阻塞收一次——若 worker 恰在此刻归位（其 Delete 可能先于
		// 本 Store 执行、留下永久假标记），这里能看到结果：撤标记、按真实结果返回，无假标记残留。
		select {
		case r := <-ch:
			hungFSPaths.Delete(path)
			return r.v, r.err
		default:
		}
		var zero T
		return zero, errFSOpTimeout
	}
}

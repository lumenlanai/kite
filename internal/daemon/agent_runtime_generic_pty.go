package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// 交互会话（PTY）用受管那份的入口与存活引用。
//
// 一次性调用走 managedCmd（起进程后把存活标记提升成 <pid>-<创建时间>）；PTY 由 creack/pty / ConPTY
// 自己起进程，拿不到同一个提升时机，所以这里在起 TUI 之前写一份 pending 标记，并在会话活着期间定时续期
// （pending 的存活判定是「十分钟内改过」），会话 goroutine 收尾时删掉。回收只删没有存活标记的目录，
// 所以用户正开着的对话不会因为升级、回收而换掉二进制（I4）。

// vendorTermPinRefresh 是 pending 标记的续期间隔，远小于 runtimeMarker.Live 的十分钟窗口。
const vendorTermPinRefresh = 2 * time.Minute

// vendorTermPin 钉住一次 PTY 会话所用的受管版本目录。nil 表示这次没走受管那份，release 是空操作。
type vendorTermPin struct {
	marker string
	stop   chan struct{}
	once   sync.Once
}

// pinManagedTermLaunch 为 PTY 会话解析这一家要起的那一份：
//   - DSH 不走 PTY（ACP），原样返回；
//   - 受管的家本机没有一版能用（低于 minVersion 或损坏）时，先经共用准备入口在预算内装好；
//   - 现在用云鸢装的那份 → 返回其绝对入口（npm_tree 为自带 Node + 脚本入口）并钉住版本目录；
//   - 否则照旧用电脑上自己装的那份（spec 原样返回）。
func pinManagedTermLaunch(ctx context.Context, vendor string, spec AgentSpec) (AgentSpec, []string, *vendorTermPin, error) {
	if isSelfRuntime(wire.VendorOf(vendor)) {
		return spec, nil, nil, nil
	}
	if _, ok := agents.Lookup(wire.VendorOf(vendor)); !ok {
		return spec, nil, nil, nil
	}
	// 准备失败不挡启动：受管标记随之不成立时，下面照旧用本机自己装的那份。
	_ = prepareManagedLaunch(ctx, vendor)
	if !isManagedAgentVendor(vendor) {
		return spec, nil, nil, nil
	}
	lockPath, ok := managedRuntimeLockPath(vendor)
	if !ok {
		return spec, nil, nil, errRuntimeUnavailable
	}
	lock, err := lockRuntimeFile(ctx, lockPath, false, true)
	if err != nil {
		return spec, nil, nil, errors.Join(errRuntimeMarkerFailed, err)
	}
	defer func() { _ = lock.Close() }()
	launch, err := resolveVendorManagedLaunch(vendor)
	if err != nil {
		return spec, nil, nil, err
	}
	marker, err := writeVendorPending(filepath.Dir(filepath.Clean(launch.VendorDir)), launch.VendorDir)
	if err != nil {
		return spec, nil, nil, errors.Join(errRuntimeMarkerFailed, err)
	}
	pin := &vendorTermPin{marker: marker, stop: make(chan struct{})}
	go pin.keepAlive()
	spec.Bin = launch.Exe
	return spec, append([]string(nil), launch.Prefix...), pin, nil
}

func (p *vendorTermPin) keepAlive() {
	t := time.NewTicker(vendorTermPinRefresh)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case now := <-t.C:
			_ = os.Chtimes(p.marker, now, now)
		}
	}
}

// release 在会话进程退出（或没能起来）之后删掉存活标记。幂等。
func (p *vendorTermPin) release() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		close(p.stop)
		_ = os.Remove(p.marker)
	})
}

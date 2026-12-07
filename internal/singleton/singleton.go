// Package singleton 提供「本机同一时刻只跑一个 kite 接入实例」的进程级互斥。
//
// 为什么需要它：launcher 此前没有任何重复启动保护。两条自启并存（计划任务 + HKCU Run）、
// 或者「自启已经拉起一个、用户又手动跑了一次安装脚本」，都会各起一个 launcher，各自 supervise
// 一个 daemon。两个 daemon 抢同一个 relay 连接槽互相顶替，机器在机群里表现为时断时续——
// relay 侧只能检测双实例，因此由本地锁拦住额外的实例。
// 2026-08-07 用户的 Windows 机上实见 2 个 launcher + 2 个 daemon，即此。
//
// 🔴 设计红线：**锁机制本身出问题时必须放行启动**。
//
// 锁的价值是防止第二个实例，代价上限必须止步于「没防住」；绝不能因为拿不到文件句柄、文件系统不支持
// advisory lock、或权限异常，就让一台本来能连上的机器起不来——那是把「偶尔互顶」换成「彻底掉线」，
// 得不偿失。所以 Acquire 的错误路径一律返回 held=false + err，由调用方**继续启动**。
// 只有明确观测到「锁被另一个活着的进程持有」才返回 busy。
package singleton

import (
	"fmt"
	"os"
	"path/filepath"
)

// Release 释放已取得的实例锁。进程退出时操作系统也会自动释放（advisory lock 随 fd 关闭而释放），
// 所以即便调用方忘了调，也不会留下需要人工清理的陈旧锁——这是选 OS 级文件锁而非 pid 文件的原因。
type Release func()

// Acquire 尝试取得 path 上的独占实例锁。
//
// 三种返回，调用方必须区别对待：
//   - held=true, busy=false, err=nil：拿到锁，独占运行；退出前调 release。
//   - held=false, busy=true, err=nil：**另一个实例正在运行**，调用方应干净退出（exit 0，不是错误）。
//   - held=false, busy=false, err!=nil：锁机制不可用，调用方**必须照常启动**（见包注释红线）。
func Acquire(path string) (release Release, busy bool, err error) {
	if path == "" {
		return nil, false, fmt.Errorf("singleton: 锁路径为空")
	}
	if mkErr := os.MkdirAll(filepath.Dir(path), 0o755); mkErr != nil {
		return nil, false, fmt.Errorf("singleton: 建锁目录失败: %w", mkErr)
	}
	f, openErr := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if openErr != nil {
		return nil, false, fmt.Errorf("singleton: 打开锁文件失败: %w", openErr)
	}
	locked, lockErr := tryLock(f)
	if lockErr != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("singleton: 加锁失败: %w", lockErr)
	}
	if !locked {
		_ = f.Close()
		return nil, true, nil
	}
	noteHeld(f)
	return func() {
		unlock(f)
		_ = f.Close()
		noteReleased()
	}, false, nil
}

// LockPath 返回本机接入实例锁的约定路径：与 daemon payload 同目录，随安装目录走。
// 放这里而不是临时目录：它必须和「这一份安装」绑定，同机多份独立安装（不同 KITE_DAEMON_PAYLOAD_DIR）
// 本就该各跑各的，共用一把锁反而会互相误伤。
func LockPath(payloadDir string) string {
	return filepath.Join(payloadDir, "kite-instance.lock")
}

// KeepAcrossExec 清除锁 fd 上的 close-on-exec 标志，让锁在 syscall.Exec 替换进程映像后继续有效。
//
// 为什么必须显式做：Go 的 os.OpenFile 默认带 O_CLOEXEC，而 unix 版 launcher 做完回滚决策后会 exec 成
// daemon（进程映像被替换、launcher 自身消失）。若不清这个标志，锁会随 fd 在 exec 时关闭而释放——
// 闸门在最需要它的那一刻自己开了，第二个 launcher 照样能起来。
//
// Windows 无 exec 语义（launcher 常驻自排重启循环），该函数是空操作。
// 失败只回错误、不影响已持有的锁：调用方按「闸门降级为无效」处理即可，绝不因此不启动。
func KeepAcrossExec(release Release) error { return keepAcrossExec(release) }

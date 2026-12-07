package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/selfupdate"
)

// 配置目录锁和 relay 范围锁必须在凭据读取和连接之前持有。
// 人工启动遇锁立即退出，服务管理器启动则等待接管。

// instanceLockRetry 等待接管的重试间隔。
var instanceLockRetry = 30 * time.Second

// waitLockAt 获取 `<dir>/<role>.lock` 排他锁的公共等待循环：
//   - 首实例：立即返回 (释放函数, true)。
//   - 锁被占：warn 一次（busyMsg），每 30s 重试直到接管或 ctx 取消（返回 false = 收到停止信号）。
//   - 锁基建异常：拒绝启动。
func waitLockAt(ctx context.Context, log *zap.Logger, dir, role, busyMsg string) (release func(), ok bool) {
	return waitLockAtMode(ctx, log, dir, role, busyMsg, os.Getenv("KITE_DAEMON_MANAGED") == "1")
}

func waitLockAtMode(ctx context.Context, log *zap.Logger, dir, role, busyMsg string, managed bool) (release func(), ok bool) {
	try := func() (func(), bool, error) {
		lock, held, err := selfupdate.TryInstanceLock(dir, role)
		if err != nil || !held {
			return nil, false, err
		}
		return lock.Release, true, nil
	}
	rel, held, err := try()
	if err != nil {
		log.Error("单实例锁不可用，停止启动", zap.String("dir", dir), zap.String("role", role), zap.Error(err))
		fmt.Fprintln(os.Stderr, "无法取得云鸢的运行锁：", filepath.Join(dir, role+".lock"), err)
		return func() {}, false
	}
	if held {
		return rel, true
	}
	if !managed {
		path := filepath.Join(dir, role+".lock")
		owner := "持锁进程未知"
		if pid := selfupdate.InstanceLockOwner(path); pid != 0 {
			owner = fmt.Sprintf("持锁进程 PID %d", pid)
		}
		fmt.Fprintf(os.Stderr, "云鸢已在运行（%s，锁文件 %s）；请先停掉在跑的云鸢再启动。\n", owner, path)
		return func() {}, false
	}
	log.Warn(busyMsg, zap.String("lock", filepath.Join(dir, role+".lock")), zap.Duration("retry", instanceLockRetry))
	ticker := time.NewTicker(instanceLockRetry)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return func() {}, false
		case <-ticker.C:
			rel, held, err := try()
			if err != nil {
				log.Error("单实例锁重试失败，停止启动", zap.String("role", role), zap.Error(err))
				return func() {}, false
			}
			if held {
				log.Info("前一实例已退出，本实例接管（单实例锁已获得）", zap.String("role", role))
				return rel, true
			}
		}
	}
}

// waitLegacyIdentityLock uses the exact legacy cache path and lock key.
// It runs after credentials establish the machine ID, before any relay link.
func waitLegacyIdentityLock(ctx context.Context, log *zap.Logger, machineID, relayURL string) (func(), bool) {
	base, err := os.UserCacheDir()
	if err != nil || base == "" || machineID == "" {
		fmt.Fprintln(os.Stderr, "无法确定云鸢的旧版运行锁，停止启动。")
		return func() {}, false
	}
	return waitLockAtMode(ctx, log, filepath.Join(base, "kite-daemon"), identityLockRole(machineID, relayURL), "等待之前运行的云鸢退出", true)
}

// waitInstanceLock 获取本机 daemon 的 conf 目录单实例锁（防同配置双开）。
func waitInstanceLock(ctx context.Context, log *zap.Logger) (release func(), ok bool) {
	dir := filepath.Dir(daemonConfPath())
	if dir == "" || dir == "." {
		log.Error("取不到配置目录，停止启动")
		return func() {}, false
	}
	return waitLockAt(ctx, log, dir, "daemon",
		"检测到同配置的另一 kite-daemon 实例正在运行（单实例锁被占）——本实例进入等待接管模式，"+
			"不连 relay、不互顶；对方退出后自动接管。若非预期，请检查是否重复安装了服务/计划任务（如 systemd + 手动进程、"+
			"schtasks + HKCU Run 双注册），多余的一套请卸载")
}

// identityLockRole 身份锁文件名（role）：`identity-<hash12>`，key = machineID + relayURL。
// relayURL 参与 key：互顶的本质是「同身份连同一 relay」，隔离 relay 的自验实例不互斥。
func identityLockRole(machineID, relayURL string) string {
	sum := sha256.Sum256([]byte(machineID + "\n" + relayURL))
	return "identity-" + hex.EncodeToString(sum[:])[:12]
}

// identityLockDir 固定在用户主目录，不随 XDG_CACHE_HOME 等缓存设置改变。
func identityLockDir() string {
	base, err := os.UserHomeDir()
	if err != nil || base == "" {
		return ""
	}
	return filepath.Join(base, ".kite-daemon", "locks")
}

// waitIdentityLock 获取第二把锁。启动时使用 relay 范围键，以覆盖首次入册身份尚未知的情况。
func waitIdentityLock(ctx context.Context, log *zap.Logger, machineID, relayURL string) (release func(), ok bool) {
	if machineID == "" {
		log.Error("机器身份未知，停止启动")
		return func() {}, false
	}
	dir := identityLockDir()
	if dir == "" {
		fmt.Fprintln(os.Stderr, "无法确定云鸢的运行锁目录，停止启动。")
		return func() {}, false
	}
	return waitLockAt(ctx, log, dir, identityLockRole(machineID, relayURL),
		"检测到同一机器身份（machineID+relay）的另一 kite-daemon 实例正在运行（身份锁被占）——本实例进入"+
			"等待接管模式，不连 relay、不互顶（第二实例连上只会顶掉对方长连接、令在跑会话断流）。对方退出后自动接管。"+
			"若非预期，请检查是否以自定义 KITE_DAEMON_CONF_FILE 或重复服务注册起了第二份 daemon，多余的一套请停掉")
}

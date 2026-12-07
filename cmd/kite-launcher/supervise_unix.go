//go:build !windows

package main

import (
	"log"
	"os"
	"syscall"
	"time"
)

// superviseLoop（unix）= 回滚决策 + **exec** payload daemon。
//
// 模型：systemd `--user`（Restart=always）/ launchd（KeepAlive）把 **launcher** 当 ExecStart。
// launcher 做完回滚决策后 syscall.Exec 用 daemon 镜像**替换自身进程**——daemon 退出/崩溃时 supervisor
// 重拉的是 ExecStart=launcher，于是每次重启都先过 launcher 的回滚决策。无需 launcher 常驻、无需
// daemon-reload。这把「重启循环」交给成熟的 supervisor，launcher 只负责每轮的决策与替换。
func superviseLoop(dir, daemonPath string, logger *log.Logger) {
	for delay := 5 * time.Second; ; {
		decideRollback(dir, daemonPath, logger)
		if _, err := os.Stat(daemonPath); err == nil {
			break
		} else {
			logger.Printf("payload daemon 不可用：%v，%v 后重试", err, delay)
		}
		// poll-ok: payload 文件重新出现是主信号；有界退避轮询安装目录。
		time.Sleep(delay)
		delay = nextMissingBackoff(delay)
	}

	logger.Printf("exec payload daemon：%s", daemonPath)
	// 透传当前环境（含 systemd 注入的 KITE_DAEMON_CONF_FILE 等）。argv[0]=daemonPath，无子命令 →
	// daemon main() 默认常驻循环（自带 SIGINT/SIGTERM graceful，supervisor stop 时干净退）。
	_ = os.Setenv("KITE_DAEMON_MANAGED", "1")
	if err := syscall.Exec(daemonPath, []string{daemonPath}, os.Environ()); err != nil {
		logger.Printf("FATAL exec payload daemon 失败：%v", err)
		os.Exit(1)
	}
}

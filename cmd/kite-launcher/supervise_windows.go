//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/internal/winlog"
)

// restartBackoff 是 Windows 自排重启的最小间隔（防崩溃循环把 CPU 打满；对齐 systemd RestartSec=5）。
const restartBackoff = 5 * time.Second

// createNoWindow 让 spawn 的子进程**不分配可见控制台窗口**。
// 此前 launcher 起 daemon 继承自己的控制台 stdout/stderr → 真机弹出一个可见 cmd 窗口、关窗即整树退
// （「关窗就离线」的根因之一）。加此标志 + 重定向输出到持久日志文件，彻底脱离控制台。
const createNoWindow = 0x08000000

// superviseLoop（windows）= 自排重启循环。
//
// Windows **无进程级 supervisor**（schtasks ONLOGON / HKCU Run 只在登录时拉一次），故 launcher 必须
// 自己常驻、spawn payload daemon、wait、退出后再决策+重拉——**不让真 daemon 自己 spawn 自己**（那样
// 新版崩在启动早期就彻底失联直到下次物理登录）。launcher 永不自更新、逻辑极简，崩的概率远低于业务
// daemon，是 Windows 上「总能起来做回滚」的兜底。
//
// 本循环骨架与 Unix 一致，回滚决策在拉起 payload 前运行；
// 回滚语义，agent 在 Linux 真栈验 decideRollback 逻辑、Windows 路径仅保证编译 + 结构正确。
func superviseLoop(dir, daemonPath string, logger *log.Logger) {
	delay := restartBackoff
	for {
		decideRollback(dir, daemonPath, logger)

		if _, err := os.Stat(daemonPath); err != nil {
			logger.Printf("payload daemon 不存在：%s（%v）——%v 后重试", daemonPath, err, delay)
			time.Sleep(delay)
			delay = nextMissingBackoff(delay)
			continue
		}

		delay = restartBackoff
		logger.Printf("启动 payload daemon：%s", daemonPath)
		cmd := exec.Command(daemonPath)
		_ = os.Setenv("KITE_DAEMON_MANAGED", "1")
		cmd.Env = os.Environ()
		// 脱离控制台：
		//   - CREATE_NO_WINDOW：不给 daemon 分配可见控制台窗口（关掉「装完弹 cmd 窗口」根因）。
		//   - 不继承本进程 stdout/stderr，改把 daemon 早期 stderr（panic / 配置错，发生在 daemon 自身
		//     文件 logger 初始化之前）重定向到持久日志文件 daemon-stdio.log——否则脱离控制台后这段输出
		//     无人接、丢失（红线：诚实可排查）。daemon 自身结构化日志另落 daemon.log（见 daemon logging_windows.go）。
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
		if f, err := winlog.Open("daemon-stdio"); err == nil {
			cmd.Stdout = f
			cmd.Stderr = f
			runErr := cmd.Run()
			_ = f.Close()
			if runErr != nil {
				logger.Printf("payload daemon 退出：%v", runErr)
			} else {
				logger.Printf("payload daemon 退出（self-update 替换后退出会走这里，重拉新版）")
			}
		} else {
			// 持久 stdio 文件打不开：宁可不带输出也不弹窗（仍设 CREATE_NO_WINDOW，stdout/stderr 置 nil =
			// 子进程继承 NUL，不弹控制台）。诚实记一条 warn。
			logger.Printf("daemon stdio 日志文件打不开，daemon 输出将丢弃（不影响其自身 daemon.log）：%v", err)
			if err := cmd.Run(); err != nil {
				logger.Printf("payload daemon 退出：%v", err)
			} else {
				logger.Printf("payload daemon 退出（self-update 替换后退出会走这里，重拉新版）")
			}
		}
		time.Sleep(restartBackoff)
	}
}

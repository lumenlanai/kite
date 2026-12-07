// Command kite-launcher 是云鸢自更新的**防变砖兜底 supervisor**。
//
// 核心红线：launcher **永不自更新**。它是 supervisor entry point（systemd ExecStart /
// launchd ProgramArguments / Windows 自启项指向它），职责极简：
//
//  1. 启动早期读升级标记（kite-daemon.update-pending）；
//  2. 若「刚升级且新版连崩 N 次没在健康窗口内连回 relay 清标记」→ 把 .old 换回原名、把坏版本记入
//     failed-versions（防被反复推），即**回滚**；
//  3. 然后拉起 payload daemon（unix=exec 让 supervisor 管生命周期；windows=自排重启循环）。
//
// 为什么救砖逻辑放这而非 daemon 自己：daemon 若崩在 init/flag/panic-on-start（读回滚标记之前），
// 写在 daemon 里的回滚代码根本执行不到 = 永久砖。launcher 不自更新、逻辑极简，几乎不可能自身崩 →
// 它来当「永远能起来做回滚决策」的最后防线。
//
// launcher 不带任何业务逻辑、不连 relay、不读 daemon 配置，依赖仅 stdlib + internal/selfupdate
// （磁盘契约单一来源）——保持极小、极稳。
package main

import (
	"fmt"
	"log"
	"os"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/internal/singleton"
)

// launcherVersion 由 build 脚本 -ldflags "-X main.launcherVersion=..." 注入；本地构建为 dev。
// 与 daemon 同步嵌入基线 SemVer，省略候选版后缀。
var launcherVersion = "dev"

// launcherBuildRef 由 build 脚本注入（完整入参，含 -rcN）；仅供诊断溯源，不对外展示。launcher
// 永不自更新、不进签名清单、不参与版本比对，故仅在 `version` 输出附带便于现场排查。
var launcherBuildRef = ""

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			if launcherBuildRef != "" && launcherBuildRef != launcherVersion {
				fmt.Printf("kite-launcher %s (build %s)\n", launcherVersion, launcherBuildRef)
			} else {
				fmt.Println("kite-launcher", launcherVersion)
			}
			return
		}
	}

	// 日志 sink：Windows 落持久文件 %LOCALAPPDATA%\Kite\logs\launcher.log——
	// launcher 是 Windows 自启 entry，脱离控制台后 stderr 无人接、关窗即丢，没这份文件回滚/重启决策全无据。
	// 其它平台维持 stderr（systemd/launchd 已捕获持久化）。打开失败回落 stderr（诚实降级、绝不因日志失败而起不来）。
	sink, closeSink := launcherLogSink()
	defer closeSink()
	logger := log.New(sink, "[kite-launcher] ", log.LstdFlags)

	dir := selfupdate.PayloadDir()
	daemonPath := selfupdate.DaemonPath(dir)

	// launcher 加单实例锁，因为两条自启入口（计划任务 + HKCU Run）并存，
	// 手动安装也可能与自启同时发生。若这些入口各拉起一个 daemon，
	// 两个 daemon 会互相顶替，导致机器时断时续。relay 侧负责检测疑似双实例，
	// launcher 的本地锁负责拦住重复启动的实例。
	//
	// 🔴 锁不可用时**照常启动**：锁的价值止步于「防住第二个」，绝不能因为拿不到句柄或文件系统不支持
	// advisory lock 就让一台本来能连上的机器起不来——那是把「偶尔互顶」换成「彻底掉线」。
	if release, busy, lockErr := singleton.Acquire(singleton.LockPath(dir)); busy {
		logger.Printf("本机已有一个接入实例在运行，本次不重复启动（这是正常的幂等退出，不是错误）")
		return
	} else if lockErr != nil {
		logger.Printf("单实例闸不可用，按无闸继续启动（宁可偶发双实例，也不让机器起不来）：%v", lockErr)
	} else {
		defer release()
		// unix 上 launcher 随后 exec 成 daemon（自身进程消失）。Go 默认给 fd 带 O_CLOEXEC，
		// 不清掉的话锁会在 exec 那一刻随 fd 关闭而释放——闸门恰在最需要它的时候自己开了。
		// Windows 无 exec 语义，该调用是空操作。失败只降级为无闸，不影响启动。
		if keepErr := singleton.KeepAcrossExec(release); keepErr != nil {
			logger.Printf("单实例锁无法跨 exec 保持，闸门降级为无效（不影响本次启动）：%v", keepErr)
		}
	}

	// 拉起 payload（含每次启动的回滚决策）。unix 走 exec（本函数不返回，supervisor 据 ExecStart 重拉
	// launcher 实现重启循环）；windows 走自排重启循环（无进程级 supervisor）。
	superviseLoop(dir, daemonPath, logger)
}

// decideRollback 在拉起 payload 前做一次回滚决策（防变砖核心）。
//
// 无升级标记 = 稳态：直接放行（不计数、不回滚）。有标记 = 刚自更新、新版尚未确认健康：
//   - payload 二进制**不在磁盘上**：这不是崩溃循环，是新版落盘后文件被删（见下），立即回滚；
//   - 否则自增「带标记启动」尝试计数；
//   - ≤ MaxLaunchAttempts：给新版机会（它正常起来会在健康窗口内清标记 + 计数），放行拉起新版；
//   - > MaxLaunchAttempts：判新版崩溃循环 → 把目标版本记入 failed-versions（daemon 升级器据此拒再装）
//   - 把 .old 换回原名（回滚到旧版）+ 清标记/计数。无 .old 可回滚则仅清标记止损（诚实告警）。
//
// 缺失文件要立即回滚，不能当成崩溃循环重试：
// Windows 那条监督循环是「decideRollback → stat 不存在 → sleep 5s → continue」，每转一圈都自增一次
// 计数，而这些圈里**一次都没有把 payload 拉起来过**。于是 15 秒空转三圈就把额度烧光，打出
// 崩溃告警。即使 payload 曾启动并连上 relay，
// 随后 Windows Defender 的行为检测（Behavior:Win32/Winwebsec）把刚落盘的 exe 隔离删除了。
// 计数器数的是循环圈数、不是「真的拉起来过几次」，两件事就此混成一件：
// 结论（这版代码有问题）与事实（杀软删了文件）南辕北辙，还把该版本永久拉黑。
func decideRollback(dir, daemonPath string, logger *log.Logger) {
	p, present, err := selfupdate.ReadPending(dir)
	if !present {
		if err != nil {
			logger.Printf("读升级标记出错（按无标记处理）：%v", err)
		}
		recoverSteadyPayload(dir, daemonPath, logger)
		return // 稳态
	}

	// payload 不在磁盘上：一次都没拉起来过，谈不上「崩溃循环」。不计数、不空转，直接按
	// 「二进制被删」如实回滚——多转几圈只会把计数烧光并得出错误结论。
	if _, statErr := os.Stat(daemonPath); statErr != nil {
		rollbackVanishedPayload(dir, daemonPath, p, logger)
		return
	}

	n, berr := selfupdate.BumpAttempts(dir)
	if berr != nil {
		logger.Printf("自增启动尝试计数失败（仍据当前值判断）：%v", berr)
		n = selfupdate.ReadAttempts(dir)
	}
	logger.Printf("检测到升级标记 %s→%s，带标记启动第 %d 次（上限 %d）",
		p.FromVersion, p.ToVersion, n, selfupdate.MaxLaunchAttempts)

	if n <= selfupdate.MaxLaunchAttempts {
		return // 给新版机会：正常起来会清标记+计数；起不来下次再累加
	}

	// 超限 → 新版崩溃循环，回滚。
	oldPath := selfupdate.OldPath(dir)
	if _, statErr := os.Stat(oldPath); statErr != nil {
		// 无 .old 可回滚：清标记止损（不再无限计数），诚实告警——此机可能需重跑 install。
		logger.Printf("ALERT rollback-no-backup：新版 %s 连崩 %d 次但无 %s 可回滚，清标记止损；"+
			"如机器异常请重跑 install", p.ToVersion, n, selfupdate.OldSuffix)
		_ = selfupdate.ClearPending(dir)
		return
	}

	// 记坏版本（防 relay 反复推同一坏版本 → 反复变砖）+ 记下**为什么**，
	// 否则界面上所有回滚都长成同一句「已回滚」，读起来像「这版代码有问题」。
	if e := selfupdate.AddFailedVersion(dir, p.ToVersion); e != nil {
		logger.Printf("记录坏版本 %s 失败（不阻断回滚）：%v", p.ToVersion, e)
	}
	if e := selfupdate.RecordRollbackReason(dir, p.ToVersion, selfupdate.ReasonCrashLoop); e != nil {
		logger.Printf("记录回滚原因失败（不阻断回滚）：%v", e)
	}
	if e := os.Rename(oldPath, daemonPath); e != nil {
		// 回滚 rename 失败：清标记避免无限循环，但此机已处异常态，诚实告警。
		logger.Printf("ALERT rollback-failed：回滚 rename %s→%s 失败：%v", oldPath, daemonPath, e)
		_ = selfupdate.ClearPending(dir)
		return
	}
	logger.Printf("ALERT rolled-back：新版 %s 连崩 %d 次，已回滚到 %s（标记坏版本，不再自动重装该版本）",
		p.ToVersion, n, p.FromVersion)
	_ = selfupdate.ClearPending(dir)
}

// rollbackVanishedPayload 处理更新落盘后二进制从磁盘上消失的情况。
//
// 与崩溃循环分开处理，因为这两件事要用户做的事完全不同：崩溃循环要等一个修好的版本，
// 二进制被删要用户把安装目录加进杀毒软件白名单。混成一句「连崩 N 次」只会把人引到错的方向。
//
// 处置：立即把 .old 换回来（机器继续能用，不必空转等额度烧完），记坏版本 + 记真实原因。
// 仍然记坏版本，是因为不记的话 relay 会反复推同一个版本、每次都被删、每次都掉线一会儿；
// 而真实原因会经 daemon 上报到界面，用户看得见该去改什么。
func rollbackVanishedPayload(dir, daemonPath string, p selfupdate.Pending, logger *log.Logger) {
	oldPath := selfupdate.OldPath(dir)
	if _, statErr := os.Stat(oldPath); statErr != nil {
		// 连回滚源也没了：清标记止损，如实告警。此机需重跑 install。
		logger.Printf("ALERT payload-vanished-no-backup：新版 %s 的二进制在落盘后消失，且无 %s 可回滚；"+
			"清标记止损。多为杀毒软件隔离，请把安装目录加入白名单后重跑 install",
			p.ToVersion, selfupdate.OldSuffix)
		_ = selfupdate.ClearPending(dir)
		return
	}
	if e := selfupdate.AddFailedVersion(dir, p.ToVersion); e != nil {
		logger.Printf("记录坏版本 %s 失败（不阻断回滚）：%v", p.ToVersion, e)
	}
	if e := selfupdate.RecordRollbackReason(dir, p.ToVersion, selfupdate.ReasonPayloadVanished); e != nil {
		logger.Printf("记录回滚原因失败（不阻断回滚）：%v", e)
	}
	if e := os.Rename(oldPath, daemonPath); e != nil {
		logger.Printf("ALERT rollback-failed：回滚 rename %s→%s 失败：%v", oldPath, daemonPath, e)
		_ = selfupdate.ClearPending(dir)
		return
	}
	logger.Printf("ALERT rolled-back-payload-vanished：新版 %s 的二进制在落盘后从磁盘上消失（它并没有崩，"+
		"可能已经正常起来过），已回滚到 %s。这几乎总是杀毒软件把新落盘的可执行文件隔离了——"+
		"把安装目录加入白名单即可恢复自动升级", p.ToVersion, p.FromVersion)
	_ = selfupdate.ClearPending(dir)
}

// recoverSteadyPayload only replaces a genuinely missing payload after validating its backup.
func recoverSteadyPayload(dir, daemonPath string, logger *log.Logger) {
	if _, err := os.Stat(daemonPath); err == nil || !os.IsNotExist(err) {
		return
	}
	status, statusErr := selfupdate.ReadLauncherStatus(dir)
	if statusErr != nil && !os.IsNotExist(statusErr) {
		logger.Printf("launcher 状态不可读：%v", statusErr)
		return
	}
	evidence, err := selfupdate.VerifyBackup(selfupdate.OldPath(dir), status)
	if err != nil {
		status.Reason = selfupdate.ReasonPayloadMissing
		status.Evidence = ""
		if err := selfupdate.WriteLauncherStatus(dir, status); err != nil {
			logger.Printf("记录状态失败：%v", err)
		}
		logger.Printf("payload 缺失，备份不可用：%v", err)
		return
	}
	// Persist the event first so a crash immediately after rename does not lose it.
	if status.Reason != selfupdate.ReasonSteadyPayloadVanished || status.VanishedVersion == "" {
		status.VanishedVersion = status.CurrentVersion
	}
	status.Reason = selfupdate.ReasonSteadyPayloadVanished
	status.Evidence = evidence
	if err := selfupdate.WriteLauncherStatus(dir, status); err != nil {
		logger.Printf("记录恢复状态失败：%v", err)
		return
	}
	if err := selfupdate.RecordRecoveryForLegacyDaemon(dir, status.VanishedVersion, evidence); err != nil {
		logger.Printf("记录兼容上报失败：%v", err)
	}
	if err := os.Rename(selfupdate.OldPath(dir), daemonPath); err != nil {
		logger.Printf("恢复备份失败：%v", err)
		status.Reason = selfupdate.ReasonPayloadMissing
		_ = selfupdate.WriteLauncherStatus(dir, status)
		_ = selfupdate.ClearLegacyRecoveryReason(dir)
		return
	}
	status.CurrentVersion = status.OldVersion
	status.OldVersion = ""
	status.OldSHA256 = ""
	if err := selfupdate.WriteLauncherStatus(dir, status); err != nil {
		logger.Printf("更新恢复状态失败：%v", err)
	}
	logger.Printf("payload 已从备份恢复，证据 %s", evidence)
}

func nextMissingBackoff(delay time.Duration) time.Duration {
	const maxDelay = time.Minute
	if delay >= maxDelay/2 {
		return maxDelay
	}
	return delay * 2
}

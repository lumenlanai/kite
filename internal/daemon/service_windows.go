//go:build windows

package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lumenlanai/kite/internal/winlog"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// Windows 用户态登录自启（WS-2；真机修正 2026-06-17）。
//
// 两级机制，**均用户态、零管理员**，schtasks 失败自动降级：
//  1. 首选 schtasks /SC ONLOGON /RL LIMITED：当前登录用户自启、继承 PATH/profile/keyring/桌面。
//  2. 降级 HKCU\…\Run：真机常见 `schtasks /Create`（哪怕建自己的 LIMITED 登录任务）仍要管理员、报
//     “拒绝访问”。写**当前用户自己的注册表 Run 键永不需要管理员**，登录即自启、同样跑在用户会话里
//     （对 daemon 找 claude / 读 keyring / 弹浏览器反而最贴合）。两级都失败才报错。
//
// 为什么旁路 kardianos：其 Windows 后端只装 SCM 服务（LocalSystem，与登录用户 PATH/登录态/
// Credential Manager/桌面四重错配）。故 Windows 全程不碰 SCM。
//
// daemon 配置定位：依赖 config.go 的默认 conf 发现（%LOCALAPPDATA%\Kite\daemon.env），故自启命令
// 跑**裸 exe** 即可，无需在命令行里塞 KITE_DAEMON_CONF_FILE（也免了 cmd /c 包裹的黑窗闪烁）。
const (
	winTaskName     = "KiteDaemon"
	winRunValueName = "KiteDaemon"
	winRunKeyPath   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

	// 进程创建标志（避免引 golang.org/x/sys/windows 直接依赖；值见 Win32 Process Creation Flags）。
	detachedProcess       = 0x00000008
	createNewProcessGroup = 0x00000200
	// createNoWindow 让分离拉起的 daemon **不分配可见控制台窗口**——
	// detachedProcess 只是不继承父控制台，仍可能新建一个；叠加 CREATE_NO_WINDOW 才彻底无窗口。
	createNoWindow = 0x08000000
)

// runWindowsServiceCommand 用 schtasks + HKCU Run 实现用户态自启的 install/uninstall/start/stop。
// `run` 在 Windows 不经此路径（自启直接跑裸 exe → main() 默认 daemon 循环）。
func runWindowsServiceCommand(action string) int {
	switch action {
	case "install":
		return winInstall(false)
	case "install-enroll":
		return winInstall(true)
	case "install-preserve":
		return winInstallPreserving()
	case "uninstall":
		return winUninstall()
	case "start":
		return winStart()
	case "stop":
		return winStop()
	case "run":
		// 自启命令是裸 exe（无 `service run`），正常不会走到这；万一被手调，退化成前台 daemon 更安全。
		fmt.Fprintln(os.Stderr, "Windows 用户态下无需 `service run`：登录自启直接跑 kite-daemon.exe。")
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知 service 动作：%s（支持 install/uninstall/start/stop/run）\n", action)
		return 2
	}
}

// winSupervisorExe 返回要注册为登录自启的可执行路径：装了 launcher（KITE_LAUNCHER_PATH）
// 则注册 **launcher**（它永不自更新、supervise + 回滚 daemon payload）；否则回落注册 daemon 自身
// （向后兼容旧布局，仅失去自动回滚）。
func winSupervisorExe() (string, error) {
	if p := os.Getenv(launcherPathEnv); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return os.Executable()
}

// winInstall 注册登录自启：先试 schtasks，建不上（多为需管理员）即降级 HKCU Run；两级都失败才非零。
//
// 修 Windows 双自启黑框（用户 2026-07-04 反馈「装两个服务，一个弹黑框一个不弹」）：
//   - 两条路径**都经隐藏 vbs 壳**（wscript //B）拉起，杜绝计划任务直起 console exe 闪黑框；
//   - 计划任务装成后**清掉残留 HKCU Run 值**（互斥），杜绝历史遗留的两条自启并存、登录各拉一次。
func winInstall(startRequired bool) int {
	if err := winRemoveLegacySCM(); err != nil {
		fmt.Fprintln(os.Stderr, "清理旧版 Windows 系统服务失败:", winScriptHint(err))
		return 1
	}
	if err := winStopManagedProcesses(); err != nil {
		fmt.Fprintln(os.Stderr, "停止残余 kite 进程失败:", winScriptHint(err))
		return 1
	}
	exe, err := winSupervisorExe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法定位自启可执行路径:", err)
		return 1
	}

	// 统一隐藏壳：计划任务 /TR 与 HKCU Run 值都经 wscript //B 起同一 vbs → 登录自启全程无可见控制台。
	vbs, err := writeHiddenLauncherVBS(exe)
	if err != nil {
		fmt.Fprintln(os.Stderr, "生成隐藏自启壳失败:", err)
		return 1
	}
	launch := winHiddenLaunchCmd(vbs)

	if winTryScheduledTask(launch) {
		// 互斥：计划任务装成 → 清掉可能残留的 HKCU Run 自启值（保留 vbs，任务仍用它），免两条自启并存。
		winDeleteRunValueOnly()
		// 任务已建，立即触发一次（失败不致命：下次登录会自启）。
		if out, e := runSchtasks("/Run", "/TN", winTaskName); e != nil {
			if startRequired {
				if err := winSpawnDetached(exe); err != nil {
					fmt.Fprintf(os.Stderr, "%s: %v\n", agenttext.T(agenttext.ZH, "enroll.service_start_failed", nil), err)
					return 1
				}
			} else {
				fmt.Fprintf(os.Stderr,
					"%s: %v\n%s\n", agenttext.T(agenttext.ZH, "enroll.autostart_stopped", nil), e, out)
				return 0
			}
		}
		fmt.Println("✓ kite-daemon 已注册为登录自启计划任务并启动（用户态·无可见窗口）。")
		return 0
	}

	// 计划任务建不上（真机常见：本机 schtasks 建任务需管理员）——降级 HKCU Run（标准用户永远可写）。
	// 任务已在 winTryScheduledTask 内删除，与 Run 天然互斥。诚实告知降级。
	fmt.Fprintln(os.Stderr, "· 未能注册为计划任务（通常是本机 schtasks 建任务需管理员）。")
	fmt.Fprintln(os.Stderr, "  已改用「登录自启隐藏壳」兜底（HKCU\\Run → wscript 隐藏窗口拉起，无需管理员、登录全程无可见窗口）。")
	fmt.Fprintln(os.Stderr, "  建议：以管理员身份重跑 `kite-daemon service install` 可装成计划任务，获得最佳后台体验。")
	if err := winSetRunValue(launch); err != nil {
		fmt.Fprintf(os.Stderr, "注册登录自启失败（计划任务与 HKCU Run 均不可用）: %v\n", err)
		return 1
	}
	// HKCU Run 下次登录才触发，这里直接分离拉起一次（无窗口），让本次安装即生效（设备授权能跑）。
	if err := winSpawnDetached(exe); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", agenttext.T(agenttext.ZH, "enroll.autostart_stopped", nil), err)
		if startRequired {
			return 1
		}
	}
	fmt.Println("✓ kite-daemon 已注册为登录自启（HKCU\\Run 隐藏壳，用户态、无可见窗口）并启动。")
	return 0
}

// winTryScheduledTask 幂等尝试建 ONLOGON 用户态计划任务；成功 true，失败（含需管理员）false。
// tr = 任务动作命令行（传隐藏壳 `wscript //B //Nologo "<vbs>"`，而非直起 console exe → 无黑框）。
func winTryScheduledTask(tr string) bool {
	_ = winDeleteTask() // 幂等：忽略「不存在 / 无权删」
	if _, err := runSchtasks(
		"/Create", "/TN", winTaskName, "/TR", tr,
		"/SC", "ONLOGON", "/RL", "LIMITED", "/IT", "/F",
	); err != nil {
		// 不打印 schtasks 的本地化 stderr（OEM 编码在 UTF-8 终端会乱码）；由调用方给统一可读提示。
		return false
	}
	return true
}

// winUninstall 清理两种自启机制（计划任务 + HKCU Run），幂等、缺哪个都不报错。
func winUninstall() int {
	_, _ = runSchtasks("/End", "/TN", winTaskName) // 停运行中的任务实例（若有）
	_, _ = winDeleteTaskOut()                      // 删计划任务（若有）
	winDeleteRunKey()                              // 删 HKCU Run 自启（若有）
	// 顺序要点：清理旧服务失败**不得**拦住后面的停进程。原实现在这里直接 return，
	// 结果是自启定义已经删了、daemon 还在跑——用户看到「卸载失败」，实际卸了一半：当下仍连着 relay，
	// 重启后才发现不再自启。卸载的首要目标是「别再跑了」，旧服务清不掉最多留一条无害的残留登记。
	legacyErr := winRemoveLegacySCM()
	stopErr := winStopManagedProcesses()
	if stopErr != nil {
		fmt.Fprintln(os.Stderr, "自启定义已删除，但停止残余 kite 进程失败:", winScriptHint(stopErr))
		return 1
	}
	if err := uninstallManagedRuntime(); err != nil {
		fmt.Fprintln(os.Stderr, "install_failed")
		return 1
	}
	if legacyErr != nil {
		fmt.Fprintln(os.Stderr, "自启与进程已清理，但旧版 Windows 系统服务未能删除:", winScriptHint(legacyErr))
		fmt.Fprintln(os.Stderr, "  该残留不会再拉起 kite；如需彻底删除，请在管理员 PowerShell 运行：sc.exe delete kite-daemon")
		return 1
	}
	fmt.Println("✓ kite-daemon 登录自启已卸载（计划任务 + HKCU Run 均已清理）。")
	return 0
}

// winStart 立即启动一次：优先经计划任务 /Run；无任务（HKCU Run 安装）则直接分离拉起。
func winStart() int {
	if _, err := runSchtasks("/Run", "/TN", winTaskName); err == nil {
		return 0
	}
	exe, err := winSupervisorExe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法定位自启可执行路径:", err)
		return 1
	}
	if err := winSpawnDetached(exe); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", agenttext.T(agenttext.ZH, "enroll.service_start_failed", nil), err)
	}
	return 0
}

// winStop 停止当前实例：结束计划任务实例后，也停止 HKCU Run / 隐藏壳拉起的 launcher+daemon。
// 排除执行本命令的当前 PID，保证命令能给出确定退出码而不是把自己先杀掉。
func winStop() int {
	_, _ = runSchtasks("/End", "/TN", winTaskName)
	if err := winStopManagedProcesses(); err != nil {
		fmt.Fprintln(os.Stderr, "停止残余 kite 进程失败:", err)
		return 1
	}
	return 0
}

func winStopManagedProcesses() error {
	script := winStopProcessesScript(os.Getpid())
	out, err := newSysCmd(context.Background(),
		"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script,
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// winScriptHint 把内嵌 PowerShell 的失败渲染成人能照着做下一步的一行。
//
// 原提示是「请以管理员身份重试」，而真机上报错的用户**已经是管理员**——重试一百次也是同一句。
// 更糟的是 PowerShell 静默失败时 CombinedOutput 为空，用户只看到 `exit status 1:` 冒号后面空着，
// 一个字的线索都没有。这里保证两件事：错误永远不为空，且给出的下一步是真能改变结果的动作。
func winScriptHint(err error) string {
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		msg = "未知错误"
	}
	if strings.HasSuffix(msg, ":") {
		// PowerShell 未输出任何内容（错误被 -ErrorAction SilentlyContinue 静默）——
		// 只留退出码毫无用处，至少说明「它没告诉我们原因」，别让用户以为是自己漏看了。
		msg += " (内嵌脚本未输出任何错误原因)"
	}
	return msg + "；若该机确有旧版服务残留，可在管理员 PowerShell 运行 `sc.exe query kite-daemon` 查看实际状态"
}

func winRemoveLegacySCM() error {
	out, err := newSysCmd(context.Background(),
		"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
		winRemoveLegacyServiceScript(),
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// winSpawnDetached 以分离进程拉起 daemon（不阻塞、不随当前安装进程退出，无控制台窗口）。
// CreationFlags = detachedProcess（不继承父控制台）| createNewProcessGroup（独立进程组）|
// createNoWindow（不新建可见控制台窗口——否则 install 当场拉起会闪/留一个黑窗）。
func winSpawnDetached(exe string) error {
	cmd := exec.Command(exe) //nolint:forbidigo // allow-raw-exec: 需 detached|newgroup|nowindow 复合标志，下行已自设含 createNoWindow
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | createNewProcessGroup | createNoWindow}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

// winHiddenLaunchCmd 拼「wscript //B 隐藏拉起 vbs」的命令串：计划任务 /TR 与 HKCU Run
// 值**共用**，保证两条自启路径都无可见控制台窗口。//B 批处理模式不弹脚本错误框、//Nologo 不打 banner。
func winHiddenLaunchCmd(vbs string) string {
	return fmt.Sprintf(`wscript.exe //B //Nologo "%s"`, vbs)
}

// winSetRunValue 把登录自启命令写进当前用户 HKCU\Run（写自己的 HKCU 永不需管理员）。
//
// 根治可见窗口：注册表 Run 值只能存一行命令、**传不了进程创建标志**，登录时
// Windows 用默认 CREATE_NEW_CONSOLE 拉起 → 弹出可见控制台窗口、关窗即整树退（「装完弹 cmd 窗口」「关窗
// 离线」根因）。故 Run 值 = winHiddenLaunchCmd（wscript //B 起隐藏壳 .vbs），全程无窗口。
func winSetRunValue(runCmd string) error {
	if out, err := runReg("add", winRunKeyPath, "/v", winRunValueName, "/t", "REG_SZ", "/d", runCmd, "/f"); err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

// winRunVBSPath 返回隐藏自启壳 .vbs 的落地路径（与日志同根目录 %LOCALAPPDATA%\Kite，便于卸载清理）。
func winRunVBSPath() string {
	return filepath.Join(filepath.Dir(winlog.LogDir()), "kite-daemon-launch.vbs")
}

// writeHiddenLauncherVBS 把隐藏拉起 exe 的 .vbs 落盘并返回其路径。
func writeHiddenLauncherVBS(exe string) (string, error) {
	path := winRunVBSPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(hiddenLauncherVBS(exe)), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// hiddenLauncherVBS 生成「隐藏窗口拉起 exe」的 VBScript 文本（纯函数，可单测）。
//
//	CreateObject("WScript.Shell").Run "<exe>", 0, False
//	  ├ 第二参 0    = 隐藏窗口（SW_HIDE）——这是去掉可见控制台的关键
//	  └ 第三参 False = 不等待子进程退出（壳立即结束，daemon 独立常驻）
//
// exe 路径里的双引号转义成两个双引号（VBScript 字符串转义规则），防路径含 `"` 截断脚本。
func hiddenLauncherVBS(exe string) string {
	esc := strings.ReplaceAll(exe, `"`, `""`)
	return "' 云鸢 Windows 隐藏自启壳（kite-daemon service install 生成，[plan 04 需求 9]）\r\n" +
		"' 由 HKCU\\Run 经 wscript //B 执行：隐藏窗口拉起 daemon，登录自启全程无可见控制台。\r\n" +
		"Set shell = CreateObject(\"WScript.Shell\")\r\n" +
		"shell.Environment(\"PROCESS\")(\"KITE_DAEMON_MANAGED\") = \"1\"\r\n" +
		"shell.Run \"\"\"" + esc + "\"\"\", 0, False\r\n"
}

// winDeleteRunKey 删 Run 键值 + 隐藏壳脚本（幂等，忽略不存在）。卸载时用。
func winDeleteRunKey() {
	_, _ = runReg("delete", winRunKeyPath, "/v", winRunValueName, "/f")
	_ = os.Remove(winRunVBSPath())
}

// winDeleteRunValueOnly 删除 HKCU Run 自启值。计划任务仍使用该 VBS 脚本，因此保留脚本。
// 计划任务装成后调它清残留 Run 值，保证两种自启机制互斥（杜绝「装两个自启」），但不动共用的 vbs。
func winDeleteRunValueOnly() {
	_, _ = runReg("delete", winRunKeyPath, "/v", winRunValueName, "/f")
}

// winDeleteTask 删计划任务、忽略输出（幂等用）。
func winDeleteTask() error { _, err := winDeleteTaskOut(); return err }

// winDeleteTaskOut 删计划任务并返回输出（供报错展示）。
func winDeleteTaskOut() (string, error) {
	return runSchtasks("/Delete", "/TN", winTaskName, "/F")
}

// runSchtasks 跑 schtasks 子命令，回合并输出（stdout+stderr）。经 newSysCmd 无窗口（否则 install /
// service 注册时 schtasks 这个控制台程序会闪黑框）。
func runSchtasks(args ...string) (string, error) {
	out, err := newSysCmd(context.Background(), "schtasks", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// runReg 跑 reg 子命令，回合并输出（stdout+stderr）。经 newSysCmd 无窗口（否则写 HKCU\Run 时 reg
// 这个控制台程序会闪黑框）。
func runReg(args ...string) (string, error) {
	out, err := newSysCmd(context.Background(), "reg", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Preserve running processes during reinstall; update the autostart action in place.
func winInstallPreserving() int {
	script := fmt.Sprintf(`$selfPID=%d; $p=@(Get-Process -Name kite-launcher,kite-daemon -ErrorAction SilentlyContinue | Where-Object { $_.Id -ne $selfPID }); if ($p.Count -gt 0) { Write-Output running }; exit 0`, os.Getpid())
	out, err := newSysCmd(context.Background(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法确认服务状态:", winScriptHint(err))
		return 1
	}
	if strings.TrimSpace(string(out)) != "running" {
		return winInstall(false)
	}
	exe, err := winSupervisorExe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法定位自启程序:", err)
		return 1
	}
	vbs, err := writeHiddenLauncherVBS(exe)
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法更新自启定义:", err)
		return 1
	}
	launch := winHiddenLaunchCmd(vbs)
	if _, err = runSchtasks("/Query", "/TN", winTaskName); err == nil {
		if output, e := runSchtasks("/Create", "/TN", winTaskName, "/TR", launch, "/SC", "ONLOGON", "/RL", "LIMITED", "/IT", "/F"); e != nil {
			fmt.Fprintf(os.Stderr, "更新自启定义失败: %v %s\n", e, output)
			return 1
		}
	} else if err = winSetRunValue(launch); err != nil {
		fmt.Fprintln(os.Stderr, "更新自启定义失败:", err)
		return 1
	}
	fmt.Println("✓ 服务仍在运行，现有工作会保留。新版本已就位，会在云鸢下次重启时生效。")
	return 0
}

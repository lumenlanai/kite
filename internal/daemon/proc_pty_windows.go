//go:build windows

package daemon

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

// ── Windows 真 TUI：ConPTY（CreatePseudoConsole）实现──────────────────
//
// 把 agent 原生交互 TUI 跑进 Windows 伪控制台（ConPTY）→ 裸字节镜像到网页 xterm，与 Unix（creack/pty）
// 体验拉平。ConPTY 需 Win10 1809+ / Server 2019+；运行期探不可用则明确上报启动错误，不再回落 headless。
//
// 上层逻辑（输出泵 / ring / emit / attach / Stop / Close）全在 proc_pty_common.go 的 ptySession 共用，
// 本文件仅实现 Windows ConPTY 和对应的进程启动。

func init() {
	// Windows uses ConPTY; missing OS support is reported by spawnPTYSession.
	newTermSession = startConPTYSession
}

// conPTYAvailable 探测本机 ConPTY 是否可用：kernel32 是否导出 CreatePseudoConsole。
// 老 Windows（< 1809）/ 缺 API → false，调用方明确上报启动失败。结果缓存（探一次）。
var (
	conPTYAvailOnce sync.Once
	conPTYAvailVal  bool
)

func conPTYAvailable() bool {
	conPTYAvailOnce.Do(func() {
		// CreatePseudoConsole / ResizePseudoConsole / ClosePseudoConsole 均 Win10 1809+ 起在 kernel32 导出。
		// 用 FindProc（不 panic）探导出符号是否存在——存在即 API 可用。
		k32 := windows.NewLazySystemDLL("kernel32.dll")
		for _, name := range []string{"CreatePseudoConsole", "ResizePseudoConsole", "ClosePseudoConsole"} {
			if err := k32.NewProc(name).Find(); err != nil {
				conPTYAvailVal = false
				return
			}
		}
		conPTYAvailVal = true
	})
	return conPTYAvailVal
}

// startConPTYSession 把裸 bin 跑进 ConPTY 伪控制台并包成 ptySession。
// ConPTY 不可用 → 诚实返回错误（红线 G1，不伪装）。
func startConPTYSession(p *ProcSupervisor, sessionID string, tty ttySpec, bin string, args []string, workspace string, extraEnv []string, cols, rows uint16) (termSession, error) {
	if !conPTYAvailable() {
		return nil, fmt.Errorf("本机 Windows 版本无法启动交互会话；请升级到 Windows 10 1809 或 Server 2019 及以上版本后重试")
	}
	be, err := spawnPTYBackend(p, sessionID, tty, bin, args, workspace, extraEnv, cols, rows, false)
	if err != nil {
		return nil, err
	}
	return newPTYSession(p, sessionID, tty, workspace, be, cols, rows), nil
}

func spawnPTYBackend(p *ProcSupervisor, _ string, tty ttySpec, bin string, args []string, workspace string, extraEnv []string, cols, rows uint16, _ bool) (ptyBackend, error) {
	return startConPTY(p, bin, args, workspace, ptySessionEnv(tty, extraEnv), cols, rows)
}

// winConPTYBackend 是 ptyBackend 的 Windows 实现：ConPTY 伪控制台 + 进程句柄。
type winConPTYBackend struct {
	hpc        windows.Handle // 伪控制台句柄
	inWrite    windows.Handle // 写端：web 按键 → 伪控制台输入
	outRead    *os.File       // 读端：伪控制台渲染输出 → 泵给 web
	procHandle windows.Handle // 子进程句柄（Wait / 终结）
	threadH    windows.Handle // 子进程主线程句柄（关闭释放）
	job        windows.Handle // KILL_ON_JOB_CLOSE 作业对象：树杀全孙进程；0=作业不可用回落仅杀顶层

	attrList *windows.ProcThreadAttributeListContainer // 启动属性列表（须存活至 CreateProcess 后，Delete 释放）

	closeOnce sync.Once // Close 幂等（killed/exited 区分由上层 ptySession.closed 记，此处不再重复）
}

func (b *winConPTYBackend) Read(p []byte) (int, error) { return b.outRead.Read(p) }

func (b *winConPTYBackend) Write(p []byte) (int, error) {
	var done uint32
	if len(p) == 0 {
		return 0, nil
	}
	err := windows.WriteFile(b.inWrite, p, &done, nil)
	return int(done), err
}

// Resize 调 ConPTY 内部缓冲尺寸（ResizePseudoConsole）→ agent TUI 重排。
func (b *winConPTYBackend) Resize(cols, rows uint16) error {
	return windows.ResizePseudoConsole(b.hpc, windows.Coord{X: int16(cols), Y: int16(rows)})
}

// Wait 阻塞至子进程退出（WaitForSingleObject），reap 一次。
//
// 退出码语义与 Unix cmd.Wait 对齐：退出码 != 0（崩溃 / 非零退出）返回 error——
// 上层 ptySession.cleanExit 以「Wait 返回 nil = exit 0」判真·正常退出（resumable 分流，红线 G1）。
// 此前恒返回 nil 会把 Windows 上的崩溃进程也算 clean。取不到退出码同样返回 error（fail-closed）。
func (b *winConPTYBackend) Wait() error {
	if b.procHandle == 0 {
		return nil
	}
	if _, err := windows.WaitForSingleObject(b.procHandle, windows.INFINITE); err != nil {
		return err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(b.procHandle, &code); err != nil {
		return fmt.Errorf("取子进程退出码失败（按非正常退出处理）: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("exit status %d", code)
	}
	return nil
}

// Close 终结会话：ClosePseudoConsole（关伪控制台 → 子进程收到关闭 → 退出）+
// TerminateProcess 兜底强杀 + 关全部句柄 + Delete 属性列表。幂等。
//
// 对照 Unix 的 SIGTERM→宽限期→SIGKILL：Windows 无信号语义，ClosePseudoConsole 关闭伪控制台会让控制台
// 应用收到 CTRL_CLOSE 类事件而优雅退出；为保证「关闭进程及时收口」，再 TerminateProcess 兜底（best-effort）。
func (b *winConPTYBackend) Close() error {
	b.closeOnce.Do(func() {
		if b.hpc != 0 {
			windows.ClosePseudoConsole(b.hpc) // 关伪控制台 → 通知子进程退出
		}
		// 树杀：TerminateJobObject 收割作业内全部进程（含 claude.cmd→cmd.exe→node→claude
		// 孙进程树）——旧版仅 TerminateProcess 杀顶层会留孙进程孤儿。作业不可用（0）则回落仅杀顶层。
		if b.job != 0 {
			_ = windows.TerminateJobObject(b.job, 1)
		} else if b.procHandle != 0 {
			_ = windows.TerminateProcess(b.procHandle, 1) // 兜底强杀（已退出则无害失败）
		}
		_ = b.outRead.Close()
		if b.inWrite != 0 {
			_ = windows.CloseHandle(b.inWrite)
		}
		if b.threadH != 0 {
			_ = windows.CloseHandle(b.threadH)
		}
		if b.procHandle != 0 {
			_ = windows.CloseHandle(b.procHandle)
		}
		if b.job != 0 {
			_ = windows.CloseHandle(b.job) // KILL_ON_JOB_CLOSE：最后一个句柄一关即再兜一次全树杀
		}
		if b.attrList != nil {
			b.attrList.Delete()
		}
	})
	return nil
}

// ForceKill 同步强杀整棵子进程树：TerminateJobObject 收割 Job Object 内
// 全部进程（claude.cmd→cmd.exe→node→claude），无宽限、无异步——daemon 自更新 os.Exit 前收口，异步兜底会被
// exit 摧毁致孤儿。作业不可用（创建/指派失败过，job==0）则回落 TerminateProcess 仅杀顶层（退化，Windows 孙进程
// 可能残留、由 relay 对账兜 fleet 视图）。不关句柄（进程随即 os.Exit）。幂等（TerminateJobObject 对已终结作业无害）。
func (b *winConPTYBackend) ForceKill() error {
	if b.job != 0 {
		return windows.TerminateJobObject(b.job, 1)
	}
	if b.procHandle != 0 {
		return windows.TerminateProcess(b.procHandle, 1)
	}
	return nil
}

// startConPTY 创建 ConPTY 伪控制台、起 agent 子进程并连好双工管道。
//
// 标准 ConPTY 五步（参 Microsoft「Creating a Pseudoconsole session」）：
//  1. 建两对匿名管道（输入：inRead 给 ConPTY / inWrite 我们写；输出：outWrite 给 ConPTY / outRead 我们读）；
//  2. CreatePseudoConsole(size, inRead, outWrite) → 伪控制台句柄 hpc；
//  3. 准备 PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE 属性列表，挂上 hpc；
//  4. CreateProcess(EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT；不带 CREATE_NO_WINDOW)，
//     StartupInfo 设 USESTDHANDLES + hStd* 全 NULL；
//  5. 父进程关掉交给 ConPTY 的那两端（inRead/outWrite），只留 inWrite/outRead 双工。
func startConPTY(p *ProcSupervisor, bin string, args []string, workspace string, env []string, cols, rows uint16) (be *winConPTYBackend, retErr error) {
	return startConPTYWithEnvironment(p, bin, args, workspace, env, cols, rows)
}

// startConPTYWithEnvironment 接收调用方已整理好的完整环境。
// 普通 TUI 使用 ptySessionEnv 整理的环境；额度探针用本口
// 把最小白名单环境真正落到 Windows 子进程，避免 ConPTY 路径偷偷退化为全量秘密继承。
func startConPTYWithEnvironment(p *ProcSupervisor, bin string, args []string, workspace string, environment []string, cols, rows uint16) (be *winConPTYBackend, retErr error) {
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}

	// 1. 两对管道。CreatePipe 默认句柄**不可继承**——正合 ConPTY（它复制句柄进伪控制台，不靠继承）。
	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, fmt.Errorf("建输入管道失败：%w", err)
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		return nil, fmt.Errorf("建输出管道失败：%w", err)
	}
	// 失败清理：成功前出任何错都关掉已开句柄（成功后 closeAll 置空、由 backend 接管）。
	cleanup := func() {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		_ = windows.CloseHandle(outWrite)
	}
	defer func() {
		if retErr != nil && cleanup != nil {
			cleanup()
		}
	}()

	// 2. 建伪控制台。
	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, inRead, outWrite, 0, &hpc); err != nil {
		return nil, fmt.Errorf("CreatePseudoConsole 失败：%w", err)
	}

	// 3. 属性列表，挂 PSEUDOCONSOLE。
	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		windows.ClosePseudoConsole(hpc)
		return nil, fmt.Errorf("建进程属性列表失败：%w", err)
	}
	// PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE 的 lpValue = HPCON 句柄**值本身**（按值传，Win32 ABI；MS
	// 「Creating a Pseudoconsole」官样如此）。windows.Handle 底层是 uintptr，故此处把句柄值当 lpValue
	// 重解释为 unsafe.Pointer 是**有意为之**、非「uintptr→Pointer 误用」——govet unsafeptr 在此为误报。
	//nolint:govet // 句柄按值作 lpValue 传，ConPTY 标准用法
	if err := attrList.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, unsafe.Pointer(hpc), unsafe.Sizeof(hpc)); err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		return nil, fmt.Errorf("挂载伪控制台属性失败：%w", err)
	}

	// 4. CreateProcess。命令行按 Windows 规则拼（agentExecCmd 在 Windows 把 .cmd/.bat shim 包成
	//    cmd.exe /c …；这里复用同款解析拿到最终 argv，再拼成单条命令行字符串）。
	cmdline, err := buildConPTYCommandLine(p, bin, args)
	if err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		return nil, fmt.Errorf("命令行拼装失败：%w", err)
	}
	argv, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		return nil, fmt.Errorf("命令行编码失败：%w", err)
	}
	var dirPtr *uint16
	if workspace != "" {
		if d, derr := windows.UTF16PtrFromString(workspace); derr == nil {
			dirPtr = d
		}
	}
	envBlock, err := buildEnvBlock(environment)
	if err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		return nil, fmt.Errorf("环境块编码失败：%w", err)
	}

	si := new(windows.StartupInfoEx)
	si.Cb = uint32(unsafe.Sizeof(*si))
	// 按 ConPTY 的约定设置 STARTF_USESTDHANDLES，并将三个标准句柄设为 NULL。
	// launcher 可能已把 daemon 的 stdout/stderr 重定向到
	// daemon-stdio.log（**非 console 的文件句柄**，见 kite-launcher/supervise_windows.go）。若不显式把子进程
	// 标准句柄钉成 NULL，内核会在「console 子进程 + bInheritHandles=false + 未设 USESTDHANDLES」时把 daemon
	// 这个文件句柄**复制**进子进程当 stdout（伪控制台路只自动关 console 类句柄、不关文件句柄）→ agent TUI
	// 字节写进日志文件、到不了 outWrite → 网页零输出。钉 NULL 切断这条复制；真正的 console I/O 由
	// PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE 接管到 inRead/outWrite。
	// 注：#186 曾以「USESTDHANDLES+NULL 让输出进 NULL」为由误删本设置——node-pty 与 UserExistsError 用同款
	//   配置实证正常出字节（伪控制台属性接管 console I/O，与 std 句柄是否 NULL 正交），#186 删错了方向；
	//   真凶是 CREATE_NO_WINDOW（见下 flags，本次一并去除）。
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput = 0
	si.StdOutput = 0
	si.StdErr = 0
	si.ProcThreadAttributeList = attrList.List()
	pi := new(windows.ProcessInformation)

	// 创建标志只含 EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT，**绝不带 CREATE_NO_WINDOW**
	// （或任何控制台创建标志）。CREATE_NO_WINDOW 本身是控制台创建标志：会让子进程绑到自己的隐形 console
	// buffer、绕开伪控制台 → VT 输出永不到 outWrite → 网页零输出（本仓真机 bug 真凶；与 node-pty/EchoCon/
	// UserExistsError/qsocket/ActiveState 等所有生产 ConPTY 实现的唯一差异即此标志）。无可见窗口由伪控制台
	// 属性本身保证（CreatePseudoConsole 内部起 conhost --headless），不靠该标志。详见 conptyCreationFlags
	// （抽成无 build tag 的纯函数 + CI 回归守门：Linux CI 跑得到、挡住有人再把 CREATE_NO_WINDOW 加回来）。
	flags := conptyCreationFlags()
	if err := windows.CreateProcess(
		nil,      // 用命令行的 appName（argv[0]）
		argv,     // 命令行
		nil, nil, // 进程 / 线程安全属性
		false, // bInheritHandles=false（ConPTY 经属性挂载复制句柄、不靠继承；node-pty 亦强调此处务必 false）
		flags,
		&envBlock[0],
		dirPtr,
		&si.StartupInfo,
		pi,
	); err != nil {
		attrList.Delete()
		windows.ClosePseudoConsole(hpc)
		return nil, fmt.Errorf("CreateProcess 失败：%w", err)
	}

	// 把子进程纳入 KILL_ON_JOB_CLOSE 作业对象 → ForceKill/Close 走 TerminateJobObject
	// 收割**全孙进程树**（Windows 无 Unix 进程组杀，TerminateProcess 只杀顶层 → claude.cmd→cmd.exe→node→claude
	// 孙进程孤儿 + 叠 restore 重生 codex 双写 rollout-<uuid>.jsonl 损坏）。**不设** BREAKAWAY_OK，防子进程逃逸作业。
	// 指派紧随 CreateProcess（子进程尚未铺开孙进程树，竞争窗极小；本里程碑不引 CREATE_SUSPENDED，避免挂起未恢复的
	// 更坏失败态）。best-effort：作业创建/指派失败只 warn（会话仍可用），强杀回落仅杀顶层——真 Windows 机全树收割
	// 验证列入验收 ③。
	job, jerr := newKillOnCloseJob()
	if jerr != nil {
		p.log.Warn("ConPTY：创建 Job Object 失败，强杀将回落仅杀顶层进程（Windows 孙进程可能残留）", zap.Error(jerr))
	} else if aerr := windows.AssignProcessToJobObject(job, pi.Process); aerr != nil {
		p.log.Warn("ConPTY：指派子进程入 Job Object 失败，强杀将回落仅杀顶层进程", zap.Error(aerr))
		_ = windows.CloseHandle(job)
		job = 0
	}

	// 5. 父进程关掉交给 ConPTY 的两端（inRead / outWrite）——只保留 inWrite（写）/ outRead（读）双工。
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	cleanup = nil // 已交接：剩余句柄归 backend 管，defer 不再清理

	return &winConPTYBackend{
		hpc:        hpc,
		inWrite:    inWrite,
		outRead:    os.NewFile(uintptr(outRead), "kite-conpty-out"),
		procHandle: pi.Process,
		threadH:    pi.Thread,
		attrList:   attrList,
		job:        job,
	}, nil
}

// newKillOnCloseJob 建一个 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE 作业对象：
// TerminateJobObject 或「最后一个句柄一关」即杀作业内全部进程（含孙进程树）。**不设** BREAKAWAY_OK，
// 防子进程逃逸。失败返回 (0, err)，调用方回落仅杀顶层进程。
func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// buildConPTYCommandLine 把 (bin, args) 解析成 Windows 命令行字符串。
//
// 复用 agentExecCmd 的 Windows shim 解析（.cmd/.bat → cmd.exe /c …；.ps1 → powershell …；裸 exe 直跑），
// 拿到最终 Path + Args，再用 syscall.EscapeArg 逐段转义拼成单条命令行（CreateProcess 收字符串）。
func buildConPTYCommandLine(p *ProcSupervisor, bin string, args []string) (string, error) {
	cmd := agentExecCmd(p.ctx, bin, args)
	// 用 cmd.exe 运行 .cmd/.bat shim 时，winCmdShimLine 用 /d /s /c 和外层引号组装命令，
	// 根治含空格 shim 路径（C:\Program Files\…）被 cmd.exe 引号规则截断成 `'C:\Program'`。
	// 其余（裸 .exe 直起 / powershell -File）仍逐段 syscall.EscapeArg（msvcrt 规则）拼，行为不变。
	if isCmdShimInvocation(cmd.Args) {
		return winCmdShimLine(cmd.Args[0], cmd.Args[2:])
	}
	if cmd.Err != nil {
		return "", cmd.Err
	}
	parts := make([]string, 0, len(cmd.Args))
	for _, a := range cmd.Args {
		parts = append(parts, syscall.EscapeArg(a))
	}
	line := joinArgs(parts)
	if line == "" {
		// 兜底：agentExecCmd 解析不出（极端情况）时退回裸 bin。
		return syscall.EscapeArg(bin), nil
	}
	return line, nil
}

// joinArgs 以空格拼接已转义的命令行片段。
func joinArgs(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += " "
		}
		out += p
	}
	return out
}

// buildEnvBlock 把 ["K=V", ...] 环境编码成 CREATE_UNICODE_ENVIRONMENT 需要的双 NUL 结尾 UTF-16 块。
func buildEnvBlock(env []string) ([]uint16, error) {
	var u16 []uint16
	for _, e := range env {
		s, err := windows.UTF16FromString(e)
		if err != nil {
			// 跳过含 NUL 的异常项（UTF16FromString 对内嵌 NUL 报错），不阻断整体。
			continue
		}
		u16 = append(u16, s...) // s 已含结尾 NUL
	}
	u16 = append(u16, 0) // 块尾再补一个 NUL（双 NUL 结尾）
	return u16, nil
}

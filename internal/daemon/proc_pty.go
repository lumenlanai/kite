//go:build !windows

package daemon

import (
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func init() {
	// 注册真 PTY 实现（Windows 构建走 proc_pty_windows.go 的 ConPTY 实现）。
	newTermSession = startPTYSession
}

// startPTYSession 把裸 bin 跑进 PTY：
//   - cmd.Dir=workspace（agent 真在工作区跑）；
//   - 继承宿主全量环境（含 HOME → ~/.claude 订阅凭证）+ 追加 TERM/COLORTERM/UTF-8 locale；
//   - **绝不注入 ANTHROPIC_API_KEY、不覆盖 HOME**——与本地敲 `claude` 同一订阅计费口径。
//
// creack/pty 的 StartWithSize 会设 Setsid（子进程进新会话 → 新进程组 pgid==pid），故 Close 可经
// kill(-pid) 杀整组防孤儿。OS 无关的输出泵 / ring / emit / 生命周期在 proc_pty_common.go 的 ptySession，
// 本文件仅提供 Unix backend。
func startPTYSession(p *ProcSupervisor, sessionID string, tty ttySpec, bin string, args []string, workspace string, extraEnv []string, cols, rows uint16) (termSession, error) {
	be, err := spawnPTYBackend(p, sessionID, tty, bin, args, workspace, extraEnv, cols, rows, false)
	if err != nil {
		return nil, err
	}
	return newPTYSession(p, sessionID, tty, workspace, be, cols, rows), nil
}

func spawnPTYBackend(p *ProcSupervisor, sessionID string, tty ttySpec, bin string, args []string, workspace string, extraEnv []string, cols, rows uint16, replaceRoot bool) (ptyBackend, error) {
	cmd := agentExecCmd(p.ctx, bin, args)
	if workspace != "" {
		cmd.Dir = workspace
	}
	// extraEnv 追加在宿主环境之后（后者胜）：当前仅 MCP 注入用（opencode OPENCODE_CONFIG_CONTENT，
	// 由 mcpInjectArgs 生成）。不覆盖 HOME，也不在此注入密钥。
	cmd.Env = envWithPWD(ptySessionEnv(tty, extraEnv), cmd.Dir) // 与 cwd 一致，见 proc_env_pwd.go

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, err
	}
	// 会话进程 PID 登记给 MCP 身份表（牵线 SEC-MCPID）：桥 hello 时据此核对对端在这个进程树里。
	p.mcpIdentities.bindRoot(sessionID, cmd.Process.Pid, replaceRoot)
	return newUnixPTYBackend(ptmx, cmd), nil
}

// ptyMaster deliberately does not expose Fd, which switches the file to blocking mode.
type ptyMaster struct{ f *os.File }

func (m *ptyMaster) Read(p []byte) (int, error)  { return m.f.Read(p) }
func (m *ptyMaster) Write(p []byte) (int, error) { return m.f.Write(p) }
func (m *ptyMaster) Close() error                { return m.f.Close() }
func (m *ptyMaster) control(fn func(uintptr)) error {
	raw, err := m.f.SyscallConn()
	if err != nil {
		return err
	}
	return raw.Control(fn)
}

func newUnixPTYBackend(f *os.File, cmd *exec.Cmd) *unixPTYBackend {
	nfd, err := syscall.Dup(int(f.Fd()))
	if err == nil {
		err = syscall.SetNonblock(nfd, true)
		if err != nil {
			_ = syscall.Close(nfd)
		}
	}
	if err != nil {
		slog.Warn("ptmx_nonblock_unavailable", "error", err)
	} else {
		replacement := os.NewFile(uintptr(nfd), f.Name())
		_ = f.Close()
		f = replacement
	}
	return &unixPTYBackend{ptmx: &ptyMaster{f: f}, cmd: cmd, reaped: make(chan struct{})}
}

// unixPTYBackend 是 ptyBackend 的 Unix 实现：creack/pty ptmx + 进程组 kill。
type unixPTYBackend struct {
	ptmx     *ptyMaster
	cmd      *exec.Cmd
	closed   atomic.Bool   // 是否被主动 Close（kill）
	reaped   chan struct{} // Wait 收尾后 close：Close 的 SIGKILL 兜底据此判「已退出」避 pid 复用误杀
	waitOnce sync.Once
	waitErr  error
}

// foregroundBusy reports whether the foreground group differs from the shell's group.
// Failure is explicit so callers retain the conservative legacy policy.
func (b *unixPTYBackend) foregroundBusy() (bool, bool) {
	if b.ptmx == nil || b.cmd == nil || b.cmd.Process == nil {
		return false, false
	}
	var foreground int
	var ioctlErr error
	err := b.ptmx.control(func(fd uintptr) { foreground, ioctlErr = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP) })
	if err != nil || ioctlErr != nil || foreground <= 0 {
		return false, false
	}
	shell, err := syscall.Getpgid(b.cmd.Process.Pid)
	if err != nil || shell <= 0 {
		return false, false
	}
	return foreground != shell, true
}

func (b *unixPTYBackend) Read(p []byte) (int, error)  { return b.ptmx.Read(p) }
func (b *unixPTYBackend) Write(p []byte) (int, error) { return b.ptmx.Write(p) }

func (b *unixPTYBackend) Resize(cols, rows uint16) error {
	var ioctlErr error
	err := b.ptmx.control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows})
	})
	if err != nil {
		return err
	}
	return ioctlErr
}

func (b *unixPTYBackend) Wait() error {
	b.waitOnce.Do(func() {
		b.waitErr = b.cmd.Wait()
		// Natural exits do not pass through Close. Release the master here,
		// after the output reader has drained, without signalling a reaped PID.
		_ = b.ptmx.Close()
		close(b.reaped) // 通知 Close 的 SIGKILL 兜底「已退出并 reaped」
	})
	return b.waitErr
}

// ptyKillGrace 是 Close 发 SIGTERM 后等进程自行退出的宽限期；超时仍未退则 SIGKILL 兜底。
// 交互式登录 shell（bash -i）默认忽略 SIGTERM、只靠关 ptmx 触发 SIGHUP；实测有时拖到 ~15-20s，
// 加 SIGKILL 兜底保证「关闭进程」及时收口（[自测 2026-06-20-4 P3]）。
const ptyKillGrace = 3 * time.Second

// Close 终结会话：SIGTERM 杀整个进程组（防 claude 拉起的子工具变孤儿）+ 关 ptmx → Read 循环结束。
// SIGTERM 后起宽限期 SIGKILL 兜底，治交互 shell 忽略 SIGTERM 致关闭迟滞；据 reaped 信号短路，进程
// 已退出则不再发信号（避 pid 复用误杀）。幂等。
func (b *unixPTYBackend) Close() error {
	b.closed.Store(true)
	if b.cmd.Process != nil {
		pid := b.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM) // 负 pid = 整个进程组
		go func() {
			select {
			case <-b.reaped:
				// 进程已正常退出并被 reap——无需升级（pid 可能已复用，绝不再发信号）。
			case <-time.After(ptyKillGrace):
				select {
				case <-b.reaped:
				default:
					_ = syscall.Kill(-pid, syscall.SIGKILL) // 宽限期内没退 → 强杀整组
				}
			}
		}()
	}
	return b.ptmx.Close()
}

// ForceKill 同步、即时强杀整个进程组：与 Close 的关键区别是
// **SIGKILL 直发、不经 3s 宽限 goroutine**——daemon 自更新 os.Exit 前调，异步兜底会被 exit 摧毁致孤儿。
//
// 无 SIGTERM、无宽限、无 reap 等待：会话已归档（drain）；claude 收任何信号都不 flush（SIGTERM 也救不回
// 上下文）；SIGKILL 即死。**非阻塞 reaped 守卫（强制）**：若会话已在 Run 的 Wait()↔map delete 竞争窗内
// reap 完毕、pgid 可能被 OS 回收给无关进程组，此时 `kill(-recycledpgid, SIGKILL)` 会误杀无辜组——故已
// reaped 则只关 ptmx、绝不再组杀。幂等（closed 标记；重复调只多关一次已关的 ptmx，无害）。
func (b *unixPTYBackend) ForceKill() error {
	b.closed.Store(true)
	// 已退出并 reap → pid/pgid 可能已复用，绝不组杀（防误杀无辜组）；仅关 ptmx 收口。
	select {
	case <-b.reaped:
		return b.ptmx.Close()
	default:
	}
	_ = b.ptmx.Close() // 关 ptmx 触发 SIGHUP（前台组），随后 SIGKILL 补刀非前台/独立组的孙进程
	if b.cmd.Process != nil {
		return syscall.Kill(-b.cmd.Process.Pid, syscall.SIGKILL) // 负 pid = 整组，同步直发
	}
	return nil
}

func (b *unixPTYBackend) nativeWritableFiles() ([]nativeWritableFile, error) {
	if b.cmd == nil || b.cmd.Process == nil {
		return nil, os.ErrProcessDone
	}
	return processWritableFiles(b.cmd.Process.Pid)
}

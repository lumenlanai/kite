package daemon

import (
	"context"
	"os/exec"
)

// newSysCmd 创建一个「系统子进程」命令，并保证它在 Windows 上**无可见控制台窗口**（经 hideChildWindow
// 设 CREATE_NO_WINDOW + HideWindow；非 Windows 为 no-op）。
//
// 红线：**daemon 内所有非交互子进程 spawn 都必须经此工厂**——schtasks / reg /
// 自更新 `--version` 自检 / 设备授权弹浏览器 / 起 agent headless 等。否则每处都得记着手动调 hideChildWindow，
// 漏一处就在 Windows 闪黑框（真机已反复踩：装机 schtasks/reg、自更新自检、设备授权弹浏览器）。把「加无窗口
// 标志」收口到唯一工厂，新增 spawn 自动正确，杜绝复发。回归测试 TestNoRawExecCommand 守门：除带
// `allow-raw-exec` 标记的少数特例外，源码不得直接 exec.Command/CommandContext。
//
// 两类**特例**（带 `allow-raw-exec` 标记放行）：
//  1. ConPTY 真 TUI 路（proc_pty_windows.go 用 windows.CreateProcess 直起，**绝不可**用 CREATE_NO_WINDOW，
//     否则子进程绑隐形 console、网页零输出）——它根本不经 os/exec，天然不在本约束内。
//  2. winSpawnDetached（service_windows.go）需 detached|newgroup|nowindow 复合标志、自管 SysProcAttr。
func newSysCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:forbidigo // allow-raw-exec: 唯一 sanctioned 无窗口包装工厂
	hideChildWindow(cmd)
	return cmd
}

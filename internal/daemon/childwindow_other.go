//go:build !windows

package daemon

import "os/exec"

// hideChildWindow 在非 Windows 平台无意义（无「控制台窗口」概念）——no-op。
func hideChildWindow(_ *exec.Cmd) {}

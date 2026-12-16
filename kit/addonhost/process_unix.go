//go:build !windows

package addonhost

import (
	"context"
	"os/exec"
	"syscall"
)

// pluginCommand starts the plugin in its own process group with core dumps
// disabled, so the group can be killed as a whole.
func pluginCommand(ctx context.Context, executable string, args []string) *exec.Cmd {
	// Apply both core limits before exec so the plugin and its children inherit zero.
	shellArgs := []string{"-c", `ulimit -S -c 0 && ulimit -H -c 0 && exec "$@"`, "addon", executable}
	cmd := exec.CommandContext(ctx, "/bin/sh", append(shellArgs, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcess(cmd) }
	return cmd
}

// killProcess kills the plugin's whole process group, including helpers it
// started, so none of them keep credentials after the plugin ends.
func killProcess(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

//go:build windows

package addonhost

import (
	"context"
	"os/exec"
)

// pluginCommand starts the plugin directly; Windows has no core limit to set.
func pluginCommand(ctx context.Context, executable string, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, executable, args...)
}

func killProcess(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

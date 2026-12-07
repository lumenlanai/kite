//go:build windows

package daemon

import (
	"os/exec"
	"strings"
	"syscall"
)

// CommandLineToArgvW quoting is not cmd.exe quoting. Run .cmd/.bat shims (version probes and the
// headless fallback) through the same BatBadBut-safe command line as the ConPTY path, preserving the
// original argv. An argument that cannot be passed safely through cmd.exe (CR / LF / NUL) makes the
// command fail to start (cmd.Err) instead of falling back to the default msvcrt quoting.
func configureShimCommandLine(cmd *exec.Cmd) {
	if !isCmdShimInvocation(cmd.Args) {
		return
	}
	line, err := winCmdShimLine(cmd.Path, cmd.Args[2:])
	if err != nil {
		cmd.Err = err
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = line
}
func configureRemoteShellCommandLine(cmd *exec.Cmd, command string) {
	if !isCmdShimInvocation(cmd.Args) {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// This is an explicitly authorized shell command, not a reconstructed argv.
	cmd.SysProcAttr.CmdLine = remoteShellExe(cmd.Path) + " /d /s /c \"" + command + "\""
}

// remoteShellExe 给 cmd.exe 路径加 CreateProcess 要求的引号（含空格时）。
func remoteShellExe(path string) string {
	if strings.ContainsAny(path, " \t") {
		return `"` + path + `"`
	}
	return path
}

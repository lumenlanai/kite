//go:build !windows

package daemon

import "os/exec"

func configureShimCommandLine(*exec.Cmd)                {}
func configureRemoteShellCommandLine(*exec.Cmd, string) {}

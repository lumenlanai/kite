//go:build !linux

package daemon

// watchSetPdeathsig：只有 Linux 有 PR_SET_PDEATHSIG；其它平台靠 Windows 的 Job Object 或 macOS 的启动收割。
func watchSetPdeathsig() {}

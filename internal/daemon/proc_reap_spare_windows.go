//go:build windows

package daemon

import "os/exec"

// Windows 上收割走 `taskkill /T` 整棵进程树，尚无核实过的「按监听端口留下子树」写法：
// 保留声明如实回「这台机器上做不到」（KeepServingPort 回 keepServingUnsupported），这里永远拿不到端口。
const procGroupSparingSupported = false

func termProcGroupSparing(cmd *exec.Cmd, _ []int) { termProcGroup(cmd) }

func killProcGroupSparing(cmd *exec.Cmd, _ []int) { killProcGroup(cmd) }

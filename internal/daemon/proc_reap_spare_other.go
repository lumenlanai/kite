//go:build !windows && !linux && !darwin

package daemon

import "errors"

// 其它 Unix：没有核实过的进程组 / 监听端口枚举写法，如实说做不到，不猜一个。
const procGroupSparingSupported = false

var errProcGroupSparingUnsupported = errors.New("这台机器上无法枚举进程组与监听端口")

func listProcGroup(int) ([]procGroupMember, error) { return nil, errProcGroupSparingUnsupported }

func listeningPIDs([]int, []procGroupMember) ([]int, error) {
	return nil, errProcGroupSparingUnsupported
}

package daemon

import (
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// 「能不能交回工作报告」这件事的本机判据。
//
// 交互会话按各家承载注入工具：PTY 用 ttySpec，DSH 用 ACP session/new.mcpServers。
// PTY白名单只保留已有真机核实；DSH ACP只认P5写入锁定记录的真机门凭据。
// 本包用 TestDSHP1bT18T19LifecycleConfigAndDispatch 验证派活首条与 MCP 注入；
// 实机须核实读任务单、ask_user、submit_for_review，并在原会话接收返工。

// agentLeadCapable 报告某 vendor 能不能当领队。
//
// 判据就是「有没有一条已核实的只读放行写法」：领队是一次性只读调用，没有这条写法就只能拒。
// 不给放行策略就跑是最不该有的那种结果——各家默认行为天差地别（有的自动拒绝所有权限请求、
// 有的停在审批上等一个永远不会来的人）。
//
// 🔴 relay 此前用「它是不是一次性形态」代替这条判据。那条只拦住了一家，
// 却放过了 trae——它在矩阵里只有「文档核实」等级、没有已核实的权限档写法。
// 选它当领队保存得进去，然后每一次唤起都失败。
func agentLeadCapable(vendor string) string {
	normalized := wire.VendorOf(vendor)
	if _, _, ok := headlessPermissionArgs(normalized, headlessPermissionReadOnly); !ok {
		return wire.LeadCapableNo
	}
	return wire.LeadCapableYes
}

// agentReportChannel 报告某 vendor 在本机的工作报告通道状态。
func agentReportChannel(vendor string) string {
	normalized := wire.VendorOf(vendor)
	row, _ := rowFor(normalized)
	if row.reportChannelByLock {
		// 本平台在锁定清单里有成对的安装包就可派活；不再以真机门回执为前提（同 dsh_runtime_install.go 的说明）。
		lock, err := agents.DSH()
		if err == nil && lock.PairID(strings.ReplaceAll(strings.ReplaceAll(runtime.GOOS, "windows", "win")+"-"+runtime.GOARCH, "amd64", "x64")) != "" {
			return wire.ReportChannelReady
		}
		return wire.ReportChannelUnavailable
	}
	if row.acp != nil && row.acp.reportChannelVerified {
		return wire.ReportChannelReady
	}
	spec := ttySpecFor(normalized)
	if spec.mcpInject == mcpInjectNone {
		return wire.ReportChannelUnavailable
	}
	if !row.tty.reportChannelVerified {
		return wire.ReportChannelUnavailable
	}
	return wire.ReportChannelReady
}

// validateActionReportInjection is the last local gate before an Action worker process starts.
// Relay capability routing avoids unsupported vendors, but startup ordering and local config can
// still remove the actual Unix-socket bridge; capability metadata must never substitute for the
// concrete per-session injection result.
func validateActionReportInjection(
	role wire.ActionRole,
	socket, daemonBin string,
	injection mcpArgsResult,
	injectErr error,
) error {
	if role != wire.ActionRoleWorker {
		return nil
	}
	if socket == "" || daemonBin == "" {
		return errors.New("执行的智能体的本机报告通道尚未就绪，请重连接入程序后重试")
	}
	if injectErr != nil {
		return fmt.Errorf("执行的智能体无法装载报告工具：%w", injectErr)
	}
	if len(injection.args)+len(injection.env) == 0 {
		return errors.New("当前智能体无法装载会话报告工具，请改用报告通道可用的智能体")
	}
	return nil
}

package daemon

import "github.com/lumenlanai/kite/wire"

// markDSRAgentCapabilities 按厂商把 runId 回显、终端、送达确认依据三项能力位填进探测结果（R4）。
//
//	claude-code / codex / opencode : RunIDEcho=true, Terminal=true,  DeliveredOn=record
//	deepseek-harness               : RunIDEcho=true, Terminal=false, DeliveredOn=response
//	其它                            : RunIDEcho=true, Terminal 与 DeliveredOn 不设（未知）
//
// 唯一入口是 ProbeAgents 的返回值：hello 与重扫后的 agents 更新帧都从那里取列表。
func markDSRAgentCapabilities(agents []wire.AgentInfo) []wire.AgentInfo {
	for i := range agents {
		agents[i].RunIDEcho = true
		row, _ := rowFor(agents[i].Name)
		if row.nativeDelivery != "" {
			terminal := row.carrier != carrierACP
			agents[i].Terminal = &terminal
			agents[i].DeliveredOn = row.nativeDelivery
		}
	}
	return agents
}

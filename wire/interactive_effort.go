package wire

import "strings"

// 交互会话（真 TUI 进 PTY）启动时指定思考深度。
//
// 🔴 只登记**真机核实过**能在交互启动参数里生效的厂商。这张表是 relay 与 daemon 的共同口径：
//   - relay 只把这些厂商自报的深度清单当作「可选」，其余厂商在创建陪同时只能选「智能体默认」；
//   - daemon 只为这些厂商把深度拼进启动参数（apps/kite-daemon/tty_effort.go），两边由测试钉成一致。
//
// 不在表里的厂商并不等于它没有深度参数（copilot / codebuddy 的帮助里也写了），只是交互启动这条路
// 还没有真机证据；宁可少给一个选项，也不给一个看着合法、实际被忽略的选项。
var interactiveEffortVendors = map[string]bool{
	"claude-code": true, // `claude --effort <level>`（2026-10-05 claude 2.1.289 真机核实）
	"codex":       true, // `codex -c model_reasoning_effort=<level>`（2026-10-05 codex-cli 0.159.2 真机核实）
	// opencode 2.x：深度因模型而异，启动后用完成插件 switchModel 切档并读回（C49）。
	// relay 还要按机器能力位 opencode.effort.v1 与 Features["opencode.standalone"]=="yes" 再收窄。
	"opencode": true,
}

// CapTTYEffortV1：daemon 声明「交互会话启动时把思考深度真实拼进 CLI 启动参数」。
// 更早的 daemon 会丢掉 session.start 里的深度、却在 session.started 里原样回报；relay 见不到这一位
// 就不给这台机器开放陪同深度，请求带深度一律 effort_unsupported。
const CapTTYEffortV1 = "tty.effort.v1"

// CapOpencodeEffortV1：daemon 声明「OpenCode 2.x 的深度按模型上报、交互会话开局用完成插件
// switchModel 真正切档并读回」。旧 daemon 即使认 tty.effort.v1，也没有这条 OpenCode 专用能力。
const CapOpencodeEffortV1 = "opencode.effort.v1"

// InteractiveEffortSupported 报告这一家的交互会话能不能在启动时指定思考深度。
func InteractiveEffortSupported(agent string) bool {
	return interactiveEffortVendors[VendorOf(strings.TrimSpace(agent))]
}

// EffortValueValid 是深度取值的形态门：只收小写字母、数字、下划线与短横线，首字符必须是字母或数字
// （以短横线开头的值进 argv 会被 CLI 当成选项），最长 32。
// 取值域仍以 CLI 自报的清单为准，这里只挡掉不可能是档位名的输入。
// OpenCode 2.x 按模型给的档位矩阵上限：daemon 探测与 relay 缓存/上报共用同一组数。
// 超限时两边都按模型名排序后截断，结果确定；不是性能考虑，是给进提示词/网页的值设护栏。
const (
	EffortMatrixModels   = 64
	EffortMatrixVariants = 24
)

func EffortValueValid(value string) bool {
	if value == "" || len(value) > 32 {
		return false
	}
	if first := value[0]; !(first >= 'a' && first <= 'z' || first >= '0' && first <= '9') {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

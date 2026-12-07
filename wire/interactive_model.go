package wire

import "strings"

// 这张表登记在 TUI 启动时接收模型的厂商。
// 通用 ACP 行由 relay 按 ACP 承载和 agent.acp.model.v1 能力位开放。
var interactiveModelVendors = map[string]bool{
	"claude-code": true, // `claude --model <alias|id>`
	"codex":       true, // `codex -c model=<id>`
	// opencode 2.x：交互 TUI 没有 --model，走内存里的 OPENCODE_CONFIG_CONTENT.model（不落文件）。
	// relay 还要按机器能力位 opencode.effort.v1 与 Features["opencode.standalone"]=="yes" 再收窄。
	"opencode": true,
}

// CapTTYModelV1：daemon 声明「交互会话启动时把所选模型真实拼进 CLI 启动参数」。
// 更早的 daemon 会丢掉 session.start 里的 model（PTY 这条路此前整个不认它）；relay 见不到这一位
// 就不给这台机器开放选模型，请求带模型一律 model_upgrade_required，不假装成功。
const CapTTYModelV1 = "tty.model.v1"

// InteractiveModelSupported 报告这一家的交互会话能不能在启动时指定模型。
func InteractiveModelSupported(agent string) bool {
	return interactiveModelVendors[VendorOf(strings.TrimSpace(agent))]
}

// ModelValueMaxLen 是模型标识的最长字节数。
const ModelValueMaxLen = 80

// ModelValueValid 是模型取值的形态门：只收字母、数字与 `. _ - : / [ ] @ +`，首字符必须是字母或数字
// （以短横线开头的值进 argv 会被 CLI 当成选项），最长 ModelValueMaxLen。
// 不收空白、引号、等号与任何 shell / TOML 元字符：codex 的 `-c model=<值>` 会把值当 TOML 解析。
// 取值域仍以 CLI 自报的清单为准，这里只挡掉不可能是模型标识的输入。
func ModelValueValid(value string) bool {
	if value == "" || len(value) > ModelValueMaxLen {
		return false
	}
	if first := value[0]; !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first >= '0' && first <= '9') {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-' || c == ':' || c == '/' || c == '[' || c == ']' || c == '@' || c == '+':
		default:
			return false
		}
	}
	return true
}

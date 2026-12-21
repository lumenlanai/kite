package daemon

import (
	"regexp"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// agy（Antigravity）的 ACP 接入层声明的模型规则数据表（补充 v2 原则 3 的第 ② 条）。
//
// agy 的 ACP 选项（configOptions / availableModels）不带厂商与分组，只有取值和显示名，
// 所以这一家的厂商与「协作模式」分组由本表补上。表**只对 antigravity 生效**：
// 别的智能体经 acpModelRulesFor 取到 nil，走不到这里；通用代码里没有任何具体智能体的判断。
// 深度、规划模型、显示名一律取自上报，不在这里写死；认不出的新取值照常进目录、原样显示。
var acpModelRulesByVendor = map[string]*acpModelRules{
	"antigravity": {
		// 族表：只用来给 agy 这一份混合清单分厂商；查不到的厂商为空，不报错。
		providers: []acpModelProviderPrefix{
			{prefix: "claude-", provider: "anthropic"},
			{prefix: "gemini-", provider: "google"},
		},
		// 显示名形如 `Orchestrator (Neon)` -> 协作模式，规划模型显示名取括号里的 Neon。
		groups: []acpModelGroupRule{{
			display: regexp.MustCompile(`^Orchestrator \((.+)\)$`),
			group:   wire.ModelGroup{Key: "collab", Label: wire.LocalText{ZH: agenttext.T(agenttext.ZH, "model.group.collab", nil), EN: agenttext.T(agenttext.EN, "model.group.collab", nil)}},
		}},
	},
}

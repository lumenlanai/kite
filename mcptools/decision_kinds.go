package sessiontools

import "slices"

// DecisionKinds 是「等你决定」里待决项种类的唯一清单：网页接口 GET /v1/decisions?kind= 与
// list_decisions 的 kind 都只认这里列的（另加 all）。relay 按自己的常量拼出同一份并有测试逐项对账，
// 增加一种待决项时，在这里与 relay 常量中登记，保证工具和网页接受同一组种类。
//
// PlatformListMediaQuotesTool 是生态入口里平台的报价查询工具正名；list_decisions 的说明引用它。
const PlatformListMediaQuotesTool = "platform_list_media_quotes"

// 智能体对这些种类只读：答复、确认一律由用户本人在网页上做。
var DecisionKinds = []string{
	"machine_removal", "machine_merge", "agent_key.fill", "agent_key.stop", "storage_cleanup", "ask", "view",
	"criteria_change", "release", "secret", "action_ask", "workflow", "access", "acceptance_plan", "create_confirm", "media_quote", "server_access", "custom_agent", "mcp_change", "skill_change", "dossier_expand", "machine_quota", "secret_mode", "server_setup", "bot_result", "permission_switch", "flow_run", "ops_switch",
}

// WithDecisionKinds inserts installed variants before the final operations kind,
// preserving the order advertised to existing clients.
func WithDecisionKinds(extra ...string) []string {
	return slices.Insert(slices.Clone(DecisionKinds), len(DecisionKinds)-1, extra...)
}

// DecisionKindFilter lists the decision kinds accepted by an installed tool catalog.
func DecisionKindFilter(extra ...string) map[string]any {
	return map[string]any{"type": "string", "enum": append(WithDecisionKinds(extra...), "all")}
}

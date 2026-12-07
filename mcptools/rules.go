package sessiontools

import (
	"fmt"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// 账号守则的工具面。界面能管理的守则，智能体也可以管理，
// 且走同一份服务端状态、同一套校验与上限）。
//
// 守则是账号的协作习惯，每条一句话、带场景与出处，在用最多 RuleInUseLimit 条。远程智能体凭据
// 与会话内本地 MCP 看到的是同一组定义。成员不能写，只能读；读写都不经过结论层记忆的开关。

const (
	ListRules            = "kite_list_rules"
	WriteRule            = "kite_write_rule"
	UpdateRule           = "kite_update_rule"
	MergeRules           = "kite_merge_rules"
	RetireRule           = "kite_retire_rule"
	RestoreRule          = "kite_restore_rule"
	RecordRuleRecurrence = "kite_record_rule_recurrence"
)

// 会话内本地 MCP 转发用的方法名（不带产品前缀）。
const (
	MethodListRules   = "kite_list_rules"
	MethodWriteRule   = "kite_write_rule"
	MethodUpdateRule  = "kite_update_rule"
	MethodMergeRules  = "kite_merge_rules"
	MethodRetireRule  = "kite_retire_rule"
	MethodRestoreRule = "kite_restore_rule"
)

// 守则的上限与场景枚举：relay 的校验与这里的说明用同一组常量，说明里写的数字不会和校验走样。
const (
	RuleInUseLimit     = 20
	RuleLineMaxRunes   = 60
	RuleDetailMaxRunes = 600
	RuleScenesMax      = 3
	RuleMergeMin       = 2
	RuleMergeMax       = 5
)

// RuleScenes 是场景编码，顺序即界面上的顺序。服务端只回编码，前端按编码查文案。
var RuleScenes = []string{"host", "dispatch", "merge_ci", "ui_copy", "release", "design", "member"}

// IsRule 判断是不是守则这一组工具。
func IsRule(name string) bool { return RuleMethod(name) != "" }

// IsRuleWrite：改守则的那五个工具（读只有 list_rules）。
func IsRuleWrite(name string) bool { return IsRule(name) && name != ListRules }

// RuleMethod 把工具名映射成转发方法名；不是本组工具返回空。
func RuleMethod(tool string) string {
	switch tool {
	case ListRules:
		return MethodListRules
	case WriteRule:
		return MethodWriteRule
	case UpdateRule:
		return MethodUpdateRule
	case MergeRules:
		return MethodMergeRules
	case RetireRule:
		return MethodRetireRule
	case RestoreRule:
		return MethodRestoreRule
	case RecordRuleRecurrence:
		return RecordRuleRecurrence
	}
	return ""
}

// RuleToolForMethod 是 RuleMethod 的反向映射。
func RuleToolForMethod(method string) string {
	switch method {
	case MethodListRules:
		return ListRules
	case MethodWriteRule:
		return WriteRule
	case MethodUpdateRule:
		return UpdateRule
	case MethodMergeRules:
		return MergeRules
	case MethodRetireRule:
		return RetireRule
	case MethodRestoreRule:
		return RestoreRule
	case RecordRuleRecurrence:
		return RecordRuleRecurrence
	}
	return ""
}

// RuleTools 返回守则的六件工具。
func RuleTools() []Tool {
	str := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	key := map[string]any{"type": "string", "maxLength": 120, "description": "幂等键。不填由云鸢按内容派生；同一个键重放回同一个结果，同键不同内容回 rule_idempotency_key_reused。"}
	scenes := map[string]any{"type": "array", "items": str(32),
		"description": fmt.Sprintf("场景，1–%d 个，只能是：host 主持接手会话时、dispatch 主持派活时、merge_ci 开 PR 与跑 CI 的成员、ui_copy 做界面与文案的成员、release 负责发布的成员、design 只读调研与设计的成员、member 每个成员。", RuleScenesMax)}
	sources := map[string]any{"type": "array", "items": obj(map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"action"}, "description": agenttext.T(agenttext.ZH, "rules.source.action", nil)}, "id": str(191), "label": str(120), "at": str(40),
	}), "description": "出处：这条守则来自哪个会话或对话，至少一处，必须是这个账号自己的。"}
	line := str(512)
	line["description"] = fmt.Sprintf("一句话，最多 %d 个字符：智能体读了就能照做的话。", RuleLineMaxRunes)
	detail := str(2048)
	detail["description"] = fmt.Sprintf("补充说明，最多 %d 个字符，可空。", RuleDetailMaxRunes)
	distinct := map[string]any{"type": "array", "items": obj(map[string]any{"ruleId": str(64), "reason": str(500)}),
		"description": "确认「不是一回事」的相近守则：写它的 ruleId 和至少 4 个字的理由。写入回 rule_conflict 时用。"}
	expected := map[string]any{"type": "integer", "minimum": 1, "description": "你读到这条守则时的 version（取自 list_rules）。"}

	return []Tool{
		{
			Name:        RecordRuleRecurrence,
			Annotations: Mutating(),
			Description: agenttext.T(agenttext.ZH, "rules.tool.recurrence", nil),
			InputSchema: obj(map[string]any{"actionId": str(64), "codename": str(200), "ruleId": str(64), "laneKey": str(64), "evidence": map[string]any{"type": "array", "items": obj(map[string]any{"type": str(32), "ref": str(1000)}, "type", "ref")}, "idempotencyKey": key}, "ruleId", "evidence", "idempotencyKey"),
		},
		{
			Name:        ListRules,
			Annotations: ReadOnly(),
			Description: agenttext.T(agenttext.ZH, "rules.tool.list", agenttext.P{"limit": RuleInUseLimit}),
			InputSchema: obj(map[string]any{
				"actionId":      str(64),
				"codename":      str(200),
				"laneKey":       str(64),
				"ruleId":        str(64),
				"scene":         map[string]any{"type": "string", "enum": RuleScenes},
				"state":         map[string]any{"type": "string", "enum": []string{"in_use", "gated", "retired", "all"}},
				"includeDetail": map[string]any{"type": "boolean"},
			}),
		},
		{
			Name:        WriteRule,
			Annotations: Mutating(),
			Description: fmt.Sprintf("写一条守则。只在用户明确定下一个协作习惯，或同一个纠正反复出现时写；个人的派活搭配、某个仓库自己的工具链、能由机器判定的约束，不要写成守则。"+
				"oneLine 最多 %d 个字符，detail 最多 %d 个字符，scenes 1–%d 个，sources 至少一处。成员不能写，回 rule_write_not_allowed；字段不合要求回对应的 rule_line_required、rule_line_too_long、rule_detail_too_long、rule_scene_required、rule_scene_invalid、rule_source_required、rule_source_invalid、rule_source_not_found，"+
				"内容含密钥形态回 secret_like_content，含控制字符、零宽或方向控制等格式字符、行分隔符、HTML 注释的 <!-- 或 --> 回 rule_content_forbidden，problems 逐项列出。在用已满 %d 条回 rule_limit_reached，附 mergeable（字面有重合的同场景对）、inUseRules（在用的全部一句话）与 retireCandidates：合并或退役，不要删别的条目腾位置。"+
				"同场景里有说法相近的守则回 rule_conflict，附 candidates 与 sameScene（同场景全部条目）：说的是一件事就用 merge_rules，你这条写得不准就改写再写，确实不是一回事就在 distinctFrom 里写理由（理由不到 4 个字、或指向的不是在用守则，回 rule_distinct_invalid）。"+
				"写成后只回执（id、seq、version、status、oneLine）、计数和 sameScene（同场景在用的条目，最多 %d 条）；补充说明与出处用 list_rules 带 ruleId 取。"+
				"相近只按字面判断：同一说法换几个字能拦下；换个说法的重叠（例如 10-21 那一对原始措辞）或意思相反的守则拦不下。所以写之前必须读完同场景的全部条目，写完再看 sameScene。", RuleLineMaxRunes, RuleDetailMaxRunes, RuleScenesMax, RuleInUseLimit, RuleInUseLimit),
			InputSchema: obj(map[string]any{
				"oneLine": line, "scenes": scenes, "sources": sources, "detail": detail, "distinctFrom": distinct, "idempotencyKey": key,
			}, "idempotencyKey"),
		},
		{
			Name:        UpdateRule,
			Annotations: Mutating(),
			Description: "改一条在用的守则，只动给出的字段（oneLine、scenes、sources、detail；scenes 与 sources 是整体替换）。expectedVersion 取自 list_rules，读到之后被别处改过回 rule_version_conflict（附 currentVersion）。" +
				"已退役的回 rule_retired，要继续用先 restore_rule。改了一句话或场景会重新比对同场景的相近守则，规则同 write_rule（rule_conflict、distinctFrom）。成员不能写，回 rule_write_not_allowed。",
			InputSchema: obj(map[string]any{
				"ruleId": str(64), "expectedVersion": expected, "oneLine": line, "scenes": scenes, "sources": sources, "detail": detail,
				"distinctFrom": distinct, "idempotencyKey": key,
			}, "ruleId", "expectedVersion", "idempotencyKey"),
		},
		{
			Name:        MergeRules,
			Annotations: Mutating(),
			Description: fmt.Sprintf("把 %d–%d 条在用的相近守则并成新的一条：来源都退役并指向新条目（可用 restore_rule 恢复），所以不需要确认。"+
				"ruleIds 是要并的守则，expectedVersions 是 {ruleId: version}，每一条都要带；oneLine 必填，scenes 与 sources 不填就取各来源的并集（并集超过 %d 个场景时要自己选）。"+
				"注入历史不迁移，复盘沿并入关系找到旧条目。参数不合回 rule_merge_invalid，其余错误同 write_rule。成员不能写，回 rule_write_not_allowed。", RuleMergeMin, RuleMergeMax, RuleScenesMax),
			InputSchema: obj(map[string]any{
				"ruleIds":          map[string]any{"type": "array", "items": str(64)},
				"expectedVersions": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "minimum": 1}},
				"oneLine":          line, "scenes": scenes, "sources": sources, "detail": detail, "distinctFrom": distinct, "idempotencyKey": key,
			}, "ruleIds", "expectedVersions", "idempotencyKey"),
		},
		{
			Name:        RetireRule,
			Annotations: Mutating(),
			Description: "退役一条守则：不再带给智能体，也不占在用的条数，随时能用 restore_rule 恢复，所以不需要确认。reason 选填，一句话写为什么退役。" +
				"expectedVersion 取自 list_rules，不一致回 rule_version_conflict；已经退役的回 rule_retired。没有硬删除：退役就是止损。成员不能写，回 rule_write_not_allowed。",
			InputSchema: obj(map[string]any{
				"ruleId": str(64), "expectedVersion": expected, "reason": str(500), "idempotencyKey": key,
			}, "ruleId", "expectedVersion", "idempotencyKey"),
		},
		{
			Name:        RestoreRule,
			Annotations: Mutating(),
			Description: fmt.Sprintf("恢复一条已退役（含已并入）的守则。和新写一条走同样的检查：在用已满 %d 条回 rule_limit_reached，同场景有说法相近的回 rule_conflict。"+
				"没有退役的回 rule_not_retired。expectedVersion 取自 list_rules。确实不是一回事就在 distinctFrom 里写理由，规则同 write_rule。成员不能写，回 rule_write_not_allowed。", RuleInUseLimit),
			InputSchema: obj(map[string]any{
				"ruleId": str(64), "expectedVersion": expected, "distinctFrom": distinct, "idempotencyKey": key,
			}, "ruleId", "expectedVersion", "idempotencyKey"),
		},
	}
}

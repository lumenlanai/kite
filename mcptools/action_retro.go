package sessiontools

const GetActionRetroFacts = "kite_get_action_retro_facts"

// GetUsageReport 跨行动看花费：按行动、分路、档位、角色、智能体、模型、日期汇总 token 与金额。
const GetUsageReport = "kite_get_usage_report"

const RequestActionForceEnd = "kite_request_action_force_end"
const RequestDossierExpansion = "kite_request_dossier_expansion"

// RequestActionCriterionDrop 请用户本人决定是否放弃一条自有达成条件。
const RequestActionCriterionDrop = "kite_request_action_criterion_drop"

func retroTools() []Tool {
	expansion := Tool{
		Name: RequestDossierExpansion, Annotations: Mutating(),
		Description: coreText("tool.request_dossier_expansion.desc"),
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"reason"},
			"properties": map[string]any{
				"actionId": map[string]any{"type": "string", "maxLength": 64},
				"codename": map[string]any{"type": "string", "maxLength": 60},
				"reason":   map[string]any{"type": "string", "minLength": 1, "maxLength": 200},
			},
			"oneOf": []map[string]any{{"required": []string{"actionId"}}, {"required": []string{"codename"}}},
		},
	}
	usageReport := Tool{
		Name: GetUsageReport, Annotations: ReadOnly(),
		Description: coreText("tool.get_usage_report.desc"),
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{},
			"properties": map[string]any{
				"from":     map[string]any{"type": "string", "maxLength": 40},
				"to":       map[string]any{"type": "string", "maxLength": 40},
				"actionId": map[string]any{"type": "string", "maxLength": 64},
				"codename": map[string]any{"type": "string", "maxLength": 60},
				"groupBy": map[string]any{"type": "array", "maxItems": 3, "uniqueItems": true,
					"items": map[string]any{"type": "string", "enum": []string{"action", "lane", "tier", "role", "agent", "model", "day"}}},
				"cursor": map[string]any{"type": "string", "maxLength": 12},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
			},
		},
	}
	return []Tool{expansion, usageReport, {Name: GetActionRetroFacts, Annotations: ReadOnly(), Description: "会话（工具里叫 action）：读取会话的复盘事实：成员/对话、源头承载快照、起止、原生 token 与 CLI 估算、返工、文档版本、决策耗时及关联仓 CI、toolFailures 工具×错误码失败次数与最近参数名（不含值），统计本会话内主持与成员的工具调用失败，每次失败计一次（含重试）；记录保留期与调用审计一致，期限之外的失败不在统计内。缺失返回未上报，累计口径注明 native_session_lifetime，不从计划或上下文推算。只读，主持及用户凭据可读。" + " Report tokens and cost independently from native facts. Missing values are not reported. Cumulative usage covers the native session lifetime.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"actionId": map[string]any{"type": "string", "maxLength": 64}, "codename": map[string]any{"type": "string", "maxLength": 60}}, "required": []string{}, "additionalProperties": false}}, {Name: RequestActionForceEnd, Annotations: Mutating(), Description: "会话（工具里叫 action）：主持请用户本人决定是否「强制结束」会话——一次跳过所有没过的结束检查（没完成的条件、没写或不合格的复盘）。此工具只创建本人决策卡，不代答、不结束会话。用户选「强制结束」后，end_action 预览不再列出任何缺项，按正常流程拿票确认即可；结束记录写明选择人、时间、卡编号和跳过了哪些检查。不能用参数、放弃理由或智能体答复绕过。", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"actionId": map[string]any{"type": "string", "maxLength": 64}, "codename": map[string]any{"type": "string", "maxLength": 60}}, "required": []string{}, "additionalProperties": false}}, {Name: RequestActionCriterionDrop, Annotations: Mutating(), Description: coreText("tool.request_action_criterion_drop.desc"), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"actionId": map[string]any{"type": "string", "maxLength": 64}, "codename": map[string]any{"type": "string", "maxLength": 60}, "criterionId": map[string]any{"type": "string", "maxLength": 32}, "reason": map[string]any{"type": "string", "maxLength": 120}}, "required": []string{"criterionId", "reason"}, "additionalProperties": false}}}
}

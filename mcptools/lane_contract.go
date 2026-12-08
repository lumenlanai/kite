package sessiontools

import "strings"

// LaneContractSchema exposes only declarations; dispatch/delivery/reviewer facts
// are set by the relay and cannot be supplied by an agent.
func LaneContractSchema() map[string]any {
	str := func(n int) map[string]any { return map[string]any{"type": "string", "maxLength": n} }
	arr := func(n int, item any) map[string]any {
		return map[string]any{"type": "array", "maxItems": n, "items": item}
	}
	obj := func(p map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": p, "additionalProperties": false}
	}
	cover := obj(map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"robin_criterion", "robin_plan_item", "local_criterion", "support"}}, "evidenceStage": map[string]any{"type": "string", "enum": []string{"merge", "production"}}, "projectId": str(160), "milestoneId": str(160), "code": str(64), "planItemId": str(160), "laneKey": str(64), "reason": str(500)})
	for field, description := range map[string]string{
		"kind":      coreText("lane.coverage.description"),
		"projectId": "本会话绑定中的知更项目编号。", "milestoneId": "这个项目下已绑定的里程碑编号，判据覆盖必填。",
		"code": "知更判据代码，或本会话自有条件的 c_ 编号。", "planItemId": "已绑定里程碑下的计划项编号。",
		"laneKey": "support 指向的另一条现有成员路。", "reason": "support 提供的支持。",
		"evidenceStage": "仅用于带 code 的知更覆盖，取 merge 或 production。",
	} {
		cover["properties"].(map[string]any)[field].(map[string]any)["description"] = description
	}
	kinds := make([]string, 0, len(LaneKinds))
	for _, kind := range LaneKinds {
		implements, _ := LaneKindImplements(kind)
		category := "research or review"
		if implements {
			category = "implementation"
		}
		kinds = append(kinds, kind+" ("+category+"; default scenes: "+strings.Join(LaneKindScenes(kind), ", ")+")")
	}
	kind := str(64)
	kind["description"] = "Lane kind: " + strings.Join(kinds, "; ") + ". The aliases implement and implementation are normalized to impl."
	return obj(map[string]any{
		"preloadTools": PreloadToolsSchema(), "kind": kind, "scenes": arr(3, map[string]any{"type": "string", "enum": []string{"member", "design", "ui_copy", "merge_ci", "release"}}), "tags": arr(20, str(64)), "covers": arr(50, cover), "dependsOn": arr(100, str(64)),
		"carrier": obj(map[string]any{"planned": obj(map[string]any{"tier": TierSchema(), "agent": str(64), "model": ModelSchema(), "effort": EffortSchema(), "machineId": str(160), "workspace": str(4096)})}),
		"git": func() map[string]any {
			g := obj(map[string]any{"repo": str(200), "branch": str(200)})
			g["description"] = "登记本路仓库与分支（repo、branch 同时填写）；省略 git 保留既有登记，git:{} 或两项均为空明确清除。只有主持可登记或清除分支；协理可用看板读取自己及名下路。"
			return g
		}(),
	})
}

func PreloadToolsSchema() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 49}, "description": "At most 25 qualified tool names, or one product with at most 25 tools; total budget 20,000 tokens."}
}

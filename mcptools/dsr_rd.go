package sessiontools

import (
	_ "embed"
	"encoding/json"
)

//go:embed dsr_rd_skill.json
var dsrRDSkillJSON []byte

const CheckAgentReadiness = "kite_check_agent_readiness"

func ReadinessTools() []Tool { return dsrRDTools(true) }

func dsrRDTools(writes bool) []Tool {
	if !writes {
		return nil
	}
	return []Tool{{Name: CheckAgentReadiness, Annotations: Mutating(), Description: "检查这台电脑是否准备好使用 DeepSeek，并返回账户余额和可选模型。", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{
			"machineId": map[string]any{"type": "string", "maxLength": 160},
			"agent":     map[string]any{"type": "string", "maxLength": 64},
		}, "required": []string{"machineId", "agent"}, "additionalProperties": false,
	}}}
}

func dsrRDSkill() []SkillSection {
	var section SkillSection
	if err := json.Unmarshal(dsrRDSkillJSON, &section); err != nil {
		panic(err)
	}
	return []SkillSection{section}
}

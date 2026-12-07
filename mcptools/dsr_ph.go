package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

func dsrPHTools(writes bool) []Tool { return nil }

func dsrPHSkill() []SkillSection {
	return []SkillSection{{
		ID:    "conversation-state",
		Title: "对话状态",
		Body:  agenttext.T(agenttext.ZH, "session.skill.conversation_state", nil),
	}}
}

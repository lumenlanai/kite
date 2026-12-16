package sessiontools

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

const GetSkill = "kite_get_skill"

//go:embed kite_skill.json
var kiteSkillJSON []byte

type SkillSection struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	TeamBody     string `json:"-"`
	PersonalBody string `json:"-"`
	DaemonNote   string `json:"-"`
}

type ProductSkill struct {
	toolDescription string
	Name            string         `json:"name"`
	Version         int            `json:"version"`
	CriticalRules   []string       `json:"criticalRules"`
	Sections        []SkillSection `json:"sections"`
}

func KiteSkill() ProductSkill {
	return KiteSkillWith(TextOverlay{})
}

// KiteSkillWith expands the embedded text units for an edition.
func KiteSkillWith(o TextOverlay) ProductSkill {
	var raw struct {
		ProductSkill
		ToolDescription string `json:"toolDescription"`
		Sections        []struct {
			SkillSection
			TeamBody     string `json:"teamBody"`
			PersonalBody string `json:"personalBody"`
			DaemonNote   string `json:"daemonNote"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(kiteSkillJSON, &raw); err != nil {
		panic(err)
	}
	skill := raw.ProductSkill
	skill.toolDescription = ExpandEcoTokens(raw.ToolDescription, o)
	for i, rule := range skill.CriticalRules {
		skill.CriticalRules[i] = ExpandEcoTokens(rule, o)
	}
	for _, section := range raw.Sections {
		section.SkillSection.TeamBody = section.TeamBody
		section.SkillSection.PersonalBody = section.PersonalBody
		section.SkillSection.DaemonNote = section.DaemonNote
		skill.Sections = append(skill.Sections, section.SkillSection.withEcoText(o))
	}
	skill.Sections = append(skill.Sections, dsrSkillSections(o)...)
	return skill
}

func (section SkillSection) withEcoText(o TextOverlay) SkillSection {
	section.Title = ExpandEcoTokens(section.Title, o)
	section.Body = ExpandEcoTokens(section.Body, o)
	section.TeamBody = ExpandEcoTokens(section.TeamBody, o)
	section.PersonalBody = ExpandEcoTokens(section.PersonalBody, o)
	section.DaemonNote = ExpandEcoTokens(section.DaemonNote, o)
	return section
}

// SecretValueFormatInstructions returns the public Skill section used by the local MCP.
func SecretValueFormatInstructions(o TextOverlay) string {
	for _, section := range KiteSkillWith(o).Sections {
		if section.ID == "request-secret" {
			return section.Body
		}
	}
	panic("kite skill is missing the request-secret section")
}

func KiteSkillInstructions() string {
	skill := KiteSkill()
	return fmt.Sprintf("云鸢使用规范 v%d：", skill.Version) + strings.Join(skill.CriticalRules, " ")
}

func (skill ProductSkill) Tool() Tool {
	skillSections := make([]string, 0)
	for _, section := range skill.Sections {
		skillSections = append(skillSections, section.ID)
	}
	return Tool{Name: GetSkill, Annotations: ReadOnly(), Description: skill.toolDescription + KiteSkillInstructions(), InputSchema: map[string]any{"type": "object", "properties": map[string]any{"section": map[string]any{"type": "string", "enum": skillSections}}, "required": []string{}, "additionalProperties": false}}
}

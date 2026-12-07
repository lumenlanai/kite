package sessiontools

func dsrTools(writes bool) []Tool {
	var out []Tool
	for _, lane := range []func(bool) []Tool{dsrTATools, dsrPHTools, dsrATTools, dsrDFTools, dsrRDTools, dsrDCTools, dsrUITools, dsrRMTools, dsrWTTools} {
		out = append(out, lane(writes)...)
	}
	return out
}
func dsrSkillSections(o TextOverlay) []SkillSection {
	var out []SkillSection
	for _, lane := range []func() []SkillSection{dsrTASkill, dsrPHSkill, dsrATSkill, dsrDFSkill, dsrRDSkill, dsrDCSkill, dsrUISkill, dsrRMSkill, dsrWTSkill} {
		for _, section := range lane() {
			out = append(out, section.withEcoText(o))
		}
	}
	return out
}

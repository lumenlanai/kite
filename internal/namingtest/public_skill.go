package namingtest

import (
	"regexp"
	"slices"
	"strings"
)

var publicLink = regexp.MustCompile("(?:https?://|kite-action://)[^\\s`）]*")

// publicBridges are the explicit "在工具里叫…" bridges that may quote an internal word.
var publicBridges = []string{"工具里叫 action", "工具里叫 session", "工具里叫 lane", "工具里的 action", "工具里的 session", "先按 action 找", "才按 session 找", "host / `lane`", "host / lane", "`conversation.live.actions`"}

// PublicSkillHits is the same rule the cloud edition applies to its rendered public
// Skill (kitecloud scripts/naming/check-public-skill.mjs, retiredPublicTerms), so a
// retired word in mcptools/kite_skill.json fails here instead of after the next pin.
// Unlike Hits it strips URLs, keeps backticked words (the public Skill has no schema
// to tell identifiers apart), and also exempts sentences about the lead budget.
func (s *Scanner) PublicSkillHits(content string) []string {
	text := toolIdentifier.ReplaceAllString(content, "")
	text = publicLink.ReplaceAllString(text, "")
	for _, bridge := range publicBridges {
		text = strings.ReplaceAll(text, bridge, "")
	}
	for _, pattern := range s.Terms.Technical {
		text = regexp.MustCompile(pattern).ReplaceAllString(text, "")
	}
	var hits []string
	for _, word := range s.Terms.Retired.ZH {
		if strings.Contains(text, word) {
			hits = append(hits, word)
		}
	}
	for _, pattern := range append(append([]string{}, s.Terms.Retired.Patterns...), s.Terms.Retired.EN...) {
		// Go regexp has no lookahead: "X(?![abc])" is matched as X and then the next rune is checked.
		base, suffix, _ := strings.Cut(pattern, "(?![")
		excluded := strings.TrimSuffix(suffix, "])")
		for _, loc := range regexp.MustCompile("(?i)"+base).FindAllStringIndex(text, -1) {
			if excluded != "" && loc[1] < len(text) && strings.ContainsRune(excluded, []rune(text[loc[1]:])[0]) {
				continue
			}
			hits = append(hits, pattern)
			break
		}
	}
	for _, sentence := range sentences.Split(text, -1) {
		if strings.Contains(sentence, "受控工作流") || strings.Contains(sentence, "direct/route") || strings.Contains(sentence, "领队预算") {
			continue
		}
		for pattern := range s.Terms.Scoped {
			if regexp.MustCompile(pattern).MatchString(sentence) {
				hits = append(hits, pattern)
			}
		}
	}
	slices.Sort(hits)
	return slices.Compact(hits)
}

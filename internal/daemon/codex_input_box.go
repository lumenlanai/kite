package daemon

import "strings"

// The final blank above the Codex status/footer separates it from the input;
// earlier blank rows, including paragraphs containing a middle dot, are body.
func codexFooterStart(lines []visLine) int {
	footer := -1
	for i := len(lines) - 1; i >= 0; i-- {
		text := strings.TrimSpace(lines[i].text)
		lower := strings.ToLower(text)
		modelStatus := (strings.HasPrefix(lower, "gpt-") || strings.HasPrefix(lower, "gpt ") || strings.HasPrefix(lower, "codex")) && strings.Contains(text, "·")
		startupStatus := strings.EqualFold(strings.Join(strings.Fields(text), " "), "Waiting for startup · esc cancel")
		if strings.Contains(text, "? for shortcuts") || strings.Contains(text, "⚠") || modelStatus || startupStatus {
			footer = i
			break
		}
	}
	if footer < 0 {
		return -1
	}
	for i := footer; i >= 0 && i >= footer-3; i-- {
		text := strings.ToLower(strings.TrimSpace(lines[i].text))
		if (strings.HasPrefix(text, "gpt-") || strings.HasPrefix(text, "gpt ") || strings.HasPrefix(text, "codex")) && strings.Contains(text, "·") {
			return i
		}
	}
	return footer
}

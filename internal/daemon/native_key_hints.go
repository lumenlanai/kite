package daemon

import (
	"regexp"
	"strings"
)

var nativeControlGlyph = regexp.MustCompile(`(?:⌃|\^)\+?([A-Za-z])`)

// Apply only to native key-hint labels, never to question or message bodies.
func nativeKeyHintText(text string) string {
	text = strings.NewReplacer("⇧+", "shift+", "⇧", "shift+").Replace(text)
	return nativeControlGlyph.ReplaceAllStringFunc(text, func(key string) string {
		return "ctrl+" + strings.ToLower(key[len(key)-1:])
	})
}

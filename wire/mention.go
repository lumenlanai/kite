package wire

import (
	"regexp"
	"strings"
)

// MentionTokenRE matches the machine mention format also used in web's mentionText.ts.
var MentionTokenRE = regexp.MustCompile(`\{\{kite:machine:([A-Za-z0-9_-]+)\|([^{}|]+)\}\}`)

// HasMentionToken reports whether text contains a machine mention placeholder.
func HasMentionToken(text string) bool {
	return strings.Contains(text, "{{kite:machine:") && MentionTokenRE.MatchString(text)
}

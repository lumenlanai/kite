// Package tokcount provides a conservative estimate for bounded rule text.
package tokcount

import "unicode"

// Estimate counts non-ASCII characters as two tokens and ASCII word runs in
// groups of two; punctuation costs one and whitespace costs nothing. Recorded
// CLI samples include path and code text that exceeded groups of three.
func Estimate(text string) int {
	total, asciiRun := 0, 0
	flush := func() {
		total += (asciiRun + 1) / 2
		asciiRun = 0
	}
	for _, r := range text {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			asciiRun++
		case unicode.IsSpace(r):
			flush()
		case r < 128:
			flush()
			total++
		default:
			flush()
			total += 2
		}
	}
	flush()
	return total
}

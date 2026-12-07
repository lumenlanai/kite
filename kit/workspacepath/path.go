// Package workspacepath compares workspace paths independently of the host OS.
package workspacepath

import (
	"path"
	"strings"
)

// Clean returns the lexical form used to compare absolute workspace paths.
func Clean(raw string) (string, bool) {
	clean, caseSensitive, ok := CleanKeepingCase(raw)
	if !ok {
		return "", false
	}
	if caseSensitive {
		return clean, true
	}
	return strings.ToLower(clean), true
}

// CleanKeepingCase preserves the spelling used when creating or displaying a path.
// It accepts absolute Unix, drive-letter and UNC paths and reports their case sensitivity.
func CleanKeepingCase(raw string) (clean string, caseSensitive, ok bool) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsAny(p, "\x00\r\n") {
		return "", false, false
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(p, "//") {
		rest := strings.TrimLeft(p, "/")
		cleaned := path.Clean("/" + rest)
		parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return "", false, false
		}
		return "//" + strings.TrimPrefix(cleaned, "/"), false, true
	}
	if len(p) >= 2 && p[1] == ':' {
		if len(p) < 3 || p[2] != '/' || !isASCIILetter(p[0]) {
			return "", false, false
		}
		cleaned := path.Clean("/" + strings.TrimLeft(p[3:], "/"))
		return p[:2] + cleaned, false, true
	}
	if !strings.HasPrefix(p, "/") {
		return "", false, false
	}
	return path.Clean(p), true, true
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// Contains compares cleaned paths at a directory boundary.
func Contains(root, candidate string) bool {
	if candidate == root {
		return true
	}
	return strings.HasPrefix(candidate, strings.TrimRight(root, "/")+"/")
}

// Package appview validates self-contained application view documents.
package appview

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	MaxIconBytes = 256 << 10
	MaxViewBytes = 2 << 20
)

var (
	ErrViewInvalid          = errors.New("view_invalid")
	viewTagPattern          = regexp.MustCompile(`(?is)<[a-z][^>]*>`)
	viewExternalAttrPattern = regexp.MustCompile(`(?i)\b(?:src|href)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
)

// CheckView checks a single self-contained application view document.
func CheckView(body []byte) error {
	if len(body) == 0 || len(body) > MaxViewBytes || !utf8.Valid(body) {
		return ErrViewInvalid
	}
	text := string(body)
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "<html") && !strings.Contains(lower, "<!doctype html") {
		return ErrViewInvalid
	}
	for _, tag := range viewTagPattern.FindAllString(text, -1) {
		for _, match := range viewExternalAttrPattern.FindAllStringSubmatch(tag, -1) {
			value := ""
			for _, candidate := range match[1:] {
				if candidate != "" {
					value = strings.TrimSpace(candidate)
					break
				}
			}
			if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(strings.ToLower(value), "data:") {
				continue
			}
			return ErrViewInvalid
		}
	}
	return nil
}

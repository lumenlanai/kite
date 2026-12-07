// Package toolalias matches the two wire names of a Kite session tool.
package toolalias

import (
	"errors"
	"strings"
)

type Names struct {
	canonical string
	bare      string
}

func New(canonical, bare string) (Names, error) {
	for _, name := range []string{canonical, bare} {
		if name == "" || strings.TrimSpace(name) != name {
			return Names{}, errors.New("invalid tool name")
		}
	}
	return Names{canonical: canonical, bare: bare}, nil
}

// Called returns the exact spelling the client used when it names this tool.
func (names Names) Called(name string) (string, bool) {
	if name != "" && (name == names.canonical || name == names.bare) {
		return name, true
	}
	return "", false
}

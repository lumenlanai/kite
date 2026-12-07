// Package configenv defines the common daemon/relay environment syntax.
package configenv

import (
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

// KeySet records the keys a component reads while it loads its settings.
type KeySet map[string]struct{}

func (keys *KeySet) Track(getenv func(string) string) func(string) string {
	return func(key string) string {
		keys.Add(key)
		return getenv(key)
	}
}

func (keys *KeySet) Add(names ...string) {
	if *keys == nil {
		*keys = make(KeySet, len(names))
	}
	for _, name := range names {
		(*keys)[name] = struct{}{}
	}
}

func (keys KeySet) Names() []string {
	return slices.Sorted(maps.Keys(keys))
}

func Bool(key string, fallback bool) bool {
	return ParseBool(os.Getenv(key), fallback)
}

func ParseBool(value string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "t", "yes":
		return true
	case "0", "false", "f", "no":
		return false
	default:
		return fallback
	}
}
func Duration(key string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return fallback
	}
	return d
}
func SplitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	out := make([]string, 0)
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

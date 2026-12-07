package sessiontools

import (
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
)

var LaneKinds = []string{"research", "design", "review", "impl", "ui", "merge", "release"}

var laneKindAliases = map[string]string{"implement": "impl", "implementation": "impl", agenttext.T(agenttext.ZH, "lane.kind.alias_impl", nil): "impl"}

func NormalizeLaneKind(raw string) (string, bool) {
	kind := strings.ToLower(strings.TrimSpace(raw))
	if alias, ok := laneKindAliases[kind]; ok {
		kind = alias
	}
	for _, valid := range LaneKinds {
		if kind == valid {
			return kind, true
		}
	}
	return kind, false
}

func LaneKindScenes(raw string) []string {
	kind, _ := NormalizeLaneKind(raw)
	switch kind {
	case "research":
		return []string{"member", "design"}
	case "design":
		return []string{"member", "design", "ui_copy"}
	case "impl", "merge":
		return []string{"member", "merge_ci"}
	case "ui":
		return []string{"member", "ui_copy"}
	case "release":
		return []string{"member", "release", "merge_ci"}
	default:
		return []string{"member"}
	}
}

func LaneKindImplements(raw string) (bool, bool) {
	kind, known := NormalizeLaneKind(raw)
	if !known {
		return false, false
	}
	return kind != "research" && kind != "design" && kind != "review", true
}

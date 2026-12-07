package relay

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/tokcount"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

const rulesBlockTokenBudget = 1500

type ruleTarget struct {
	Kind   string
	Scenes []string
}

type ruleRef struct {
	ID      string `json:"id"`
	Seq     int    `json:"seq"`
	Version uint64 `json:"version"`
}

type ruleBlock struct {
	Text     string    `json:"text"`
	Items    []ruleRef `json:"items"`
	Overflow []int     `json:"overflow"`
	Others   []int     `json:"others"`
	Tokens   int       `json:"tokens"`
}

func laneRuleTarget(lane ActionLane) (string, ruleTarget) {
	kind := ""
	var scenes []string
	if lane.Contract != nil {
		kind = lane.Contract.Kind
		scenes = append(scenes, lane.Contract.Scenes...)
	}
	if normalized, known := sessiontools.NormalizeLaneKind(kind); known {
		kind = normalized
	}
	if len(scenes) == 0 {
		scenes = sessiontools.LaneKindScenes(kind)
	}
	return kind, ruleTarget{Kind: "lane", Scenes: scenes}
}

func renderRulesBlock(snap *ruleSnapshot, target ruleTarget, budget int) ruleBlock {
	out := ruleBlock{Items: []ruleRef{}, Overflow: []int{}, Others: []int{}}
	if snap == nil || budget <= 0 {
		return out
	}
	matched := []AccountRule{}
	for _, rule := range snap.Rules {
		if !rule.inUse() {
			continue
		}
		if target.Kind == "lane" && len(rule.Scenes) == 1 && rule.Scenes[0] == "host" {
			continue
		}
		match := false
		for _, scene := range target.Scenes {
			if slices.Contains(rule.Scenes, scene) {
				match = true
				break
			}
		}
		if match {
			matched = append(matched, rule)
		} else if target.Kind == "lane" && !(len(rule.Scenes) == 1 && rule.Scenes[0] == "host") {
			out.Others = append(out.Others, rule.Seq)
		}
	}
	sort.Ints(out.Others)
	sort.SliceStable(matched, func(i, j int) bool {
		if len(target.Scenes) > 0 {
			left, right := slices.Contains(matched[i].Scenes, target.Scenes[0]), slices.Contains(matched[j].Scenes, target.Scenes[0])
			if left != right {
				return left
			}
		}
		return matched[i].Seq < matched[j].Seq
	})
	if len(matched) == 0 && len(out.Others) == 0 {
		return out
	}
	formatIDs := func(nums []int) string {
		parts := make([]string, len(nums))
		for i, n := range nums {
			parts[i] = fmt.Sprintf("#%d", n)
		}
		return strings.Join(parts, " ")
	}
	for count := len(matched); count >= 0; count-- {
		heading := "rules.block.heading"
		if target.Kind == "host" {
			heading = "rules.block.host_heading"
		}
		lines := []string{"<!-- kite:rules -->", agenttext.T(agenttext.ZH, heading, nil)}
		for _, rule := range matched[:count] {
			lines = append(lines, fmt.Sprintf("- #%d %s", rule.Seq, rule.OneLine))
		}
		overflow := make([]int, 0, len(matched)-count)
		for _, rule := range matched[count:] {
			overflow = append(overflow, rule.Seq)
		}
		if len(overflow) > 0 {
			lines = append(lines, agenttext.T(agenttext.ZH, "rules.block.overflow", agenttext.P{"ids": formatIDs(overflow)}))
		}
		if len(out.Others) > 0 {
			lines = append(lines, agenttext.T(agenttext.ZH, "rules.block.others", agenttext.P{"ids": formatIDs(out.Others)}))
		}
		lines = append(lines, "<!-- /kite:rules -->")
		text := strings.Join(lines, "\n")
		if tokens := tokcount.Estimate(text); tokens <= budget {
			out.Text, out.Tokens, out.Overflow = text, tokens, overflow
			for _, rule := range matched[:count] {
				out.Items = append(out.Items, ruleRef{ID: rule.ID, Seq: rule.Seq, Version: rule.Version})
			}
			return out
		}
	}
	return out
}

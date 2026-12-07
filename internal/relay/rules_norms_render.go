package relay

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/tokcount"
)

const (
	teamNormsStart       = "<!-- kite:team-norms -->"
	teamNormsEnd         = "<!-- /kite:team-norms -->"
	teamNormsTokenBudget = 800
)

type teamNormsBlock struct {
	Text  string
	Items []ruleRef
}

func renderTeamNormsBlock(snap []MemoryEntry, target ruleTarget, repoAssetID string, budget int) teamNormsBlock {
	var selection []MemoryEntry
	for _, entry := range snap {
		lib := entry.Library
		if !lib.Pinned && lib.Kind != "norm" ||
			len(lib.Repos) != 0 && !slices.Contains(lib.Repos, repoAssetID) ||
			(lib.Scene != "" && lib.Scene != "general" && lib.Scene != "unclassified" && !slices.Contains(target.Scenes, lib.Scene) && lib.Scene != target.Kind) {
			continue
		}
		selection = append(selection, entry)
	}
	if len(selection) == 0 || budget <= 0 {
		return teamNormsBlock{}
	}
	rank := func(entry MemoryEntry) int {
		n := 0
		if !entry.Library.Pinned {
			n += 10
		}
		switch {
		case entry.Layer == MemoryLayerOrg && entry.Library.Mandatory:
		case entry.Layer == MemoryLayerTeam && len(entry.Library.Repos) != 0:
			n += 1
		case entry.Layer == MemoryLayerTeam:
			n += 2
		default:
			n += 3
		}
		return n
	}
	slices.SortStableFunc(selection, func(a, b MemoryEntry) int {
		if aRank, bRank := rank(a), rank(b); aRank != bRank {
			return aRank - bRank
		}
		return strings.Compare(a.ID, b.ID)
	})
	heading := agenttext.T(agenttext.ZH, "team_memory.brief.heading", nil)
	format := func(lines []string, remaining int) string {
		body := teamNormsStart + "\n" + heading + "\n" + strings.Join(lines, "\n")
		if remaining > 0 {
			body += "\n" + agenttext.T(agenttext.ZH, "team_memory.brief.more", agenttext.P{"count": fmt.Sprint(remaining)})
		}
		return body + "\n" + teamNormsEnd
	}
	var block teamNormsBlock
	var lines []string
	for _, entry := range selection {
		lib := entry.Library
		detail := lib.Title + " — " + lib.Purpose
		if lib.Pinned {
			detail = entry.Content
		}
		detail = strings.Join(strings.Fields(detail), " ")
		label := string(entry.Layer)
		if lib.Mandatory {
			label += " mandatory"
		}
		line := fmt.Sprintf("- [%s · %s] %s", entry.ID, label, detail)
		if tokcount.Estimate(format(append(lines, line), len(selection)-len(lines)-1)) <= budget {
			lines = append(lines, line)
			block.Items = append(block.Items, ruleRef{ID: entry.ID, Version: entry.LibraryVersion})
		}
	}
	block.Text = format(lines, len(selection)-len(lines))
	if tokcount.Estimate(block.Text) > budget {
		return teamNormsBlock{}
	}
	return block
}

func stripTeamNormsBlock(body string) string {
	if !strings.HasPrefix(body, teamNormsStart+"\n") {
		return body
	}
	_, rest, ok := strings.Cut(body, "\n"+teamNormsEnd)
	if !ok {
		return body
	}
	if rest == "" {
		return ""
	}
	if rest, ok = strings.CutPrefix(rest, "\n\n"); ok {
		return rest
	}
	return body
}

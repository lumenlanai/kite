package relay

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/tokcount"
	"github.com/lumenlanai/kite/relay/relaytest"
)

func TestTeamNormsInBriefs(t *testing.T) {
	entries := []ext.MemoryEntry{
		{ID: "R1", Layer: ext.MemoryLayerTeam, LibraryVersion: 4, Content: "Private full body R", Library: ext.MemoryLibrary{Kind: "norm", Repos: []string{"R"}, Title: "R rules", Purpose: "R index"}},
		{ID: "S1", Layer: ext.MemoryLayerTeam, LibraryVersion: 2, Content: "Private full body S", Library: ext.MemoryLibrary{Kind: "norm", Repos: []string{"S"}, Title: "S rules", Purpose: "S index"}},
		{ID: "G1", Layer: ext.MemoryLayerOrg, LibraryVersion: 6, Content: "Private full body global", Library: ext.MemoryLibrary{Kind: "norm", Mandatory: true, Title: "Global rules", Purpose: "Global index"}},
		{ID: "P1", Layer: ext.MemoryLayerOrg, LibraryVersion: 1, Content: "First pinned sentence.", Library: ext.MemoryLibrary{Kind: "note", Pinned: true, Mandatory: false}},
		{ID: "P2", Layer: ext.MemoryLayerTeam, LibraryVersion: 1, Content: "Second pinned sentence.", Library: ext.MemoryLibrary{Kind: "note", Pinned: true}},
		{ID: "P3", Layer: ext.MemoryLayerTeam, LibraryVersion: 1, Content: "Third pinned sentence.", Library: ext.MemoryLibrary{Kind: "note", Pinned: true}},
	}
	target := ruleTarget{Kind: "Implement", Scenes: []string{"member"}}
	var r, s teamNormsBlock
	for _, row := range []struct {
		repo, included, excluded string
		block                    *teamNormsBlock
	}{
		{"R", "R rules — R index", "S rules", &r},
		{"S", "S rules — S index", "R rules", &s},
	} {
		*row.block = renderTeamNormsBlock(entries, target, row.repo, teamNormsTokenBudget)
		for _, want := range []string{row.included, "Global rules — Global index", "First pinned sentence.", "Second pinned sentence.", "Third pinned sentence."} {
			if !strings.Contains(row.block.Text, want) {
				t.Errorf("%s omitted %q: %s", row.repo, want, row.block.Text)
			}
		}
		if strings.Contains(row.block.Text, row.excluded) || strings.Contains(row.block.Text, "Private full body") {
			t.Errorf("%s included irrelevant repository or document body: %s", row.repo, row.block.Text)
		}
	}
	if !slices.Contains(r.Items, ruleRef{ID: "R1", Version: 4}) || slices.Contains(r.Items, ruleRef{ID: "S1", Version: 2}) {
		t.Fatalf("R task snapshot refs: %+v", r.Items)
	}
	brief := r.Text + "\n\n" + "Body"
	if got := s.Text + "\n\n" + stripTeamNormsBlock(brief); strings.Count(got, teamNormsStart) != 1 ||
		strings.Contains(got, "R rules") || !strings.HasSuffix(got, "Body") {
		t.Fatalf("redispatch failed to replace the old block: %s", got)
	}
	for i := range 50 {
		entries = append(entries, ext.MemoryEntry{ID: fmt.Sprintf("extra-%d", i), Layer: ext.MemoryLayerTeam,
			Library: ext.MemoryLibrary{Kind: "norm", Title: fmt.Sprintf("Additional norm %d", i), Purpose: strings.Repeat("预算", 100)}})
	}
	overflow := renderTeamNormsBlock(entries, target, "R", 800)
	if tokcount.Estimate(overflow.Text) > 800 || len(overflow.Items) >= len(entries)-1 || !strings.Contains(overflow.Text, "另有") {
		t.Fatalf("overflow block exceeds budget or lacks a remainder notice: %s", overflow.Text)
	}
	core, ctx, owner := newTestApp(), t.Context(), "norms-fixture-owner"
	core.caps.TeamPolicy = true
	core.plugins = append(core.plugins, teamNormsFixturePolicy{entries: entries[:6]})
	refs := map[string]ext.MemoryEntry{"R1": entries[0], "S1": entries[1]}
	core.rules = newMemRuleRepo()
	if _, _, err := core.rules.Tx(ctx, owner, nil, func(snap *ruleSnapshot) (any, error) {
		snap.put(AccountRule{ID: "rule-shared-brief", Seq: 1, Version: 1, State: ruleStateActive,
			OneLine: "Rule marker before shared memory.", Scenes: []string{"member", "host"}})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	head, err := core.createActionDraft(ctx, owner, userActor, createDraftInput{Codename: "Team brief", Goal: "Work in each repository."})
	if err != nil {
		t.Fatal(err)
	}
	task, err := core.loadCodenameTask(ctx, owner, head.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"R", "S"} {
		path := "任务单/" + repo + ".md"
		doc, _, err := core.putActionDoc(ctx, owner, userActor, task.ID, path, "", []byte("Brief payload."), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		lane := ActionLane{LaneKey: repo, BriefDoc: path, Contract: &LaneContract{BriefVersion: doc.Version, Kind: "implement",
			Planned: &LaneCarrier{MachineID: "m-team-norms", Workspace: "/repo/" + repo}}}
		for range 2 {
			// M6: core owns brief materialization, frozen versions and the resume pack; team owns the rendered norms.
			info, err := core.materializeLaneBrief(ctx, task, &lane)
			if err != nil {
				t.Fatal(err)
			}
			want := refs[repo+"1"]
			if info.Snapshot == nil || !slices.Contains(info.Snapshot.TeamNorms, ruleRef{ID: want.ID, Version: want.LibraryVersion}) {
				t.Fatalf("%s brief has wrong frozen references: %+v", repo, info.Snapshot)
			}
			stored, err := core.Actions().ReadDoc(ctx, owner, task.ID, path, lane.Contract.BriefVersion, 0, 0)
			body := stored.Text
			if err != nil || stored.Truncated || !strings.HasPrefix(body, "<!-- kite:rules -->") ||
				strings.Index(body, teamNormsStart) <= strings.Index(body, "<!-- /kite:rules -->") ||
				strings.Count(body, teamNormsStart) != 1 || !strings.Contains(body, repo+" rules") ||
				strings.Contains(body, "Private full body") || !strings.HasSuffix(body, "Brief payload.") {
				t.Fatalf("%s brief content: %s (%v)", repo, body, err)
			}
		}
	}
	resume, err := core.buildResumePackFor(ctx, task)
	if err != nil || !strings.Contains(resume.Text, "Global rules — Global index") ||
		strings.Index(resume.Text, teamNormsStart) <= strings.Index(resume.Text, "Rule marker before shared memory.") ||
		strings.Contains(resume.Text, "Private full body") {
		t.Fatalf("resume omitted or misplaced the team index: %s (%v)", resume.Text, err)
	}
}

type teamNormsFixturePolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
	entries []ext.MemoryEntry
}

func (p teamNormsFixturePolicy) TeamNormsSnapshot(context.Context, string) ([]ext.MemoryEntry, error) {
	return p.entries, nil
}

func (teamNormsFixturePolicy) TeamNormsLaneRepo(_ context.Context, _, _, workspace string) (string, error) {
	return strings.TrimPrefix(workspace, "/repo/"), nil
}

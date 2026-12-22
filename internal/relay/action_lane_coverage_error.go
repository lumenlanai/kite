package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type laneCoverageProblem struct {
	Index       *int   `json:"index,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Field       string `json:"field"`
	Issue       string `json:"issue"`
	Got         any    `json:"got"`
	ProjectID   string `json:"projectId,omitempty"`
	MilestoneID string `json:"milestoneId,omitempty"`
}

type laneCoverageError struct {
	Code            string                `json:"error"`
	LaneKey         string                `json:"laneKey,omitempty"`
	DossierRevision uint64                `json:"dossierRevision"`
	Problems        []laneCoverageProblem `json:"problems"`
	Remaining       int                   `json:"remaining"`
	Examples        map[string]LaneCover  `json:"examples,omitempty"`
	Candidates      *laneCoverCandidates  `json:"candidates,omitempty"`
	BoundProjects   []laneBoundProject    `json:"boundProjects"`
	UpsertExample   map[string]any        `json:"upsertExample,omitempty"`
	BindExample     map[string]any        `json:"bindExample,omitempty"`
}

type laneBoundProject struct {
	ProjectID    string   `json:"projectId"`
	MilestoneIDs []string `json:"milestoneIds"`
}

func laneBoundProjects(binding ActionBinding) []laneBoundProject {
	out := make([]laneBoundProject, 0, len(binding.Projects))
	for _, project := range binding.Projects {
		out = append(out, laneBoundProject{project.RobinProjectID, project.MilestoneIDs})
	}
	return out
}

type laneCoverCandidates struct {
	Lanes         []string            `json:"lanes"`
	LocalCriteria []map[string]string `json:"localCriteria"`
}

func (e *laneCoverageError) Error() string { return e.Code }

func (e *laneCoverageError) hint() string {
	var hint strings.Builder
	for _, p := range e.Problems {
		got := p.Got
		if got == nil {
			got = agenttext.T(agenttext.ZH, "lane.coverage.unspecified", nil)
		}
		reason := agenttext.T(agenttext.ZH, "lane.coverage."+p.Issue, agenttext.P{
			"got": got, "projectId": p.ProjectID, "milestoneId": p.MilestoneID,
		})
		if p.Index != nil {
			fmt.Fprintln(&hint, agenttext.T(agenttext.ZH, "lane.coverage.line", agenttext.P{"index": *p.Index + 1, "kind": p.Kind, "reason": reason}))
		} else {
			fmt.Fprintln(&hint, p.Field+"："+reason+"。")
		}
	}
	if len(e.Examples) > 0 {
		examples, _ := json.Marshal(e.Examples)
		fmt.Fprintln(&hint, agenttext.T(agenttext.ZH, "lane.coverage.examples", agenttext.P{"examples": string(examples)}))
	}
	if e.Code == "lane_coverage_out_of_scope" {
		bound, _ := json.Marshal(e.BoundProjects)
		fmt.Fprintln(&hint, agenttext.T(agenttext.ZH, "lane.coverage.bound", agenttext.P{"bindings": string(bound)}))
	}
	if e.BindExample != nil {
		fmt.Fprintln(&hint, agenttext.T(agenttext.ZH, "lane.coverage.bind", agenttext.P{"rev": e.DossierRevision}))
	}
	return strings.TrimSpace(hint.String())
}

func (a *App) laneCoverageReceipt(ctx context.Context, t AgentTask, lane, code string, b ActionBinding, problems []laneCoverageProblem) *laneCoverageError {
	e := &laneCoverageError{Code: code, LaneKey: lane, DossierRevision: t.DossierRev, Problems: problems, BoundProjects: laneBoundProjects(b)}
	var missing []ActionCriterionRef
	for _, p := range problems {
		if p.Issue == "robin_project_not_bound" || p.Issue == "robin_milestone_not_bound" {
			missing = append(missing, ActionCriterionRef{ProjectID: p.ProjectID, MilestoneID: p.MilestoneID})
		}
	}
	if len(missing) > 0 {
		e.BindExample = laneCoverageBindExample(t, b, missing)
	}
	if len(problems) > 8 {
		e.Problems, e.Remaining = problems[:8], len(problems)-8
	}
	if lane == "" {
		return e
	}
	e.Candidates = &laneCoverCandidates{Lanes: []string{}, LocalCriteria: []map[string]string{}}
	if lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID); err == nil {
		for _, l := range lanes {
			if l.LaneKey != lane {
				e.Candidates.Lanes = append(e.Candidates.Lanes, l.LaneKey)
			}
			if len(e.Candidates.Lanes) == 20 {
				break
			}
		}
	}
	if criteria, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID); err == nil {
		for _, c := range criteria[:min(20, len(criteria))] {
			e.Candidates.LocalCriteria = append(e.Candidates.LocalCriteria, map[string]string{"id": c.ID, "title": c.Title})
		}
	}
	e.Examples = map[string]LaneCover{}
	support := func() {
		if keys := e.Candidates.Lanes; len(keys) > 0 {
			e.Examples["support"] = LaneCover{Kind: "support", LaneKey: keys[0], Reason: agenttext.T(agenttext.ZH, "lane.coverage.support_example", agenttext.P{"laneKey": keys[0]})}
		}
	}
	local := func() {
		if cs := e.Candidates.LocalCriteria; len(cs) > 0 {
			e.Examples["local_criterion"] = LaneCover{Kind: "local_criterion", Code: cs[0]["id"]}
		}
	}
	robin := func(p laneCoverageProblem) {
		if r, ok := laneCoverageRobinExample(t, b, p); ok {
			e.Examples["robin_criterion"] = LaneCover{Kind: "robin_criterion", ProjectID: r.ProjectID, MilestoneID: r.MilestoneID, Code: r.Code, EvidenceStage: "merge"}
		}
	}
	for _, p := range problems {
		switch {
		case p.Kind == "support":
			support()
		case p.Kind == "local_criterion":
			local()
		case p.Kind == "robin_criterion", p.Kind == "robin_plan_item":
			// Plan items have no reliable example source; a registered criterion is the usable alternative.
			robin(p)
		case p.Issue == "coverage_missing", p.Issue == "kind_unknown":
			robin(p)
			local()
			support()
		}
	}
	for _, kind := range []string{"robin_criterion", "local_criterion", "support"} {
		if cover, ok := e.Examples[kind]; ok {
			e.UpsertExample = map[string]any{"actionId": t.ID, "expectedRevision": t.DossierRev, "ops": []any{map[string]any{
				"op": "upsert_lane", "lane": map[string]any{"laneKey": lane, "covers": []LaneCover{cover}},
			}}}
			break
		}
	}
	return e
}

// laneCoverageRobinExample picks a criterion ref registered on the action whose
// project and milestone are in the current binding, preferring the problem's milestone.
func laneCoverageRobinExample(t AgentTask, b ActionBinding, p laneCoverageProblem) (ActionCriterionRef, bool) {
	g, err := governanceOf(t)
	if err != nil {
		return ActionCriterionRef{}, false
	}
	var first *ActionCriterionRef
	for i, r := range g.CriterionRefs {
		project, bound := b.project(r.ProjectID)
		if !bound || project.RobinProjectID != r.ProjectID || !slices.Contains(project.MilestoneIDs, r.MilestoneID) || r.Code == "" {
			continue
		}
		if p.ProjectID != "" && p.MilestoneID != "" && r.ProjectID == p.ProjectID && r.MilestoneID == p.MilestoneID {
			return r, true
		}
		if first == nil {
			first = &g.CriterionRefs[i]
		}
	}
	if first == nil {
		return ActionCriterionRef{}, false
	}
	return *first, true
}

func laneCoverageBindExample(t AgentTask, b ActionBinding, missing []ActionCriterionRef) map[string]any {
	refs := make([]ActionCriterionRef, 0, len(missing))
	for _, r := range missing {
		if r.ProjectID != "" && r.MilestoneID != "" {
			refs = append(refs, r)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	example := referenceReadScope(b, refs)
	// The write schema accepts the binding fields. The relay restores existing
	// project association metadata from storage when it applies the replacement.
	for i := range example.Projects {
		example.Projects[i].Basis = nil
		example.Projects[i].FlickerLinks = nil
	}
	if validateActionBinding(example) != nil {
		return nil
	}
	return map[string]any{"tool": sessiontools.BindActionProject, "arguments": map[string]any{
		"actionId": t.ID, "expectedRevision": t.DossierRev, "binding": example,
	}}
}

func scopeCoverageReceipt(t AgentTask, b ActionBinding, r ActionCriterionRef, kind, field string) *laneCoverageError {
	issue, got := "robin_milestone_not_bound", r.MilestoneID
	if _, bound := b.project(r.ProjectID); !bound {
		issue, got = "robin_project_not_bound", r.ProjectID
		if field == "milestoneId" {
			field = "projectId"
		}
	}
	return &laneCoverageError{
		Code: "lane_coverage_out_of_scope", DossierRevision: t.DossierRev, BoundProjects: laneBoundProjects(b),
		Problems:    []laneCoverageProblem{{Kind: kind, Field: field, Issue: issue, Got: got, ProjectID: r.ProjectID, MilestoneID: r.MilestoneID}},
		BindExample: laneCoverageBindExample(t, b, []ActionCriterionRef{r}),
	}
}

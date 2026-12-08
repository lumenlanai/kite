package relay

import (
	"context"
	"slices"
)

const actionCriterionRefsMax = 10000

func appendCriterionRef(refs []ActionCriterionRef, r ActionCriterionRef) []ActionCriterionRef {
	if !slices.Contains(refs, r) {
		return append(refs, r)
	}
	return refs
}
func validateCriterionRefs(t AgentTask, b ActionBinding, refs []ActionCriterionRef) error {
	if len(refs) > actionCriterionRefsMax {
		return errInvalidArguments
	}
	seen := map[ActionCriterionRef]bool{}
	for _, r := range refs {
		p, ok := b.project(r.ProjectID)
		if !ok || !slices.Contains(p.MilestoneIDs, r.MilestoneID) {
			return scopeCoverageReceipt(t, b, r, "robin_criterion", "milestoneId")
		}
		if r.ProjectID == "" || r.MilestoneID == "" || r.Code == "" || len(r.Code) > 64 || seen[r] {
			return errInvalidArguments
		}
		if err := scanDossierText(r.ProjectID, r.MilestoneID, r.Code); err != nil {
			return err
		}
		seen[r] = true
	}
	return nil
}
func (a *App) setActionCriterionRefs(ctx context.Context, owner string, actor dossierActor, taskID string, expected uint64, refs []ActionCriterionRef) (dossierUpdateResult, actionBindingView, error) {
	return a.changeActionGovernance(ctx, owner, actor, taskID, expected, func(t AgentTask, g ActionGovernance) (ActionGovernance, error) {
		for _, r := range refs {
			if r.Code == "*" && !slices.Contains(g.CriterionRefs, r) {
				return g, errInvalidArguments
			}
		}
		scope := g.Binding
		for _, r := range refs {
			if !refInBinding(scope, r) && !slices.Contains(g.CriterionRefs, r) {
				return g, scopeCoverageReceipt(t, scope, r, "robin_criterion", "milestoneId")
			}
		}
		if err := validateCriterionRefs(t, referenceReadScope(scope, refs), refs); err != nil {
			return g, err
		}
		g.CriterionRefs = refs
		return g, nil
	})
}

func pureCriterionRefsRemoval(before, after []ActionCriterionRef) bool {
	if len(after) >= len(before) {
		return false
	}
	for _, r := range after {
		if !slices.Contains(before, r) {
			return false
		}
	}
	return true
}

func referenceReadScope(b ActionBinding, refs []ActionCriterionRef) ActionBinding {
	out := ActionBinding{Projects: []ActionProjectBinding{}}
	for _, p := range b.Projects {
		p.MilestoneIDs = slices.Clone(p.MilestoneIDs)
		out.Projects = append(out.Projects, p)
	}
	for _, r := range refs {
		at := slices.IndexFunc(out.Projects, func(p ActionProjectBinding) bool { return p.RobinProjectID == r.ProjectID })
		if at < 0 {
			out.Projects = append(out.Projects, ActionProjectBinding{RobinProjectID: r.ProjectID, MilestoneIDs: []string{r.MilestoneID}})
		} else if !slices.Contains(out.Projects[at].MilestoneIDs, r.MilestoneID) {
			out.Projects[at].MilestoneIDs = append(out.Projects[at].MilestoneIDs, r.MilestoneID)
		}
	}
	return out
}
func refInBinding(b ActionBinding, r ActionCriterionRef) bool {
	p, ok := b.project(r.ProjectID)
	return ok && slices.Contains(p.MilestoneIDs, r.MilestoneID)
}
func refClosedInView(r ActionCriterionRef, cs []actionCriterionProjection) bool {
	found := false
	for _, c := range cs {
		if c.ProjectID == r.ProjectID && c.MilestoneID == r.MilestoneID && (r.Code == "*" || c.Code == r.Code) {
			found = true
			if !referenceCriterionClosed(c) {
				return false
			}
		}
	}
	return found || r.Code == "*"
}

type criterionRefRemoval struct {
	Ref      ActionCriterionRef
	Expected *uint64
}

func (a *App) removeActionCriterionRef(ctx context.Context, owner string, actor dossierActor, taskID string, expected *uint64, ref ActionCriterionRef) (dossierUpdateResult, actionBindingView, error) {
	rev := uint64(0)
	if expected != nil {
		rev = *expected
	}
	return a.changeActionGovernance(ctx, owner, actor, taskID, rev, func(_ AgentTask, g ActionGovernance) (ActionGovernance, error) {
		if at := slices.Index(g.CriterionRefs, ref); at >= 0 {
			g.CriterionRefs = slices.Delete(slices.Clone(g.CriterionRefs), at, at+1)
		}
		return g, nil
	}, criterionRefRemoval{Ref: ref, Expected: expected})
}

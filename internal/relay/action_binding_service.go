package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
)

// changeActionBindingWithCriteria is the domain boundary shared by dossier Web and MCP writes.
func (a *App) changeActionBindingWithCriteria(ctx context.Context, owner string, actor dossierActor, taskID string, expected uint64, b ActionBinding, includeAll bool, frozenRefs ...*[]ActionCriterionRef) (dossierUpdateResult, actionBindingView, error) {
	return a.changeActionGovernance(ctx, owner, actor, taskID, expected, func(t AgentTask, g ActionGovernance) (ActionGovernance, error) {
		if err := validateActionBinding(b); err != nil {
			return g, err
		}
		beforeView := actionBindingView{}
		loaded := false
		for _, r := range g.CriterionRefs {
			if !refInBinding(b, r) {
				if !loaded {
					var err error
					beforeView, err = a.resolveActionBinding(ctx, t)
					if err != nil {
						return g, err
					}
					loaded = true
				}
				if !refClosedInView(r, beforeView.Criteria) {
					return g, errors.New("action_binding_in_use")
				}
			}
		}
		g.Binding, g.UnlinkedProjects = normalizeBindingBasis(g, b)
		if len(frozenRefs) > 0 && frozenRefs[0] != nil {
			g.CriterionRefs = *frozenRefs[0]
		} else if includeAll {
			ms, err := a.bindingProjection(ctx, t, b)
			if err != nil {
				return g, err
			}
			for _, m := range ms {
				for _, c := range m.Criteria {
					g.CriterionRefs = appendCriterionRef(g.CriterionRefs, ActionCriterionRef{ProjectID: m.ProjectID, MilestoneID: m.ID, Code: c.Code})
				}
			}
		}
		return g, validateCriterionRefs(t, referenceReadScope(g.Binding, g.CriterionRefs), g.CriterionRefs)
	})
}
func (a *App) changeActionGovernance(ctx context.Context, owner string, actor dossierActor, taskID string, expected uint64, mutate func(AgentTask, ActionGovernance) (ActionGovernance, error), removals ...criterionRefRemoval) (dossierUpdateResult, actionBindingView, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return dossierUpdateResult{}, actionBindingView{}, err
	}
	result := dossierUpdateResult{Revision: t.DossierRev, Codename: t.Codename}
	if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
		return result, actionBindingView{}, err
	}
	g, err := governanceOf(t)
	if err != nil {
		return result, actionBindingView{}, err
	}
	before := g
	g, err = mutate(t, g)
	if err != nil {
		return result, actionBindingView{}, err
	}
	encoded, err := json.Marshal(g)
	if err != nil {
		return result, actionBindingView{}, err
	}
	prospective := t
	prospective.GovernanceJSON = string(encoded)
	var view actionBindingView
	if digest.JSON(before.Binding) == digest.JSON(g.Binding) && pureCriterionRefsRemoval(before.CriterionRefs, g.CriterionRefs) {
		view, err = a.projectActionBinding(ctx, prospective)
	} else {
		view, err = a.resolveActionBinding(ctx, prospective)
	}
	if err != nil {
		return result, view, err
	}
	if sameDossierJSON(t.GovernanceJSON, string(encoded)) {
		return result, view, nil
	}
	docs, err := a.dossier.ListDocs(ctx, owner, t.ID)
	if err != nil {
		return result, view, err
	}
	for _, doc := range docs {
		if doc.Kind == docKindGoal && doc.FinalizedAt != nil && !actor.Confirmed {
			return result, view, needsConfirmError{Reasons: []string{"scope_change_requires_decision"}}
		}
	}
	payload := string(encoded)
	guard := TaskGuard{Writable: true}
	if actor.Kind == dossierActorSession && t.State != actionStateDraft {
		guard.Host = actor.ID
	}
	now := time.Now()
	change, err := json.Marshal(struct {
		Before ActionBinding `json:"before"`
		After  ActionBinding `json:"after"`
	}{Before: before.Binding, After: g.Binding})
	if err != nil {
		return result, view, err
	}
	log := ActionLogEntry{Owner: owner, TaskID: t.ID, Kind: logKindHandoff, Body: "更新会话的项目绑定与条件引用", Writer: actor.writer(), At: now, Refs: []string{"binding-change:" + string(change)}}

	batch := dossierBatch{Expected: &expected, Patch: DossierMetaPatch{GovernanceJSON: &payload, Log: &log}, Guard: guard, Writer: actor.writer(), Now: now, AllowFinalized: actor.Confirmed}
	if len(removals) > 0 {
		batch.RemoveCriterionRef = &removals[0].Ref
		batch.Expected = removals[0].Expected
	}
	got, err := a.commitDossierBatch(ctx, owner, t.ID, batch)
	next := got.Task
	if err != nil {
		return result, view, err
	}
	a.cacheTask(next)
	result.Revision, result.Applied = next.DossierRev, 1
	result.Objects = got.Objects
	a.broadcastFleet()
	if ctx.Value(flickerLinkWriteKey{}) == nil && newBindingPairs(before.Binding, g.Binding) {
		if err := a.ensureFlickerLinks(ctx, owner, taskID); err != nil {
			a.log.Warn("flicker link update unavailable", zap.Error(err))
		} else if fresh, loadErr := a.loadCodenameTask(ctx, owner, taskID); loadErr == nil {
			if updated, parseErr := governanceOf(fresh); parseErr == nil {
				view.Governance = updated
				result.Revision = fresh.DossierRev
			}
		}
	}
	return result, view, nil
}

func bindingNeedsConfirm(err error) bool {
	var confirm needsConfirmError
	return errors.As(err, &confirm)
}

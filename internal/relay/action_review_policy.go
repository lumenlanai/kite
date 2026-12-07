package relay

import (
	"context"
	"encoding/json"
	"time"
)

func validReviewMode(mode string) bool {
	return mode == "host_first" || mode == "direct" || mode == "host_final"
}

// The user chooses the audience policy; a host cannot silently weaken it.
func (a *App) changeActionReviewPolicy(ctx context.Context, owner string, actor dossierActor, taskID string, expected uint64, policy actionReviewPolicy) (dossierUpdateResult, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return dossierUpdateResult{}, err
	}
	out := dossierUpdateResult{Revision: t.DossierRev, Codename: t.Codename}
	if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
		return out, err
	}
	if !validReviewMode(policy.ReviewMode) {
		return out, errInvalidArguments
	}
	g, err := governanceOf(t)
	if err != nil {
		return out, err
	}
	if g.Policy == policy {
		return out, nil
	}
	if actor.Kind != dossierActorUser && !actor.Confirmed {
		return out, needsConfirmError{Reasons: []string{"review_policy_requires_decision"}}
	}
	g.Policy = policy
	raw, err := json.Marshal(g)
	if err != nil {
		return out, err
	}
	encoded := string(raw)
	guard := TaskGuard{Writable: true}
	if actor.Kind == dossierActorSession && t.State != actionStateDraft {
		guard.Host = actor.ID
	}
	got, err := a.commitDossierBatch(ctx, owner, t.ID, dossierBatch{AllowFinalized: actor.Confirmed || actor.Kind == dossierActorUser, Expected: &expected, Patch: DossierMetaPatch{GovernanceJSON: &encoded}, Guard: guard, Writer: actor.writer(), Now: time.Now()})
	next := got.Task
	if err != nil {
		return out, err
	}
	a.cacheTask(next)
	out.Revision, out.Applied = next.DossierRev, 1
	out.Objects = got.Objects
	a.broadcastFleet()
	return out, nil
}

func (a *App) updateDossierSpecialOp(ctx context.Context, owner string, actor dossierActor, taskID string, expectedRev uint64, ops []dossierOp) (dossierUpdateResult, bool, error) {
	for _, op := range ops {
		switch op.Op {
		case "set_policy":
			if len(ops) != 1 || op.Policy == nil {
				return dossierUpdateResult{}, true, errInvalidArguments
			}
			out, err := a.changeActionReviewPolicy(ctx, owner, actor, taskID, expectedRev, *op.Policy)
			return out, true, err
		case "set_criteria_refs":
			if len(ops) != 1 || op.CriterionRefs == nil {
				return dossierUpdateResult{}, true, errInvalidArguments
			}
			out, _, err := a.setActionCriterionRefs(ctx, owner, actor, taskID, expectedRev, op.CriterionRefs)
			return out, true, err
		case "set_binding":
			if len(ops) != 1 || op.Binding == nil {
				return dossierUpdateResult{}, true, errInvalidArguments
			}
			out, _, err := a.changeActionBindingWithCriteria(ctx, owner, actor, taskID, expectedRev, *op.Binding, op.IncludeAllCriteria)
			return out, true, err
		}
	}
	return dossierUpdateResult{}, false, nil
}

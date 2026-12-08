package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

type criterionRefsArgs struct {
	dossierTarget
	ExpectedRevision  *uint64  `json:"expectedRevision,omitempty"`
	Include           []string `json:"include,omitempty"`
	ProjectID         string   `json:"projectId,omitempty"`
	MilestoneID       string   `json:"milestoneId,omitempty"`
	Codes             []string `json:"codes,omitempty"`
	Code              string   `json:"code,omitempty"`
	All               bool     `json:"all,omitempty"`
	ConfirmationToken string   `json:"confirmationToken,omitempty"`
}

func (a *App) changeCriterionRefsTool(ctx context.Context, c agentCredential, tool string, raw json.RawMessage) (any, error) {
	var p criterionRefsArgs
	if jsonx.DecodeStrictMax(raw, &p, dossierArgMaxBytes) != nil {
		return nil, errInvalidArguments
	}
	apply := func(p criterionRefsArgs, actor dossierActor) (any, error) {
		t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
			return nil, err
		}
		problems := []argcheck.Problem{}
		if p.ProjectID == "" {
			problems = append(problems, argcheck.Problem{Path: "projectId", Issue: "missing", Expected: "project id from list_action_projects"})
		}
		if p.MilestoneID == "" {
			problems = append(problems, argcheck.Problem{Path: "milestoneId", Issue: "missing", Expected: "milestone id from get_project"})
		}
		if tool == sessiontools.RemoveActionCriterionRef {
			if p.Code == "" {
				problems = append(problems, argcheck.Problem{Path: "code", Issue: "missing", Expected: "criterion code from get_action_resume_pack"})
			}
			if p.All || len(p.Codes) > 0 {
				problems = append(problems, argcheck.Problem{Path: "all", Issue: "unexpected", Expected: "remove_action_criterion_ref removes one code; use include paths for reads"})
			}
		} else {
			if p.ExpectedRevision == nil {
				problems = append(problems, argcheck.Problem{Path: "expectedRevision", Issue: "missing", Expected: "latest dossierRevision from find_action or get_action_resume_pack"})
			}
			if p.Code != "" {
				problems = append(problems, argcheck.Problem{Path: "code", Issue: "unexpected", Expected: "use codes for add_action_criteria_refs"})
			}
			if p.All && len(p.Codes) > 0 {
				problems = append(problems, argcheck.Problem{Path: "codes", Issue: "mutually_exclusive", Expected: "either codes or all=true, not both"})
			}
			if !p.All && len(p.Codes) == 0 {
				problems = append(problems, argcheck.Problem{Path: "codes", Issue: "missing", Expected: "non-empty array of criterion codes, or all=true"})
			}
		}
		if len(problems) > 0 {
			return nil, dossierArgError(tool, problems...)
		}

		g, err := governanceOf(t)
		if err != nil {
			return nil, err
		}
		before := g.CriterionRefs
		refs := slices.Clone(g.CriterionRefs)
		if tool == sessiontools.RemoveActionCriterionRef {
			ref := ActionCriterionRef{ProjectID: p.ProjectID, MilestoneID: p.MilestoneID, Code: p.Code}
			at := slices.Index(refs, ref)
			if at < 0 {
				return criterionRefsReceipt(t.ID, t.DossierRev, before, before, nil), nil
			}
			refs = slices.Delete(refs, at, at+1)
		} else {
			project, ok := g.Binding.project(p.ProjectID)
			if !ok || !slices.Contains(project.MilestoneIDs, p.MilestoneID) {
				return nil, scopeCoverageReceipt(t, g.Binding, ActionCriterionRef{ProjectID: p.ProjectID, MilestoneID: p.MilestoneID}, "robin_criterion", "milestoneId")
			}
			codes := p.Codes
			if p.All {
				ms, err := a.bindingProjection(ctx, t, ActionBinding{Projects: []ActionProjectBinding{project}})
				if err != nil {
					return nil, err
				}
				for _, m := range ms {
					if m.ID == p.MilestoneID {
						for _, v := range m.Criteria {
							codes = append(codes, v.Code)
						}
					}
				}
			}
			for _, code := range codes {
				if code == "*" {
					return nil, dossierArgError(tool, argcheck.Problem{Path: "codes", Issue: "not_allowed", Expected: "a concrete criterion code; use all=true for the whole milestone"})
				}
				refs = appendCriterionRef(refs, ActionCriterionRef{ProjectID: p.ProjectID, MilestoneID: p.MilestoneID, Code: code})
			}
		}
		if refs == nil {
			refs = []ActionCriterionRef{}
		}
		expected := t.DossierRev
		if p.ExpectedRevision != nil {
			expected = *p.ExpectedRevision
		}
		var result dossierUpdateResult
		var view actionBindingView
		if tool == sessiontools.RemoveActionCriterionRef {
			result, view, err = a.removeActionCriterionRef(ctx, c.Owner, actor, t.ID, p.ExpectedRevision, ActionCriterionRef{ProjectID: p.ProjectID, MilestoneID: p.MilestoneID, Code: p.Code})
		} else {
			result, view, err = a.setActionCriterionRefs(ctx, c.Owner, actor, t.ID, expected, refs)
		}
		if bindingNeedsConfirm(err) {
			original, _ := json.Marshal(p)
			return a.dossierPreview(ctx, c, tool, actionDossierPreview{TaskID: t.ID, Args: original}, map[string]any{"criterionRefs": refs, "reason": "scope_change_requires_decision"})
		}
		if err != nil {
			return nil, err
		}
		out := criterionRefsReceipt(t.ID, result.Revision, before, view.Governance.CriterionRefs, result.Objects)
		if len(result.Warnings) > 0 {
			out["warnings"] = result.Warnings
		}
		if includeRequested(p.Include, "criteria") {
			out["criteria"] = view.Criteria
		}
		if includeRequested(p.Include, "criterionRefs") {
			out["criterionRefs"] = view.Governance.CriterionRefs
		}
		return out, nil
	}
	if p.ConfirmationToken != "" {
		if p.ActionID != "" || p.Codename != "" || p.ExpectedRevision != nil || len(p.Include) > 0 || p.ProjectID != "" || p.MilestoneID != "" || len(p.Codes) > 0 || p.Code != "" || p.All {
			return nil, errConfirmTokenOnly
		}
		return a.dossierConfirm(ctx, c, tool, p.ConfirmationToken, func(_ string, spec actionDossierPreview, actor dossierActor) (any, error) {
			var original criterionRefsArgs
			if json.Unmarshal(spec.Args, &original) != nil {
				return nil, errors.New("invalid_confirmation")
			}
			return apply(original, actor)
		})
	}
	return apply(p, a.dossierActorOf(c))
}

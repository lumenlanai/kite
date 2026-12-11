package relay

import (
	"context"
	"encoding/json"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) callProjectPlanTool(ctx context.Context, owner, method string, raw json.RawMessage) (any, error) {
	var input struct {
		projectPlanInput
		After   string `json:"after"`
		Version int    `json:"version"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return nil, errInvalidArguments
	}
	switch method {
	case sessiontools.GetObjectStorage:
		return a.objectStorageView(ctx, owner)
	case sessiontools.ListProjectPlans:
		plans, next, err := a.projectPlans().ListPlans(ctx, owner, input.Project, input.After, input.Limit)
		if err != nil {
			return nil, err
		}
		views := make([]wire.PlanSummaryView, 0, len(plans))
		for _, plan := range plans {
			views = append(views, a.planSummaryView(owner, plan))
		}
		return map[string]any{"plans": views, "next": next}, nil
	case sessiontools.ReadProjectPlan:
		doc, err := a.projectPlans().ReadPlan(ctx, owner, input.PlanID, input.Version)
		if err != nil {
			return nil, err
		}
		out := groupTextWindow(doc.Markdown, input.Offset, input.Limit)
		out["plan"] = a.planSummaryView(owner, doc.PlanSummary)
		out["planId"], out["version"] = doc.PlanID, doc.Version
		return out, nil
	case sessiontools.SaveProjectPlan:
		receipt, err := a.projectPlans().SavePlan(ctx, owner, input.write())
		if err != nil {
			return nil, err
		}
		return map[string]any{"planId": receipt.PlanID, "version": receipt.Version, "created": receipt.Created, "link": projectPlanLink(receipt)}, nil
	default:
		return nil, errInvalidArguments
	}
}

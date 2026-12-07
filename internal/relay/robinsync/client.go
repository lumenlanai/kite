package robinsync

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/ext"
)

func Deliver(ctx context.Context, source interface {
	ext.ProjectMaterials
	ext.ProjectUpdates
}, j Job) error {
	if j.Operation == "evidence" && j.Code == "" {
		return failure("acceptance_mapping_required")
	}
	scopes := j.MilestoneScope
	if j.MilestoneID != "" {
		scopes = []string{j.MilestoneID}
	}
	if len(scopes) == 0 || len(scopes) > 30 {
		return failure("milestone_scope_required")
	}
	var version int
	var status string
	for _, milestone := range scopes {
		if milestone == "" {
			return failure("milestone_scope_required")
		}
		for offset := 0; offset < 10000; offset += 200 {
			items, err := source.PlanItemRevisions(ctx, j.Owner, "action_sync", j.ProjectID, milestone, offset, 200)
			if err != nil {
				return classifyFailure(err)
			}
			for _, item := range items {
				if item.ID == j.PlanItemID {
					version = item.Version
					status = item.Status
					break
				}
			}
			if version > 0 || len(items) < 200 {
				break
			}
		}

		if version > 0 {
			break
		}
	}
	if version <= 0 {
		return failure("plan_item_unavailable")
	}
	if j.Operation == "start" && status == "done" {
		return failure("plan_item_not_startable")
	}
	receipt, err := source.ApplyPlanUpdate(ctx, j.Owner, "action_sync", ext.PlanUpdate{
		ProjectID: j.ProjectID, PlanItemID: j.PlanItemID, ExpectedVersion: version,
		Operation: j.Operation, Code: j.Code, EvidenceRef: j.EvidenceRef,
	})
	if err != nil {
		return classifyFailure(err)
	}
	if receipt.ID != j.PlanItemID || (receipt.Status != "in_progress" && receipt.Status != "done") {
		return failure("invalid_robin_receipt")
	}
	return nil
}

type failure string

func (f failure) Error() string    { return string(f) }
func (f failure) SyncCode() string { return string(f) }
func classifyFailure(err error) error {
	var service *ext.ProjectToolFailure
	if errors.As(err, &service) {
		return failure("robin_" + service.Code)
	}
	if errors.Is(err, ext.ErrProjectNotConnected) {
		return failure("robin_not_connected")
	}
	if errors.Is(err, ext.ErrProjectDenied) {
		return failure("robin_denied")
	}
	return failure("robin_unavailable")
}

func (f failure) Permanent() bool {
	switch f {
	case "acceptance_mapping_required", "milestone_scope_required", "plan_item_not_startable",
		"robin_invalid_params", "robin_not_found", "robin_evidence_required":
		return true
	default:
		return false
	}
}

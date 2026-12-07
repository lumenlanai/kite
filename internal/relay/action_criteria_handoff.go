package relay

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
)

// This is destination metadata, not another copy of the criterion state.
type CriterionHandoff struct {
	ProjectID   string `json:"projectId,omitempty"`
	MilestoneID string `json:"milestoneId,omitempty"`
	ActionID    string `json:"actionId,omitempty"`
	Reason      string `json:"reason"`
}

func validCriterionHandoff(h *CriterionHandoff) bool {
	if h == nil || strings.TrimSpace(h.Reason) == "" || utf8.RuneCountInString(h.Reason) > 1000 {
		return false
	}
	milestone := h.ProjectID != "" && h.MilestoneID != "" && h.ActionID == ""
	action := h.ActionID != "" && h.ProjectID == "" && h.MilestoneID == ""
	return (milestone || action) && len(h.ProjectID) <= 160 && len(h.MilestoneID) <= 160 && len(h.ActionID) <= 64
}
func (a *App) validateCriterionHandoff(ctx context.Context, owner, taskID string, h *CriterionHandoff) error {
	if !validCriterionHandoff(h) {
		return errors.New("criterion_handoff_invalid")
	}
	if err := scanDossierText(h.ProjectID, h.MilestoneID, h.ActionID, h.Reason); err != nil {
		return err
	}
	if h.ActionID != "" {
		if h.ActionID == taskID {
			return errors.New("criterion_handoff_invalid")
		}
		task, err := a.loadCodenameTask(ctx, owner, h.ActionID)
		if err != nil {
			return err
		}
		if task.EndedAt != nil {
			return errors.New("criterion_handoff_invalid")
		}
		return nil
	}
	m, err := a.projectsSource().Milestone(ctx, owner, "criterion_handoff", h.ProjectID, h.MilestoneID)
	if err != nil {
		var tf *ext.ProjectToolFailure
		if errors.As(err, &tf) && tf.Code == "not_found" {
			return errors.New("criterion_handoff_target_invalid")
		}
		return bindingReadError{cause: err}
	}
	if m.Status == "planned" || m.Status == "active" {
		return nil
	}
	return errors.New("criterion_handoff_target_invalid")
}

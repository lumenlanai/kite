package relay

import (
	"context"
	"encoding/json"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
)

// unclosedActionCriterion 是一条没闭合的条件。State / Progress / Version 只有自有条件才有（网页据此显示进度、带版本去标达成）。
// Actions 是此刻能对它做的就地处理（码），网页按它出按钮，不自己推导。
type unclosedActionCriterion struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Title       string   `json:"title,omitempty"`
	ProjectID   string   `json:"projectId,omitempty"`
	MilestoneID string   `json:"milestoneId,omitempty"`
	Code        string   `json:"code,omitempty"`
	State       string   `json:"state,omitempty"`
	Progress    *int     `json:"progress,omitempty"`
	Version     int      `json:"version,omitempty"`
	Reason      string   `json:"reason"`
	Actions     []string `json:"actions"`
}

// 未闭合原因（unclosedActionCriterion.Reason）与就地处理（Actions）。码给网页和 MCP 共用，文案在前端。
const (
	criterionReasonUnmet             = "criterion_unmet"
	criterionReasonEvidenceRequired  = "criterion_evidence_required"
	criterionReasonHandoffRequired   = "criterion_handoff_required"
	criterionReasonUnclosed          = "criterion_unclosed"
	criterionReasonRefMissing        = "criterion_ref_missing"
	criterionReasonSourceUnavailable = "criterion_source_unavailable"

	criterionActionMarkMet    = "mark_met"
	criterionActionDrop       = "drop"
	criterionActionHandoff    = "handoff"
	criterionActionViewSource = "view_source"
	criterionActionRemoveRef  = "remove_ref"
	criterionActionRecheck    = "recheck"
)

type actionCriteriaClosure struct {
	BindingView *actionBindingView        `json:"-"`
	Snapshot    *actionCriteriaSnapshot   `json:"-"`
	CanEnd      bool                      `json:"-"`
	Unclosed    []unclosedActionCriterion `json:"-"`
}

func referenceCriterionClosed(c actionCriterionProjection) bool {
	if c.Status == "missing" {
		return false
	}
	evidence := strings.TrimSpace(c.EvidenceRef) != ""
	for _, s := range c.EvidenceRefs {
		if strings.TrimSpace(s) != "" {
			evidence = true
		}
	}
	if c.Met && evidence {
		return true
	}
	var h struct{ ToMilestoneID, Reason, EvidenceRef string }
	if json.Unmarshal(c.Handoff, &h) != nil {
		return false
	}
	return strings.TrimSpace(h.ToMilestoneID) != "" && strings.TrimSpace(h.Reason) != "" && strings.TrimSpace(h.EvidenceRef) != ""
}

// localCriterionClosed：自有条件是否已闭合。已达成要有依据，或是用户本人确认的；已放弃必须是用户本人放弃的；
// 已转交要目的地和原因齐全。记号不全就不算——状态单独一个字不足以证明是谁点的头。
func localCriterionClosed(c ActionCriterion) (closed bool, reason string) {
	switch c.State {
	case criterionMet:
		if len(c.Evidence) > 0 || (c.Closure != nil && c.Closure.Kind == closureAttested && c.Closure.By == decisionByUser) {
			return true, ""
		}
		return false, criterionReasonEvidenceRequired
	case criterionDropped:
		if c.Closure != nil && c.Closure.Kind == closureDropped && c.Closure.By == decisionByUser {
			return true, ""
		}
		return false, criterionReasonUnmet
	case criterionHandoff:
		if validCriterionHandoff(c.Handoff) {
			return true, ""
		}
		return false, criterionReasonHandoffRequired
	}
	return false, criterionReasonUnmet
}

func localCriterionActions(reason string) []string {
	switch reason {
	case criterionReasonHandoffRequired:
		return []string{criterionActionHandoff, criterionActionDrop}
	case criterionReasonEvidenceRequired:
		return []string{criterionActionMarkMet, criterionActionDrop}
	}
	return []string{criterionActionMarkMet, criterionActionDrop, criterionActionHandoff}
}

func (a *App) checkActionCriteriaClosure(ctx context.Context, t AgentTask) (actionCriteriaClosure, error) {
	out := actionCriteriaClosure{CanEnd: true, Unclosed: []unclosedActionCriterion{}}
	if !t.hasCodename() {
		return out, nil
	}
	local, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
	if err != nil {
		return out, err
	}
	out.Snapshot = &actionCriteriaSnapshot{GovernanceJSON: t.GovernanceJSON, CriteriaHash: digest.JSON(local)}
	for _, c := range local {
		closed, reason := localCriterionClosed(c)
		if closed {
			continue
		}
		out.Unclosed = append(out.Unclosed, unclosedActionCriterion{ID: c.ID, Kind: "local", Title: c.Title, State: c.State, Progress: c.Progress, Version: c.Version, Reason: reason, Actions: localCriterionActions(reason)})
	}
	g, err := governanceOf(t)
	if err != nil {
		return out, err
	}
	if len(g.CriterionRefs) > 0 {
		view, err := a.projectActionBindingWithBudget(ctx, t, actionEndBindingReadBudget)
		if err != nil {
			return out, err
		}
		out.BindingView = &view
		if view.CriteriaStatus != "available" {
			// 原始错误只进日志：界面和 MCP 只看固定码，不会漏出「context deadline exceeded」这类话。
			a.log.Warn("relay: 结束行动时读不到项目管理应用判据", zap.String("task", t.ID), zap.String("error", view.CriteriaError))
			for _, r := range g.CriterionRefs {
				out.Unclosed = append(out.Unclosed, unclosedActionCriterion{ID: r.ID(), Kind: "robin", ProjectID: r.ProjectID, MilestoneID: r.MilestoneID, Code: r.Code, Reason: criterionReasonSourceUnavailable, Actions: []string{criterionActionRecheck}})
			}
		} else {
			for _, c := range view.Criteria {
				if !referenceCriterionClosed(c) {
					reason := criterionReasonUnclosed
					if c.Status == "missing" {
						reason = criterionReasonRefMissing
					}
					actions := []string{criterionActionViewSource, criterionActionRemoveRef}
					if reason == criterionReasonRefMissing {
						actions = []string{criterionActionRemoveRef}
					}
					out.Unclosed = append(out.Unclosed, unclosedActionCriterion{ID: c.ID, Kind: "robin", Title: c.Text, ProjectID: c.ProjectID, MilestoneID: c.MilestoneID, Code: c.Code, Reason: reason, Actions: actions})
				}
			}
		}
	}
	out.CanEnd = len(out.Unclosed) == 0
	return out, nil
}

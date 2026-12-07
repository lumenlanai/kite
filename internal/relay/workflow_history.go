package relay

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// Historical workflow read/cancel compatibility. No automatic progression remains.
const (
	WorkflowReplyApprove  = "approve"
	WorkflowReplyRevise   = "revise"
	WorkflowReplyContinue = "continue"
	WorkflowReplyAbort    = "abort"
)

var (
	errWorkflowNotWaiting  = errors.New("workflow is not waiting for the user")
	errWorkflowBadReply    = errors.New("reply does not fit what the workflow is waiting for")
	errWorkflowTerminal    = errors.New("workflow already finished")
	errWorkflowNoteMissing = errors.New("a note is required")
	// errWorkflowDecisionStale：答复针对的那一次等待已经过去。
	errWorkflowDecisionStale = errors.New("the reply targets a wait that is no longer current")
)

func workflowReplyActions(kind string) []string {
	if kind == WorkflowWaitApprovePlan {
		return []string{WorkflowReplyApprove, WorkflowReplyRevise, WorkflowReplyAbort}
	}
	return []string{WorkflowReplyContinue, WorkflowReplyAbort}
}

func workflowReplyNeedsNote(kind, action string) bool {
	switch action {
	case WorkflowReplyRevise:
		return kind == WorkflowWaitApprovePlan
	case WorkflowReplyContinue:
		return kind == WorkflowWaitAskUser || kind == WorkflowWaitPlanBlocked
	}
	return false
}

func (a *App) afterWorkflowUpdate(after WorkflowRun) {
	if a.hub != nil && after.Owner != "" {
		if frame, err := wire.NewFrame(wire.TypeWorkflowUpdated, wire.WorkflowUpdated{
			RunID: after.ID, Status: after.Status, Version: after.Version,
		}); err == nil {
			owner := after.Owner
			a.hub.BroadcastFiltered(frame, func(actor string) bool { return actor == owner })
		}
	}
	if workflowStatusWaiting(after.Status) && after.Pending != nil {
		// 红点的权威值随这一刻一起推下去：网页那边的乐观 +1 立刻被纠正成真数。
		pushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		a.pushActionAttention(pushCtx, after.Owner)
		cancel()
		a.emitAttention(attentionEmission{
			accountID: after.Owner, kind: AttentionDecision,
			notifType:       notify.TypeActionDecisionRequested,
			eventID:         workflowAttentionEventID(after.ID, *after.Pending),
			actionProjectID: after.ID, actionTitle: after.Title,
		})
	}
}

func workflowAttentionEventID(runID string, pending WorkflowPending) string {
	return "wf:" + runID + ":" + pending.Kind + ":" + strconv.FormatInt(pending.Since.UnixMilli(), 10)
}

func (a *App) saveWorkflow(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	run.UpdatedAt = time.Now().UTC()
	saved, err := a.workflows.UpdateRun(ctx, run)
	if err == nil {
		a.afterWorkflowUpdate(saved)
	}
	return saved, err
}

func applyRetiredWorkflowReply(run WorkflowRun, action string) (WorkflowRun, error) {
	if workflowStatusTerminal(run.Status) {
		return run, errWorkflowTerminal
	}
	if action != WorkflowReplyAbort {
		return run, errWorkflowTerminal
	}
	now := time.Now().UTC()
	run.Status = WorkflowStatusCancelled
	run.ErrorCode = WorkflowFailAbortedByUser
	run.Pending = nil
	run.FinishedAt = &now
	return run, nil
}

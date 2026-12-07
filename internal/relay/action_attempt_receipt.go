package relay

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

const (
	ActionAttemptRunning   = "running"
	ActionAttemptSucceeded = "succeeded"
	ActionAttemptFailed    = "failed"
	ActionAttemptTimedOut  = "timed_out"
	ActionAttemptStopped   = "stopped"
)

// ActionAttemptReceipt 是一次真实执行尝试的持久回执。它不保存 prompt、原始输出或原始错误；
// 只保存用户判断“有没有真的开始、落到谁、最后发生了什么”所需的稳定事实。
type ActionAttemptReceipt = ext.ActionAttemptReceipt

type ActionAttemptReceiptRepo interface {
	PutActionAttemptReceipt(context.Context, ActionAttemptReceipt) (ActionAttemptReceipt, error)
	ListActionAttemptReceipts(
		ctx context.Context,
		owner, projectID string,
		limit int,
	) ([]ActionAttemptReceipt, error)
}

func normalizeActionAttemptReceipt(receipt *ActionAttemptReceipt) bool {
	receipt.Owner = strings.TrimSpace(receipt.Owner)
	receipt.ProjectID = strings.TrimSpace(receipt.ProjectID)
	receipt.WorkOrderID = strings.TrimSpace(receipt.WorkOrderID)
	receipt.Kind = strings.TrimSpace(receipt.Kind)
	receipt.ActualMachine = strings.TrimSpace(receipt.ActualMachine)
	receipt.ActualAgent = strings.TrimSpace(receipt.ActualAgent)
	receipt.ExecutionID = strings.TrimSpace(receipt.ExecutionID)
	receipt.FailureCode = strings.TrimSpace(receipt.FailureCode)
	if !ids.ValidOpaqueID(receipt.Owner, 191) ||
		!ids.ValidOpaqueID(receipt.ProjectID, 64) ||
		!ids.ValidOpaqueID(receipt.WorkOrderID, 64) ||
		receipt.Attempt == 0 ||
		!ids.ValidOpaqueID(receipt.ExecutionID, 191) ||
		!ids.ValidOpaqueID(receipt.ActualMachine, 256) ||
		!ids.ValidOpaqueID(receipt.ActualAgent, 128) ||
		!validActionText(receipt.FailureCode, 64, false) ||
		receipt.StartedAt.IsZero() || receipt.Deadline.IsZero() || receipt.Deadline.Before(receipt.StartedAt) {
		return false
	}
	if receipt.Kind != HeadlessKindWorker {
		return false
	}
	switch receipt.Result {
	case ActionAttemptRunning:
		if !receipt.FinishedAt.IsZero() || receipt.FailureCode != "" || receipt.ReportReceived {
			return false
		}
	case ActionAttemptSucceeded:
		if receipt.FinishedAt.IsZero() || receipt.FailureCode != "" || !receipt.ReportReceived {
			return false
		}
	case ActionAttemptTimedOut:
		// 跑满预算被收割的那一次，被收割前最后一条消息可能已经收成了报告：
		// 回执如实记两件事——超时了、报告收到了。别的失败形态仍不可能带着报告。
		if receipt.FinishedAt.IsZero() || receipt.FailureCode == "" {
			return false
		}
	case ActionAttemptFailed, ActionAttemptStopped:
		if receipt.FinishedAt.IsZero() || receipt.FailureCode == "" || receipt.ReportReceived {
			return false
		}
	default:
		return false
	}
	receipt.StartedAt = receipt.StartedAt.UTC()
	receipt.Deadline = receipt.Deadline.UTC()
	if !receipt.FinishedAt.IsZero() {
		receipt.FinishedAt = receipt.FinishedAt.UTC()
	}
	return true
}

func actionAttemptReceiptIndex(owner, workOrderID string, attempt uint32) string {
	return owner + "\x00" + workOrderID + "\x00" + uint32String(attempt)
}

func (r *memActionRuntimeRepo) PutActionAttemptReceipt(
	_ context.Context,
	receipt ActionAttemptReceipt,
) (ActionAttemptReceipt, error) {
	if !normalizeActionAttemptReceipt(&receipt) {
		return ActionAttemptReceipt{}, errActionRuntimeInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := actionAttemptReceiptIndex(receipt.Owner, receipt.WorkOrderID, receipt.Attempt)
	if existing, found := r.attemptReceipts[key]; found {
		receipt.CreatedAt = existing.CreatedAt
		if existing.Result != ActionAttemptRunning && receipt.Result != existing.Result {
			return ActionAttemptReceipt{}, errActionRuntimeConflict
		}
	}
	now := time.Now().UTC()
	if receipt.CreatedAt.IsZero() {
		receipt.CreatedAt = now
	}
	receipt.UpdatedAt = now
	r.attemptReceipts[key] = receipt
	return receipt, nil
}

func (r *memActionRuntimeRepo) ListActionAttemptReceipts(
	_ context.Context,
	owner, projectID string,
	limit int,
) ([]ActionAttemptReceipt, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ActionAttemptReceipt, 0)
	for _, receipt := range r.attemptReceipts {
		if receipt.Owner == owner && receipt.ProjectID == projectID {
			out = append(out, receipt)
		}
	}
	sortActionAttemptReceipts(out)
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func sortActionAttemptReceipts(receipts []ActionAttemptReceipt) {
	sort.Slice(receipts, func(i, j int) bool {
		if receipts[i].StartedAt.Equal(receipts[j].StartedAt) {
			if receipts[i].WorkOrderID == receipts[j].WorkOrderID {
				return receipts[i].Attempt < receipts[j].Attempt
			}
			return receipts[i].WorkOrderID < receipts[j].WorkOrderID
		}
		return receipts[i].StartedAt.Before(receipts[j].StartedAt)
	})
}

package relay

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
)

// Internal authorized task instructions are not answers to a native question.
// Retain them on the existing request until the main is outside that question.
func (a *App) sendTaskMainPrompt(ctx context.Context, owner string, main Session, text, key string) (string, error) {
	if _, waiting := a.currentSessionQuestions(main.ID); waiting || main.Vendor == "codex" && main.Blocked {
		return "pending_questions", nil
	}
	_, err := a.sendSessionToolInput(ctx, owner, main, sessionToolArgs{SessionID: main.ID, Text: text, Submit: true, Key: key})
	if err != nil && err.Error() == "question_changed" {
		return "pending_questions", nil
	}
	if err != nil {
		return "", err
	}
	return "delivered", nil
}

func (a *App) dispatchPendingTaskPrompts(ctx context.Context) {
	a.taskPromptMu.Lock()
	defer a.taskPromptMu.Unlock()
	// deliver 返回 (已送出, 该丢掉这张请求, 送不出去的原因)。原因非空表示一次不可重试的投递失败：
	// 请求都丢掉；收尾请求另外记下原因，预览据此如实说「主对话没收到」，而不是让它无声消失。
	deliver := func(owner, mainID, taskID, text, key string, expires time.Time) (bool, bool, string) {
		if text == "" {
			return false, false, ""
		}
		if !time.Now().Before(expires) {
			return false, true, ""
		}
		main, ok := a.sessions.Get(mainID)
		if !ok || !main.Running || main.TaskID != taskID {
			return false, true, ""
		}
		task, found, err := a.tasks.GetTask(ctx, taskID)
		if err != nil {
			a.log.Warn("task prompt lookup pending", zap.String("request", key), zap.Error(err))
			return false, false, ""
		}
		if !found || task.Owner != owner || task.MainSessionID != mainID || task.EndedAt != nil {
			return false, true, ""
		}
		status, err := a.sendTaskMainPrompt(ctx, owner, main, text, key)
		if err != nil {
			drop := !taskPromptMayRetry(err)
			a.log.Warn("task prompt delivery failed", zap.String("request", key), zap.String("session", mainID), zap.Bool("dropped", drop), zap.Error(err))
			if drop {
				return false, true, taskPromptFailureReason(err)
			}
			return false, false, ""
		}
		return status == "delivered", false, ""
	}
	requests, err := a.handoffRequests.list(ctx, "", "")
	if err != nil {
		a.log.Error("handoff prompt lookup failed", zap.Error(err))
	}
	for _, req := range requests {
		sent, drop, _ := deliver(req.Owner, req.Main, req.Spec.TaskID, req.Prompt, req.ID, req.ExpiresAt)
		if drop {
			err = a.handoffRequests.remove(ctx, req.ID)
		} else if sent {
			err = a.handoffRequests.setPrompt(ctx, req.ID, req.Owner, "")
		}
		if err != nil {
			a.log.Error("handoff prompt persistence failed", zap.Error(err))
		}
	}
	a.taskEndRequests.Range(func(k, v any) bool {
		req := v.(taskEndRequest)
		sent, drop, failed := deliver(req.Owner, req.Main, req.Spec.TaskID, req.Prompt, req.ID, req.ExpiresAt)
		if drop {
			a.taskEndRequests.Delete(k) // 作废的请求不留（不能再被取用）；失败原因另记一条带时限的标记，预览据此如实说
			if failed != "" {
				a.taskEndFailures.Store(req.Spec.TaskID, taskEndFailure{Owner: req.Owner, Reason: failed, ExpiresAt: time.Now().Add(taskEndRequestTTL)})
			}
		} else if sent {
			req.Prompt = ""
			if _, ok := a.taskEndRequests.Load(k); ok {
				a.taskEndRequests.Store(k, req)
			}
		}
		return true
	})
}

// Only known failures before the first enqueue are safe to retry. Persistent
// refusals and a possibly accepted paste must never be replayed automatically.
func taskPromptMayRetry(err error) bool {
	var partial *sessionInputPartialError
	if errors.As(err, &partial) {
		return false
	}
	switch err.Error() {
	case "machine_offline", "persistence_unavailable":
		return true
	default:
		return false
	}
}

// taskPromptFailureReason 把不可重试的投递错误说成预览里的原因码（与结束预览的「主对话够不够得着」同一套词）。
func taskPromptFailureReason(err error) string {
	switch err.Error() {
	case "delivery_unsupported":
		return "main_update_required"
	case "machine_offline":
		return "main_offline"
	}
	return "main_unreachable"
}

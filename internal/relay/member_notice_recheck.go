package relay

import (
	"context"
	"encoding/json"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// member_notice_recheck.go —— 成员提醒送出前的三件事：
//
//  1. 收件人只有一个算法（noticeRecipientOf）：协理路事件按路找，凭据交审按行动此刻的主持，其余跟成员当下的
//     唯一收件方。收集、发送、回执三处都用它——不再出现「收进队列时算一个、发送时又算另一个」。
//  2. 送前复核（memberNoticeStale）：只读此刻的事实，不看历史。交审已经裁定、成员已经结束、停下等人的已经不等了、
//     做完一轮的又开始了新一轮——这些提醒落定为 superseded，不再送。
//  3. 插队判定（memberNoticeInterjects）：交审、停下等人、异常结束、CI 失败这类要紧的事，主持正在一轮里也并进去；
//     其余等主持这一轮做完再送。插队只用已有的「立即发送」（MemberNotice.Join + NativeQueue）。

// noticeRecipientOf 是这一行提醒此刻该交给谁。known=false：成员对话已经不在，且它既不是协理路事件、也不是凭据交审。
func (a *App) noticeRecipientOf(row memberNoticeRow) (recipient string, known bool) {
	if isLaneEvent(row.Event.Kind) {
		return a.laneNoticeRecipient(row), true
	}
	if to, external := a.credentialSubmissionRecipient(row); external {
		return to, true
	}
	child, ok := a.sessions.Get(row.Member)
	if !ok {
		return "", false
	}
	return a.memberEventRecipient(child, row.Event), true
}

func isLaneEvent(kind string) bool {
	return kind == sessiontools.EventLanePushed || kind == sessiontools.EventLaneCI
}

// laneNoticeRecipient 按事件所属的路找收件人（与落库时 emitLaneGitEvent 同一个 laneEventRecipient）：
// 不依赖成员对话是否还在——成员交付后对话被收起，推送与 CI 结论仍要送给该收的人。
func (a *App) laneNoticeRecipient(row memberNoticeRow) string {
	detail := eventDetail(row.Event)
	taskID, _ := detail["taskId"].(string)
	laneKey, _ := detail["laneKey"].(string)
	t, ok := a.taskOf(taskID)
	if !ok || t.Owner != row.Owner || t.DeletedAt != nil || a.dossier == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lane, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, laneKey)
	if err != nil {
		return row.Recipient // 一时读不到路：不改投，下一遍再算
	}
	if !found {
		return ""
	}
	return a.laneEventRecipient(t, lane)
}

// noticeTaskOf 是这一行提醒所属的代号行动（成员对话已收起的协理路事件按事件里的 taskId 找）。
func (a *App) noticeTaskOf(row memberNoticeRow, child Session, haveChild bool) (AgentTask, bool) {
	if haveChild && child.TaskID != "" {
		return a.codenameTaskOfSession(child)
	}
	taskID, _ := eventDetail(row.Event)["taskId"].(string)
	return a.codenameTaskOfSession(Session{TaskID: taskID})
}

// memberNoticeStale 回答这条提醒此刻还成不成立；不成立时给出原因码（写进日志），成立返回 ""。
func (a *App) memberNoticeStale(ctx context.Context, row memberNoticeRow, child Session, haveChild bool) string {
	kind := row.Event.Kind
	if isLaneEvent(kind) || kind == sessiontools.EventActionUserUpdate {
		return ""
	}
	detail := eventDetail(row.Event)
	str := func(key string) string { v, _ := detail[key].(string); return v }
	submission := kind == sessiontools.EventSubmissionRequested ||
		(kind == sessiontools.EventMemberWaitingHost && str("subject") == "submission")
	if submission {
		if !a.submissionStillPending(ctx, row, str("taskId"), str("submissionId")) {
			return "submission_settled"
		}
		if str("sourceKind") == "credential" {
			return ""
		}
	}
	if !haveChild || kind == sessiontools.EventSessionEnded {
		return ""
	}
	if child.EndedAt != nil || child.Phase == wire.PhaseEnded {
		return "member_ended"
	}
	if submission {
		return ""
	}
	// 只凭事件游标与代际判断「之后变过」，不比时钟（同一毫秒里的先后分不清）。
	switch kind {
	case sessiontools.EventSessionWaiting:
		// 每种等待解除（授权给了、菜单变了、提问答了、又开始输出）都会落一条 session.resumed。
		if !child.PhaseWaiting && !child.Blocked && a.memberEventAfter(ctx, row, sessiontools.EventSessionResumed) {
			return "no_longer_waiting"
		}
	case sessiontools.EventMemberWaitingHost:
		if st := a.lastStatusOf(child.ID); st != nil && st.State != sessiontools.StatusNeedsInput {
			return "no_longer_waiting"
		} else if st == nil {
			// relay 重启后自述不在内存里：按催办落库之后成员有没有别的动静判断，读不到时按仍在等。
			if stopped, err := a.memberStoppedAsking(ctx, row.Owner, child.ID, row.Event.Cursor, ""); err == nil && stopped {
				return "no_longer_waiting"
			}
		}
	case sessiontools.EventSessionIdle, sessiontools.EventSessionBackground, sessiontools.EventSessionStatus:
		if kind == sessiontools.EventSessionStatus && str("source") != turnErrorSource {
			return "" // 自述的状态不按轮作废
		}
		// 这一轮结束之后成员又开始了新的一轮：这条说的是上一轮。事件里记着结束的那一轮的代际。
		if g := str("generation"); g != "" && detail[memberTimerExhaustedExtra] == nil && child.Phase == wire.PhaseTurnRunning && child.PhaseGeneration != "" && child.PhaseGeneration != g {
			return "member_moved_on"
		}
	}
	return ""
}

// memberEventAfter：这条提醒的事件之后，同一成员是否又落了给定种类的事件。读不到时按没有（宁可多送一次）。
func (a *App) memberEventAfter(ctx context.Context, row memberNoticeRow, kinds ...string) bool {
	if row.Event.Cursor == 0 || a.agentEvents == nil {
		return false
	}
	later, err := a.agentEvents.ListSessionEvents(ctx, AgentEventQuery{Owner: row.Owner, SessionIDs: []string{row.Member}, Kinds: kinds, After: row.Event.Cursor, Limit: 1})
	return err == nil && len(later) > 0
}

// submissionStillPending：交审仍在等主持处理。读不到时按仍在等（宁可多送一次，不悄悄吞掉）。
func (a *App) submissionStillPending(ctx context.Context, row memberNoticeRow, taskID, submissionID string) bool {
	if taskID == "" || submissionID == "" || a.dossier == nil {
		return true
	}
	t, ok := a.taskOf(taskID)
	if !ok || t.Owner != row.Owner {
		return true
	}
	record, err := a.actionWorkRecord(ctx, t, "submission", submissionID)
	if err != nil {
		return true
	}
	var sub actionSubmission
	if json.Unmarshal(record.Data, &sub) != nil {
		return true
	}
	return sub.State == "submitted"
}

// memberNoticeInterjects：这条提醒要不要插进主持正在做的这一轮（立即发送）。按事件种类逐个列，不用笼统的层级公式。
func memberNoticeInterjects(ev AgentEvent) bool {
	detail := eventDetail(ev)
	str := func(key string) string { v, _ := detail[key].(string); return v }
	switch ev.Kind {
	case sessiontools.EventSubmissionRequested, sessiontools.EventSessionWaiting, sessiontools.EventMemberWaitingHost:
		return true
	case sessiontools.EventSessionStatus:
		switch str("state") {
		case sessiontools.StatusNeedsInput, sessiontools.StatusNeedsApproval, sessiontools.StatusFailed, sessiontools.StatusBlocked:
			return true
		}
	case sessiontools.EventSessionNotice:
		return str("noticeKind") == sessiontools.NotifyKindBlocked
	case sessiontools.EventSessionStalledByModel:
		class, _ := sessiontools.ClassifyEvent(ev.Kind, detail)
		return class != sessiontools.ClassRoutine
	case sessiontools.EventSessionEnded:
		return str("endedBy") != "dispatcher"
	case sessiontools.EventLaneCI:
		switch str("conclusion") {
		case laneGitCIStateFailure, laneGitCIStateCancelled:
			return true
		}
	}
	return false
}

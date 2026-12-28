package relay

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// HN · 成员出错 / 提问 / 停下时提醒主持。
//
// 三件事：
//  1. 需要主持处理的动静（等回答 / 交审 / 模型出错停下 / 卡住 / 失败 / 受阻）合并成一条只写数量与分类的提醒；
//  2. 主持正忙（它那一轮还没结束）时提醒攒着，不过期、不放弃、不计入重试次数，它那一轮结束立刻补送；
//  3. 每一次送出 / 跳过 / 落定都留一行带原因码的日志。

// hnBusyNoticeMaxAge：主持一直忙着时，提醒最长攒这么久；超过它仍按普通过期处理。
const hnBusyNoticeMaxAge = 6 * time.Hour

// hnItemsMax：每一类最多列几条明细。
const hnItemsMax = 5

// 提醒类别。
const (
	hnCatAsk     = "ask"     // 在等回答（审批 / 选项 / 提问）
	hnCatReview  = "review"  // 交来成果等评审
	hnCatModel   = "model"   // 因模型出错停下
	hnCatStalled = "stalled" // 长时间没有输出
	hnCatFailed  = "failed"  // 自己报告失败
	hnCatBlocked = "blocked" // 自己报告受阻

	hnCatNudgeReview = "nudge_review" // 催办：交上来的成果等了很久还没处理
	hnCatNudgeAsk    = "nudge_ask"    // 催办：等回复等了很久
)

// hnCategory 把一条事件归到提醒类别；返回 "" 表示它不是「要主持处理」的那一类（做完了、已结束这类仍逐条写）。
func hnCategory(kind string, detail map[string]any) string {
	str := func(key string) string { v, _ := detail[key].(string); return v }
	switch kind {
	case sessiontools.EventSessionWaiting:
		return hnCatAsk
	case sessiontools.EventSubmissionRequested:
		return hnCatReview
	case sessiontools.EventMemberWaitingHost:
		// 交审或等输入久了没人接（时点见 sweepMembersWaitingHost）：单独算催办，不能读起来像又交了一次。
		if str("subject") == "submission" {
			return hnCatNudgeReview
		}
		return hnCatNudgeAsk
	case sessiontools.EventSessionStalledByModel:
		return hnCatModel
	case sessiontools.EventSessionStalled:
		return hnCatStalled
	case sessiontools.EventSessionStatus:
		if str("source") == turnErrorSource {
			return "" // 报错停下逐条写，带上原因
		}
		switch str("state") {
		case sessiontools.StatusNeedsInput, sessiontools.StatusNeedsApproval:
			return hnCatAsk
		case sessiontools.StatusFailed:
			return hnCatFailed
		case sessiontools.StatusBlocked:
			return hnCatBlocked
		}
	case sessiontools.EventSessionNotice:
		if str("noticeKind") == sessiontools.NotifyKindBlocked {
			return hnCatBlocked
		}
	}
	return ""
}

// hnDigestLines 写合并提醒：只有数量与分类，不带任何一路的正文；末尾一句告诉主持去哪里看。
// items 是按类别列出的明细（哪一路、编号、等了多久），每类最多 hnItemsMax 条。
func hnDigestLines(loc agenttext.Locale, counts map[string]int, items map[string][]string) []string {
	phrases := []struct{ cat, key string }{
		{hnCatAsk, "notice.member.hn.ask"},
		{hnCatReview, "notice.member.hn.review"},
		{hnCatNudgeReview, "notice.member.hn.nudge_review"},
		{hnCatNudgeAsk, "notice.member.hn.nudge_ask"},
		{hnCatModel, "notice.member.hn.model"},
		{hnCatStalled, "notice.member.hn.stalled"},
		{hnCatFailed, "notice.member.hn.failed"},
		{hnCatBlocked, "notice.member.hn.blocked"},
	}
	var parts []string
	for _, p := range phrases {
		if n := counts[p.cat]; n > 0 {
			part := agenttext.T(loc, p.key, agenttext.P{"count": n})
			if list := items[p.cat]; len(list) > 0 {
				part += strings.Join(list, "")
				if n > hnItemsMax {
					more := "notice.member.hn.nudge_more"
					if p.cat == hnCatReview {
						more = "notice.member.hn.review_more"
					}
					part += agenttext.T(loc, more, agenttext.P{"n": n})
				}
			}
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	lines := []string{
		agenttext.T(loc, "notice.member.hn.head", agenttext.P{"parts": strings.Join(parts, agenttext.T(loc, "notice.member.hn.separator", nil))}),
		agenttext.T(loc, "notice.member.hn.tail", nil),
	}
	if counts[hnCatReview] > 0 || counts[hnCatNudgeReview] > 0 {
		lines = append(lines, agenttext.T(loc, "notice.member.hn.tail_review", nil))
	}
	return lines
}

func hnSubmissionItem(loc agenttext.Locale, lane, id string, version any) string {
	item := agenttext.T(loc, "notice.member.hn.review_item", agenttext.P{"laneKey": lane, "submissionId": id})
	if n, ok := version.(float64); ok && n > 0 {
		item += fmt.Sprintf(" v%d", int(n))
	}
	return item
}

// hnItem 写一条明细；返回 "" 表示这一类不列明细。
func hnItem(loc agenttext.Locale, cat, lane, submissionID string, detail map[string]any) string {
	minutes, _ := detail["waitedMinutes"].(float64)
	switch cat {
	case hnCatReview:
		if submissionID != "" {
			return hnSubmissionItem(loc, lane, submissionID, detail["submissionVersion"])
		}
	case hnCatNudgeReview:
		if submissionID != "" {
			return agenttext.T(loc, "notice.member.hn.nudge_review_item", agenttext.P{"laneKey": lane, "submissionId": submissionID, "minutes": int(minutes)})
		}
	case hnCatNudgeAsk:
		return agenttext.T(loc, "notice.member.hn.nudge_ask_item", agenttext.P{"laneKey": lane, "minutes": int(minutes)})
	}
	return ""
}

// noticeSaysNudgeAlready：队列每个成员只留一行。原来那条交审 / 提问还没送出时，催办不盖掉它——
// 否则主持只收到「不是新的」，却从没见过原来那条。
func (a *App) noticeSaysNudgeAlready(ctx context.Context, row memberNoticeRow) (bool, error) {
	if row.Event.Kind != sessiontools.EventMemberWaitingHost {
		return false, nil
	}
	existing, ok, err := a.existingMemberNotice(ctx, row)
	if err != nil || !ok || !memberNoticeOpen(existing.Status) {
		return false, err
	}
	nudge, old := eventDetail(row.Event), eventDetail(existing.Event)
	if nudge["subject"] == "submission" {
		return existing.Event.Kind == sessiontools.EventSubmissionRequested && old["submissionId"] == nudge["submissionId"], nil
	}
	return existing.Event.Kind == sessiontools.EventSessionStatus && old["state"] == sessiontools.StatusNeedsInput, nil
}

// hnSubmissionRef：交审提醒与它的催办带上交审编号，主持经 get_notice_refs 取。
func hnSubmissionRef(row memberNoticeRow, text func(string) string, names noticeNames) (wire.NoticeRef, bool) {
	if row.Event.Kind != sessiontools.EventSubmissionRequested &&
		(row.Event.Kind != sessiontools.EventMemberWaitingHost || text("subject") != "submission") {
		return wire.NoticeRef{}, false
	}
	id := text("submissionId")
	if id == "" {
		return wire.NoticeRef{}, false
	}
	taskID := firstNonEmpty(text("taskId"), names.taskOf(row.Member))
	return wire.NoticeRef{Kind: wire.NoticeRefSubmission, ID: id, Label: noticeLabel(names.lane(row.Owner, taskID, text("laneKey"))), Parent: taskID}, true
}

// hnTrace 记一行提醒投递的结构化日志（原因码在 reason）。同一条提醒同一个原因只记一次，
// 每秒一轮的循环不会把「在等待方手里」「还没到间隔」这类反复刷屏。
func (a *App) hnTrace(row memberNoticeRow, reason string, fields ...zap.Field) {
	q := a.memberQueue
	if q == nil || a.log == nil {
		return
	}
	key := fmt.Sprintf("%s/%s/%d", row.Recipient, row.Member, row.Event.Cursor)
	q.mu.Lock()
	if q.traced == nil || len(q.traced) > 4096 {
		q.traced = map[string]string{}
	}
	if q.traced[key] == reason {
		q.mu.Unlock()
		return
	}
	q.traced[key] = reason
	q.mu.Unlock()
	base := []zap.Field{zap.String("reason", reason), zap.String("owner", row.Owner), zap.String("recipient", row.Recipient), zap.String("member", row.Member), zap.Uint64("cursor", row.Event.Cursor), zap.String("kind", row.Event.Kind)}
	a.log.Info("relay: 成员提醒", append(base, fields...)...)
}

func (a *App) hnTraceGroup(group []memberNoticeRow, reason string) {
	for _, row := range group {
		a.hnTrace(row, reason)
	}
}

// hnHostBusyHeld：这位收件人此刻是否正因为忙而攒着提醒（第一次「忙」回执起算，送进去或超过上限即解除）。
func (q *memberNoticeQueue) hnHostBusyHeld(recipient string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	since, ok := q.busySince[recipient]
	return ok && time.Since(since) <= hnBusyNoticeMaxAge
}

// hnMarkHostBusy 记下「这位收件人此刻正在跑一轮」：开新一轮被拒（它这一轮还没结束）就是忙，
// 判据是对话是否正处在一轮之中，而不是会话是否「在跑」——空闲的在跑会话不会走到这里，照常即时投递。
func (q *memberNoticeQueue) hnMarkHostBusy(recipient string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.busySince == nil {
		q.busySince = map[string]time.Time{}
	}
	if _, ok := q.busySince[recipient]; !ok {
		q.busySince[recipient] = time.Now()
	}
}

// hnNoteReceiptLocked 在收到投递回执时更新「忙」的记录（调用方已持有 q.mu）。
func (q *memberNoticeQueue) hnNoteReceiptLocked(recipient, status string) {
	switch status {
	case "busy", "draft":
		if q.busySince == nil {
			q.busySince = map[string]time.Time{}
		}
		if _, ok := q.busySince[recipient]; !ok {
			q.busySince[recipient] = time.Now()
		}
	default:
		delete(q.busySince, recipient)
	}
}

// hnCountsTowardGiveUp：只有「认不出屏幕 / 版本太旧」这类真正送不进去的才计入放弃次数；
// 主持正忙或有草稿只是要等，等多久都不算失败。
func hnCountsTowardGiveUp(status string) bool {
	return status == "unknown_screen" || status == "outdated"
}

// hnHostTurnEnded：主持这一轮结束了——攒着的提醒不必再等退避时间，下一轮循环立刻送。
func (a *App) hnHostTurnEnded(sessionID string) {
	q := a.memberQueue
	if q == nil || sessionID == "" {
		return
	}
	q.mu.Lock()
	r, retry := q.retry[sessionID]
	if retry {
		r.next = time.Time{}
		q.retry[sessionID] = r
	}
	_, busy := q.busySince[sessionID]
	q.mu.Unlock()
	if retry || busy {
		a.kickSA("member.notices")
	}
}

// hnRecipientEnded：收件会话结束了——它的「忙」记录不再有意义，攒着的提醒下一轮循环就改投，不必等退避。
// 调用方持有 session lifecycle 锁；这里只取队列自己的锁。
func (a *App) hnRecipientEnded(sessionID string) {
	q := a.memberQueue
	if q == nil || sessionID == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.busySince, sessionID)
	delete(q.issued, sessionID)
	if r, ok := q.retry[sessionID]; ok {
		r.next = time.Time{}
		q.retry[sessionID] = r
	}
}

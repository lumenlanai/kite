package relay

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// notice_names.go —— 通知模板把编号换成人话要用的查询，以及先落库再发的统一入口。

// noticeBatchPrefix 是成员提醒送达编号的前缀：relay 转发对话帧时靠它便宜地认出「这是成员提醒」，去 session_notice_refs 补编号。
const noticeBatchPrefix = "notice:"

// noticeNames 回模板用的名字查询。查不到就是空串，模板留空 label，不拿编号顶替。
func (a *App) noticeNames() noticeNames {
	return noticeNames{
		laneTitle: func(owner, taskID, laneKey string) string {
			if a.dossier == nil || taskID == "" || laneKey == "" {
				return ""
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			lane, found, err := a.dossier.GetLane(ctx, owner, taskID, laneKey)
			if err != nil || !found {
				return ""
			}
			// 路标题缺省时 laneKey 本身是人起的短名（如 NTI），不是编号。
			return firstNonEmptyStr(lane.Title, lane.LaneKey)
		},
		taskOfSession: func(sid string) string {
			if s, ok := a.sessions.Get(sid); ok {
				return s.TaskID
			}
			return ""
		},
		sessionTitle: func(sid string) string {
			if s, ok := a.sessions.Get(sid); ok {
				return s.Title
			}
			return ""
		},
	}
}

var blankLineRun = regexp.MustCompile(`\n[ \t]*(?:\n[ \t]*)+`)

// squashBlankLines 把正文里的空行收成单个换行：codex 遇到空行会把整条消息丢掉。用户答复这类外来文字进正文前先过一遍。
func squashBlankLines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return blankLineRun.ReplaceAllString(s, "\n")
}

// queueNoticeDelivery 是决策类通知进送达事务的统一入口：先把通知背后的编号落库，再交正文（NT I2）。
// 编号写不进去就不送，调用方照送达失败记账、退避重来；送达编号按 (owner, 对话, id) 定，所以重试写的是同一条记录。
func (a *App) queueNoticeDelivery(ctx context.Context, owner, sid, id string, n noticeText, deliverySource, noticeSource string, opts deliveryOpts, auditDetails ...string) (sessionDelivery, error) {
	if err := a.putNoticeRefs(ctx, owner, sid, id, n, noticeSource); err != nil {
		return sessionDelivery{}, err
	}
	return a.queueSessionDelivery(ctx, owner, sid, id, n.Body, deliverySource, nil, opts, auditDetails...)
}

// putNoticeRefs 记下一条走送达事务的通知的编号。键是对话条目上能看到的送达编号（daemonDeliveryID），
// 同一个 (owner, 对话, id) 重试时写的是同一条记录。
func (a *App) putNoticeRefs(ctx context.Context, owner, sid, id string, n noticeText, noticeSource string) error {
	return a.noticeRefs.put(ctx, noticeRefRecord{
		Owner: owner, SessionID: sid,
		NoticeID:   daemonDeliveryID(sessionDelivery{Owner: owner, SessionID: sid, DeliveryID: id}),
		DeliveryID: id, Source: noticeSource, Summary: noticeSummaryOf(n.Body), Refs: n.Refs,
	})
}

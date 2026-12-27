package relay

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/wire"
)

// issuedNotice 是某个收件对话最近发出、还没落定的一批提醒。由 memberNoticeQueue.mu 保护。
type issuedNotice struct {
	id         string
	rows       []memberNoticeRow
	notice     noticeText
	entries    []wire.MemberNoticeEntry
	generation string // 最后一次发送的轮次
	join       bool   // 最后一次发送是并入当前轮
	unwritten  bool   // 电脑端已说没写过
	confirming bool   // 在等确认回执
}

// memberNoticeFrame 组一帧提醒。不带轮次的帧只问不写：写过回送达结果，没写过回忙或超时，一个字都不落。
func (a *App) memberNoticeFrame(target Session, n *issuedNotice, generation string, join bool) (wire.Frame, error) {
	if !isACPSession(target) {
		return wire.NewFrame(wire.TypeMemberNotice, wire.MemberNotice{SessionID: target.ID, NoticeID: n.id, Text: n.notice.Body, Entries: n.entries, Generation: generation,
			Join: join, NativeQueue: join && a.hub.DaemonSupportsTermDeliverNativeQueue(target.MachineID)})
	}
	// Match daemon's member.notice sanitization on the direct term.deliver path.
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, strings.ReplaceAll(n.notice.Body, "\r\n", "\n"))
	cmd := wire.TermDeliver{SessionID: target.ID, DeliveryID: n.id, Text: clean, Source: noticeSourceMember, Generation: generation}
	if generation == "" {
		cmd.DeadlineInMs = new(int64) // ACP 对话正忙时，不带截止时间的帧会排进用户消息队列。
	}
	return wire.NewFrame(wire.TypeTermDeliver, cmd)
}

// confirmIssuedNotice：发过、不知道写没写的那批，开新一轮或换批次之前先问电脑端。回 true 表示这一遍到此为止。
// next 是这一遍本来要发的批次，joinable 表示它此刻能并入收件对话的当前轮。调用方持 routeMu。
func (a *App) confirmIssuedNotice(ctx context.Context, target Session, next *issuedNotice, joinable bool) (bool, error) {
	q := a.memberQueue
	q.mu.Lock()
	issued := q.issued[target.ID]
	_, unsent := q.registered[next.id]
	q.mu.Unlock()
	idle := turnStartBlockedReason(target, false) == turnStartOK
	if issued == nil {
		if !idle || unsent {
			return false, nil
		}
		// 编号已经入库而内存里没有记录：是重启之前发过的。
		_, found, err := a.noticeRefs.get(ctx, next.rows[0].Owner, target.ID, next.id)
		if err != nil || !found {
			return false, err
		}
		issued = next
	} else if issued.unwritten || !idle && (issued.id == next.id || !joinable) {
		return false, nil
	}
	frame, err := a.memberNoticeFrame(target, issued, "", false)
	if err != nil {
		return false, err
	}
	q.mu.Lock()
	issued.confirming = true
	q.issued[target.ID] = issued
	q.pending[issued.id], q.boundaries[issued.id], q.legacySent[issued.id] = issued.rows, turnStartBoundary{}, time.Now()
	q.mu.Unlock()
	// 发不出去就当回执丢了，按超时处理。
	if a.hub.SendToDaemon(target.MachineID, frame) {
		a.hnTraceGroup(issued.rows, "confirm")
	}
	return true, nil
}

func (q *memberNoticeQueue) confirmingNotice(recipient, id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := q.issued[recipient]
	return n != nil && n.id == id && n.confirming
}

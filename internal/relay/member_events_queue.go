package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type memberNoticeRow struct {
	Owner, Recipient, Member, Status string
	Event                            AgentEvent
	// Merged 是这一行在送达前合并了几次动静（派发事件协议 v1 合并去抖）。
	Merged int
}

// 投递退避（派发事件协议 v1）：派发者忙 / 有草稿 / 屏幕认不出时按 2s→4s→…≤30s 退避，最多 memberNoticeMaxTries 次。
const memberNoticeMaxTries = 60

var memberNoticeDebounce = 3 * time.Second

type memberNoticeRetry struct {
	batch string // 这批重试属于哪个在途批次编号
	tries int    // 真正送不进去的次数（计入放弃）
	waits int    // 派发者忙 / 有草稿而等的次数（只影响退避，不计入放弃）
	next  time.Time
}

// memberNoticeOpen 是还要接着送的状态；其余都是落定。
func memberNoticeOpen(status string) bool {
	switch status {
	case "pending", "busy", "draft", "unknown_screen", "outdated":
		return true
	}
	return false
}

type memberNoticeQueue struct {
	routeMu    sync.Mutex // serialize reassignment with frame selection and send
	mu         sync.Mutex
	rows       map[string]memberNoticeRow
	heads      map[string]uint64
	collect    map[string]bool // owners with new member events or another page to replay
	replay     bool            // recover events committed before a prior relay stopped
	last       map[string]time.Time
	pending    map[string][]memberNoticeRow
	registered map[string]struct{} // 编号已登记，尚未发出
	boundaries map[string]turnStartBoundary
	states     map[string]memberNoticeState
	retry      map[string]memberNoticeRetry
	legacySent map[string]time.Time // 旧通道兜底送达的发出时刻（等回执用）
	// settled / settledOrder：最近落定的批次结果（只用来回答 get_notice_refs 的 delivery），先进先出。
	settled      map[string]string
	settledOrder []string
	// busySince：收件人第一次回「忙 / 有草稿」的时刻；送进去后清掉。忙着的收件人，提醒攒着不过期（HN）。
	busySince map[string]time.Time
	// traced：每条提醒最近一次记过的日志原因码，用来避免每秒重复刷同一行（HN）。
	traced map[string]string
	// issued：按收件对话记最近发出、还没落定的那批（member_notice_issued.go）。
	issued map[string]*issuedNotice
}

func newMemberNoticeQueue() *memberNoticeQueue {
	return &memberNoticeQueue{rows: map[string]memberNoticeRow{}, heads: map[string]uint64{}, collect: map[string]bool{}, replay: true, last: map[string]time.Time{}, pending: map[string][]memberNoticeRow{}, boundaries: map[string]turnStartBoundary{}, states: map[string]memberNoticeState{}, retry: map[string]memberNoticeRetry{}, legacySent: map[string]time.Time{}, issued: map[string]*issuedNotice{}}
}

// coordinatorSessionOf resolves ownership by stable lane key on every use.
func (a *App) coordinatorSessionOf(s Session) string {
	if s.TaskID == "" || s.TaskLane == "" || a.dossier == nil {
		return ""
	}
	task, ok := a.taskOf(s.TaskID)
	if !ok || task.DeletedAt != nil || task.codenameState() == actionStateEnded {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lane, found, err := a.dossier.GetLane(ctx, task.Owner, task.ID, s.TaskLane)
	if err != nil || !found || lane.Coordinator == "" {
		return ""
	}
	coord, found, err := a.dossier.GetLane(ctx, task.Owner, task.ID, lane.Coordinator)
	if err != nil || !found || coord.Role != "coordinator" || coord.SessionID == "" {
		return ""
	}
	target, found := a.sessions.Get(coord.SessionID)
	if !found || target.TaskID != task.ID || target.TaskLane != coord.LaneKey || !target.Running || a.hub == nil || !a.hub.DaemonOnline(target.MachineID) {
		return ""
	}
	return target.ID
}

func (a *App) memberRecipient(s Session) string {
	if s.TaskRole == taskRoleFormer {
		return ""
	}
	if coord := a.coordinatorSessionOf(s); coord != "" {
		return coord
	}
	if s.TaskID != "" {
		if task, ok := a.taskOf(s.TaskID); ok && task.MainSessionID != s.ID {
			// 带代号的行动（牵线 J2）：主对话不在了 / 暂时不在线时，提醒不丢——挂到行动名下，新主对话起来以后改投。
			if task.hasCodename() && task.codenameState() != actionStateEnded && task.DeletedAt == nil {
				if _, live := a.mainLive(task); !live {
					return holdRecipient(task.ID)
				}
			}
			if task.MainSessionID != "" {
				return task.MainSessionID
			}
		}
	}
	if s.DispatchedBySession != s.ID {
		return s.DispatchedBySession
	}
	return ""
}

// memberEventRecipient 是这一条成员事件该交给谁：「待发列表停住了」只给发件会话本人，其余跟成员当下的唯一收件方。
func (a *App) memberEventRecipient(s Session, ev AgentEvent) string {
	if to, held := stagedHeldRecipient(ev); held {
		return to
	}
	return a.memberRecipient(s)
}

func (a *App) upsertMemberNotice(ctx context.Context, row memberNoticeRow) error {
	// 合并去抖的边界：例行事件（后台仍在跑、恢复、进展）不覆盖一条还没送出的非例行提醒——
	// 否则「停下 / 等人」会被随后的一条例行动静顶掉、再按例行落定，派发者就永远收不到。
	if class, _ := sessiontools.ClassifyEvent(row.Event.Kind, eventDetail(row.Event)); class == sessiontools.ClassRoutine {
		keep, err := a.openNoticeOutranksRoutine(ctx, row)
		if err != nil || keep {
			return err
		}
	}
	if said, err := a.noticeSaysNudgeAlready(ctx, row); err != nil || said {
		return err
	}
	row = a.carryTimerExhausted(ctx, row)
	if db := a.memberPrefs.db; db != nil {
		raw, err := json.Marshal(row.Event)
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO agent_member_notice_queue (owner,recipient,member,cursor_id,event_json,status,updated_at) VALUES (?,?,?,?,?,'pending',?) ON DUPLICATE KEY UPDATE merged=IF(cursor_id<VALUES(cursor_id),IF(status IN ('pending','busy','draft','unknown_screen','outdated'),merged+1,1),merged),event_json=IF(cursor_id<VALUES(cursor_id),VALUES(event_json),event_json),status=IF(cursor_id<VALUES(cursor_id),'pending',status),updated_at=IF(cursor_id<VALUES(cursor_id),VALUES(updated_at),updated_at),cursor_id=GREATEST(cursor_id,VALUES(cursor_id))`, row.Owner, row.Recipient, row.Member, row.Event.Cursor, raw, time.Now().UTC())
		return err
	}
	q := a.memberQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	key := row.Owner + "/" + row.Recipient + "/" + row.Member
	if old, ok := q.rows[key]; !ok || old.Event.Cursor < row.Event.Cursor {
		row.Merged = 1
		if ok && memberNoticeOpen(old.Status) {
			row.Merged = old.Merged + 1
		}
		row.Status = "pending"
		q.rows[key] = row
	}
	return nil
}

// rerouteMemberNotice transfers a pending cursor atomically while routeMu is
// held. A crash cannot expose both a new pending row and the old pending row.
func (a *App) rerouteMemberNotice(ctx context.Context, row, next memberNoticeRow) error {
	if class, _ := sessiontools.ClassifyEvent(next.Event.Kind, eventDetail(next.Event)); class == sessiontools.ClassRoutine {
		keep, err := a.openNoticeOutranksRoutine(ctx, next)
		if err != nil {
			return err
		}
		if keep {
			return a.markMemberNotice(ctx, row, "superseded")
		}
	}
	if db := a.memberPrefs.db; db != nil {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var existingCursor uint64
		var existingStatus string
		err = tx.QueryRowContext(ctx, `SELECT cursor_id,status FROM agent_member_notice_queue WHERE owner=? AND recipient=? AND member=? FOR UPDATE`, next.Owner, next.Recipient, next.Member).Scan(&existingCursor, &existingStatus)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A superseded row with the same event is one rerouted away earlier; revive it on the way back.
		if err == nil && (existingCursor > next.Event.Cursor || existingCursor == next.Event.Cursor && existingStatus == "superseded") {
			// Do not overwrite a newer event that has yet to be delivered.
			// Leave the old row open and try after that event is settled.
			if existingStatus == "failed" {
				if _, err = tx.ExecContext(ctx, `UPDATE agent_member_notice_queue SET status='pending',updated_at=? WHERE owner=? AND recipient=? AND member=? AND cursor_id=?`, time.Now().UTC(), next.Owner, next.Recipient, next.Member, existingCursor); err != nil {
					return err
				}
				return tx.Commit()
			}
			if memberNoticeOpen(existingStatus) {
				return nil
			}
			raw, err := json.Marshal(next.Event)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE agent_member_notice_queue SET cursor_id=?,event_json=?,status='pending',merged=1,updated_at=? WHERE owner=? AND recipient=? AND member=?`, next.Event.Cursor, raw, time.Now().UTC(), next.Owner, next.Recipient, next.Member); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE agent_member_notice_queue SET status='superseded',updated_at=? WHERE owner=? AND recipient=? AND member=? AND cursor_id=?`, time.Now().UTC(), row.Owner, row.Recipient, row.Member, row.Event.Cursor); err != nil {
				return err
			}
			return tx.Commit()
		}
		raw, err := json.Marshal(next.Event)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO agent_member_notice_queue (owner,recipient,member,cursor_id,event_json,status,updated_at) VALUES (?,?,?,?,?,'pending',?) ON DUPLICATE KEY UPDATE merged=IF(cursor_id<VALUES(cursor_id),IF(status IN ('pending','busy','draft','unknown_screen','outdated'),merged+1,1),merged),event_json=IF(cursor_id<VALUES(cursor_id),VALUES(event_json),event_json),status=IF(cursor_id<VALUES(cursor_id),'pending',status),updated_at=IF(cursor_id<VALUES(cursor_id),VALUES(updated_at),updated_at),cursor_id=GREATEST(cursor_id,VALUES(cursor_id))`, next.Owner, next.Recipient, next.Member, next.Event.Cursor, raw, time.Now().UTC()); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE agent_member_notice_queue SET status='superseded',updated_at=? WHERE owner=? AND recipient=? AND member=? AND cursor_id=?`, time.Now().UTC(), row.Owner, row.Recipient, row.Member, row.Event.Cursor); err != nil {
			return err
		}
		return tx.Commit()
	}
	q := a.memberQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	oldKey := row.Owner + "/" + row.Recipient + "/" + row.Member
	newKey := next.Owner + "/" + next.Recipient + "/" + next.Member
	if old, ok := q.rows[newKey]; ok && (old.Event.Cursor > next.Event.Cursor || old.Event.Cursor == next.Event.Cursor && old.Status == "superseded") {
		if old.Status == "failed" {
			old.Status = "pending"
			q.rows[newKey] = old
			return nil
		}
		if memberNoticeOpen(old.Status) {
			return nil
		}
		next.Status, next.Merged = "pending", 1
		q.rows[newKey] = next
	} else if !ok || old.Event.Cursor < next.Event.Cursor {
		next.Merged = 1
		if ok && memberNoticeOpen(old.Status) {
			next.Merged = old.Merged + 1
		}
		next.Status = "pending"
		q.rows[newKey] = next
	}
	if old, ok := q.rows[oldKey]; ok && old.Event.Cursor == row.Event.Cursor {
		old.Status = "superseded"
		q.rows[oldKey] = old
	}
	return nil
}

func (a *App) pendingMemberNotices(ctx context.Context) ([]memberNoticeRow, error) {
	out := []memberNoticeRow{}
	if db := a.memberPrefs.db; db != nil {
		return pendingMemberNoticesSA(ctx, db)
	}
	q := a.memberQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, row := range q.rows {
		switch row.Status {
		case "pending", "busy", "draft", "unknown_screen", "outdated", "failed":
			out = append(out, row)
		}
	}
	return out, nil
}

// openNoticeOutranksRoutine：同一（派发者，派出会话）是否还有一条没送出的非例行提醒（比这条新事件旧）。
func (a *App) openNoticeOutranksRoutine(ctx context.Context, row memberNoticeRow) (bool, error) {
	existing, ok, err := a.existingMemberNotice(ctx, row)
	if err != nil || !ok {
		return false, err
	}
	if !memberNoticeOpen(existing.Status) || existing.Event.Cursor >= row.Event.Cursor {
		return false, nil
	}
	class, _ := sessiontools.ClassifyEvent(existing.Event.Kind, eventDetail(existing.Event))
	return class != sessiontools.ClassRoutine, nil
}

// existingMemberNotice 读同一收件人、同一成员此刻队列里的那一行。
func (a *App) existingMemberNotice(ctx context.Context, row memberNoticeRow) (memberNoticeRow, bool, error) {
	var existing memberNoticeRow
	if db := a.memberPrefs.db; db != nil {
		var raw []byte
		err := db.QueryRowContext(ctx, `SELECT status, event_json FROM agent_member_notice_queue WHERE owner=? AND recipient=? AND member=?`, row.Owner, row.Recipient, row.Member).Scan(&existing.Status, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return existing, false, nil
		}
		if err != nil {
			return existing, false, err
		}
		if json.Unmarshal(raw, &existing.Event) != nil {
			return existing, false, nil
		}
		return existing, true, nil
	}
	q := a.memberQueue
	q.mu.Lock()
	old, ok := q.rows[row.Owner+"/"+row.Recipient+"/"+row.Member]
	q.mu.Unlock()
	return old, ok, nil
}

// memberTimerExhaustedExtra 是合并提醒时附带保留的「定时次数用完」：同一成员的队列只留最新一行，
// 随后到的 idle 等事件不能把这条兜底通知顶掉，所以它作为附加行跟着新事件走。
const memberTimerExhaustedExtra = "timerExhausted"

// carryTimerExhausted：队列里还没送出的行是（或带着）定时次数用完，而新来的事件盖过它时，把这件事附到新行上。
func (a *App) carryTimerExhausted(ctx context.Context, row memberNoticeRow) memberNoticeRow {
	if row.Event.Kind == sessiontools.EventSessionTimerExhausted {
		return row
	}
	existing, ok, err := a.existingMemberNotice(ctx, row)
	if err != nil || !ok || !memberNoticeOpen(existing.Status) || existing.Event.Cursor >= row.Event.Cursor {
		return row
	}
	old := eventDetail(existing.Event)
	extra := old[memberTimerExhaustedExtra]
	if existing.Event.Kind == sessiontools.EventSessionTimerExhausted {
		extra = map[string]any{"note": old["note"], "fired": old["fired"]}
	}
	if extra == nil {
		return row
	}
	detail := eventDetail(row.Event)
	if detail == nil {
		detail = map[string]any{}
	}
	detail[memberTimerExhaustedExtra] = extra
	if payload, err := json.Marshal(detail); err == nil {
		row.Event.Payload = payload
	}
	return row
}

// timerExhaustedState 把「定时次数用完」写成一行里的状态说明。
func timerExhaustedState(loc agenttext.Locale, d map[string]any) string {
	note, _ := d["note"].(string)
	fired := 0
	if n, ok := d["fired"].(float64); ok {
		fired = int(n)
	}
	return agenttext.T(loc, "notice.member.state.timer_exhausted", agenttext.P{"note": textx.SanitizeForNotify(note, 120), "count": fired})
}

func (a *App) markMemberNotice(ctx context.Context, row memberNoticeRow, status string) error {
	a.hnTrace(row, "settle_"+status)
	if db := a.memberPrefs.db; db != nil {
		_, err := db.ExecContext(ctx, `UPDATE agent_member_notice_queue SET status=?,updated_at=? WHERE owner=? AND recipient=? AND member=? AND cursor_id=?`, status, time.Now().UTC(), row.Owner, row.Recipient, row.Member, row.Event.Cursor)
		if err == nil {
			a.memberQueue.noteState(row.Member, row.Event.Cursor, status)
		}
		return err
	}
	q := a.memberQueue
	q.mu.Lock()
	key := row.Owner + "/" + row.Recipient + "/" + row.Member
	old, ok := q.rows[key]
	updated := ok && old.Event.Cursor == row.Event.Cursor
	if updated {
		old.Status = status
		q.rows[key] = old
	}
	q.mu.Unlock()
	if updated {
		q.noteState(row.Member, row.Event.Cursor, status)
	}
	return nil
}

// Rebuild queue from the authoritative log. Cursor advances only after all queue
// writes succeed; replay after restart cannot turn delivered rows back to pending.
func (a *App) collectMemberNotices(ctx context.Context) error {
	q := a.memberQueue
	q.mu.Lock()
	owners, replay := q.collect, q.replay
	q.collect, q.replay = make(map[string]bool), false
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		for owner := range owners {
			q.collect[owner] = true // retry errors, unfinished pages and unprocessed owners
		}
		q.mu.Unlock()
	}()
	if replay {
		for _, s := range a.sessions.List() {
			if a.memberRecipient(s) != "" {
				if owner := a.loopOwnerOf(s); owner != "" {
					owners[owner] = true
				}
			}
		}
	}
	const pageSize = 200
	for owner := range owners {
		q.mu.Lock()
		cursor := q.heads[owner]
		q.mu.Unlock()
		page, err := a.agentEvents.ListAgentEvents(ctx, owner, cursor, pageSize)
		if err != nil {
			return err
		}
		for _, ev := range page {
			if usesMemberNoticeQueue(ev, eventDetail(ev)) {
				if s, ok := a.sessions.Get(ev.SessionID); ok {
					row := memberNoticeRow{Owner: owner, Member: s.ID, Event: ev}
					if recipient, _ := a.noticeRecipientOf(row); recipient != "" {
						row.Recipient = recipient
						if err := a.upsertMemberNotice(ctx, row); err != nil {
							return err
						}
					}
				}
			}
			q.mu.Lock()
			q.heads[owner] = ev.Cursor
			q.mu.Unlock()
		}
		if len(page) < pageSize {
			delete(owners, owner)
		}
	}
	return nil
}

func usesMemberNoticeQueue(ev AgentEvent, detail map[string]any) bool {
	return isMemberEvent(ev.Kind) && ev.Kind != sessiontools.EventLanePushed && ev.Kind != sessiontools.EventLaneCI && detail["noticeKind"] != "ruling_return_failed"
}

func (a *App) wakeMemberNoticeCollector(owner string) {
	q := a.memberQueue
	if q == nil {
		return
	}
	q.mu.Lock()
	q.collect[owner] = true
	q.mu.Unlock()
	a.kickSA("member.notices")
}

// memberNoticeText 是送进派发者终端的提醒：标明来自云鸢、不是用户本人；只说哪个对话、出了什么事——
// 不带派出对话的任何正文（它的回复、屏幕、菜单原文都要派发者自己去读）。正文只写结论，
// 编号（对话、事件游标、交审…）放在返回的 Refs 里，经 get_notice_refs 取。
func memberNoticeText(loc agenttext.Locale, rows []memberNoticeRow, names noticeNames) noticeText {
	var updates, members []memberNoticeRow
	for _, row := range rows {
		if _, isUpdate := parseUpdateMember(row.Member); isUpdate {
			updates = append(updates, row)
		} else {
			members = append(members, row)
		}
	}
	switch {
	case len(updates) == 0:
		return memberSessionNoticeText(loc, members, names)
	case len(members) == 0:
		return updateNoticeText(loc, updates)
	}
	// 用户动静和成员动静之间只隔一个换行：codex 遇到空行会把整条消息丢掉。
	return updateNoticeText(loc, updates).join(memberSessionNoticeText(loc, members, names))
}

func memberSessionNoticeText(loc agenttext.Locale, rows []memberNoticeRow, names noticeNames) noticeText {
	lines := []string{agenttext.T(loc, "notice.member.headline", agenttext.P{
		"prefix":   autoNoticePrefix(loc),
		"headline": agenttext.T(loc, "notice.member.headline_text", nil),
	})}
	var refs []wire.NoticeRef
	items := map[string][]string{}
	var first uint64
	counts := map[string]int{} // 需要主持处理的动静只数数、不贴正文（HN）
	for _, row := range rows {
		var d map[string]any
		_ = json.Unmarshal(row.Event.Payload, &d)
		text := func(key string) string { v, _ := d[key].(string); return textx.SanitizeForNotify(v, 120) }
		title := text("goal")
		if title == "" {
			title = text("title")
		}
		if title == "" {
			title = agenttext.T(loc, "notice.member.unknown_title", nil)
		}
		if row.Member != "" && row.Member != row.Recipient {
			refs = append(refs, wire.NoticeRef{Kind: wire.NoticeRefSession, ID: row.Member, Label: noticeLabel(firstNonEmptyStr(text("goal"), text("title"), names.titleOf(row.Member)))})
		}
		if row.Event.Kind == sessiontools.EventLanePushed || row.Event.Kind == sessiontools.EventLaneCI {
			laneTitle := firstNonEmptyStr(text("title"), noticeLabel(names.lane(row.Owner, text("taskId"), text("laneKey"))), agenttext.T(loc, "notice.member.unknown_lane", nil))
			stateKey := "notice.member.lane.pushed"
			if row.Event.Kind == sessiontools.EventLanePushed {
				counts["lane_pushed"]++
			} else {
				counts["lane_ci"]++
				stateKey = "notice.member.lane.ci_ok"
				if conclusion := text("conclusion"); conclusion != "success" && conclusion != "none" {
					counts["lane_ci_failed"]++
					stateKey = "notice.member.lane.ci_failed"
				}
			}
			lines = append(lines, agenttext.T(loc, "notice.member.lane.line", agenttext.P{"name": laneTitle, "state": agenttext.T(loc, stateKey, nil)}))
			if first == 0 || row.Event.Cursor < first {
				first = row.Event.Cursor
			}
			continue
		}
		if cat := hnCategory(row.Event.Kind, d); cat != "" {
			counts[cat]++
			if ref, ok := hnSubmissionRef(row, text, names); ok {
				refs = append(refs, ref)
			}
			if item := hnItem(loc, cat, text("laneKey"), text("submissionId"), d); item != "" && len(items[cat]) < hnItemsMax {
				items[cat] = append(items[cat], item)
			}
			if first == 0 || row.Event.Cursor < first {
				first = row.Event.Cursor
			}
			continue
		}
		stateKey := ""
		state := ""
		selfReported := false
		switch row.Event.Kind {
		case sessiontools.EventSessionIdle:
			stateKey = "notice.member.state.idle"
			switch text("reason") {
			case followupReasonBackground:
				stateKey = "notice.member.state.idle_background"
			case followupReasonInferred:
				stateKey = "notice.member.state.idle_inferred"
			}
		case sessiontools.EventSessionEnded:
			stateKey = "notice.member.state.ended"
		case sessiontools.EventSessionTimerExhausted:
			state = timerExhaustedState(loc, d)
		case sessiontools.EventSessionResumed:
			stateKey = "notice.member.state.resumed"
		case sessiontools.EventSessionStatus:
			if text("source") == turnErrorSource {
				if reason := turnErrorReason(loc, text("summary"), text("code")); reason != "" {
					state = agenttext.T(loc, "notice.member.state.turn_failed_reason", agenttext.P{"reason": reason})
				} else {
					state = agenttext.T(loc, "notice.member.state.turn_failed", nil)
				}
				break
			}
			selfReported = true
			switch text("state") {
			case sessiontools.StatusDelivered:
				stateKey = "notice.member.state.delivered"
			case sessiontools.StatusDone:
				stateKey = "notice.member.state.done"
			default:
				stateKey = "notice.member.state.updated"
			}
		case sessiontools.EventSessionNotice:
			stateKey = "notice.member.state.notice"
			if text("reason") == stagedHeldReason {
				state = agenttext.T(loc, "notice.member.state.staged_held", agenttext.P{"count": d["count"]})
			}
			if text("noticeKind") == "ruling_return_failed" {
				state = agenttext.T(loc, "notice.member.state.ruling_return_failed", agenttext.P{"code": text("code")})
			}
			// 恢复时带的话送到哪一步了：这是云鸢自己发的，不是它给用户的进展，要单独说清楚。
			if text("noticeKind") == permissionNoticeLost {
				key := "notice.member.state.permission_notice_lost"
				if text("reason") == permissionNoticeReverted {
					key = "notice.member.state.permission_notice_lost_reverted"
				}
				state = agenttext.T(loc, key, nil)
			}
			if text("noticeKind") == "resume_text" {
				state = resumeTextNoticeLine(loc, text("state"), text("code"))
			}
		}
		if state == "" && stateKey != "" {
			state = agenttext.T(loc, stateKey, nil)
		}
		if state == "" {
			// 没登记写法的种类：不留空白的「：。」，按「有新进展」写。
			state = agenttext.T(loc, "notice.member.state.updated", nil)
		}
		if selfReported {
			state += agenttext.T(loc, "notice.member.state.self_reported_suffix", nil)
		}
		if row.Merged > 1 {
			state += agenttext.T(loc, "notice.member.merged_suffix", agenttext.P{"count": row.Merged})
		}
		lines = append(lines, agenttext.T(loc, "notice.member.line", agenttext.P{"name": title, "state": state}))
		if extra, ok := d[memberTimerExhaustedExtra].(map[string]any); ok {
			lines = append(lines, agenttext.T(loc, "notice.member.line", agenttext.P{"name": title, "state": timerExhaustedState(loc, extra)}))
		}
		if first == 0 || row.Event.Cursor < first {
			first = row.Event.Cursor
		}
	}
	lines = append(lines, hnDigestLines(loc, counts, items)...)
	if n := counts["lane_pushed"]; n > 0 {
		lines = append(lines, agenttext.T(loc, "notice.member.digest_lane_pushed", agenttext.P{"count": n}))
	}
	if n := counts["lane_ci"]; n > 0 {
		lines = append(lines, agenttext.T(loc, "notice.member.digest_lane_ci", agenttext.P{"count": n, "failed": counts["lane_ci_failed"]}))
	}
	cursor := uint64(0)
	if first > 0 {
		cursor = first - 1
	}
	refs = append(refs, wire.NoticeRef{Kind: wire.NoticeRefEventCursor, ID: strconv.FormatUint(cursor, 10)})
	return noticeText{Body: strings.Join(lines, "\n"), Refs: mergeNoticeRefs(refs)}
}

// memberNoticeDrop 把一条不再送的提醒落定（对象不在了、过期了、关掉了）。事件本身仍可经 list_member_events 查到。
func (a *App) memberNoticeDrop(ctx context.Context, row memberNoticeRow, status string) error {
	return a.markMemberNotice(ctx, row, status)
}

func (a *App) dispatchMemberNotices(ctx context.Context) error {
	a.memberQueue.routeMu.Lock()
	defer a.memberQueue.routeMu.Unlock()
	// A task prompt failure belongs to that request, not the global notice loop.
	a.dispatchPendingTaskPrompts(ctx)
	if err := a.collectMemberNotices(ctx); err != nil {
		return err
	}
	rows, err := a.pendingMemberNotices(ctx)
	if err != nil {
		return err
	}
	groups, actionHosts, err := a.groupMemberNotices(ctx, rows)
	if err != nil {
		return err
	}
	for recipient, group := range groups {
		if err := a.dispatchMemberNoticeGroup(ctx, recipient, group, actionHosts[recipient]); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) groupMemberNotices(ctx context.Context, rows []memberNoticeRow) (map[string][]memberNoticeRow, map[string]bool, error) {
	groups := map[string][]memberNoticeRow{}
	actionHosts := map[string]bool{}
	// 挂在行动名下、真正留下来的行（过了过期 / 开关 / 例行等检查才算）；上限只对它们计数，最后统一裁。
	heldKept := map[string][]memberNoticeRow{}
	for _, row := range rows {
		// 用户在行动概览里的动静（action.user_update）：成员位置不是会话，单独判（action_overview_service.go）。
		if _, isUpdate := parseUpdateMember(row.Member); isUpdate {
			if row.Status == "failed" {
				continue
			}
			disposition, err := a.classifyUpdateRow(ctx, row)
			if err != nil {
				return nil, nil, err
			}
			switch disposition {
			case "held":
				heldKept[row.Recipient] = append(heldKept[row.Recipient], row)
			case "group":
				groups[row.Recipient] = append(groups[row.Recipient], row)
			}
			continue
		}
		child, haveChild := a.sessions.Get(row.Member)
		recipient, known := a.noticeRecipientOf(row)
		if !known {
			if err := a.memberNoticeDrop(ctx, row, "member_gone"); err != nil {
				return nil, nil, err
			}
			continue
		}
		if row.Status == "failed" && recipient == row.Recipient {
			continue // preserve existing failure policy unless assignment changed
		}
		// 送前复核：只看此刻的事实。已经不成立的（交审已裁定、成员已结束、已经不等了、又开始了新一轮）落定，不送。
		if reason := a.memberNoticeStale(ctx, row, child, haveChild); reason != "" {
			a.hnTrace(row, "stale_"+reason)
			if err := a.markMemberNotice(ctx, row, "superseded"); err != nil {
				return nil, nil, err
			}
			continue
		}
		if recipient != row.Recipient {
			if err := a.rerouteChangedMemberNotice(ctx, row, recipient); err != nil {
				return nil, nil, err
			}
			continue
		}
		maxAge := memberNoticeMaxAge
		if isHoldRecipient(row.Recipient) {
			maxAge = heldNoticeMaxAge
		}
		actionHost := false
		if task, ok := a.noticeTaskOf(row, child, haveChild); ok {
			actionHost = task.MainSessionID == recipient && row.Member != recipient
		}
		if a.memberQueue.hnHostBusyHeld(row.Recipient) {
			maxAge = hnBusyNoticeMaxAge // 主持一直忙着：提醒攒着，等它忙完再送，不能因为过了半小时就悄悄丢掉
		}
		if !(actionHost && row.Status == "busy") && !row.Event.CreatedAt.IsZero() && time.Since(row.Event.CreatedAt) > maxAge {
			if err := a.memberNoticeDrop(ctx, row, "expired"); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !a.dispatchNotify.enabled(child.ID) {
			if err := a.memberNoticeDrop(ctx, row, "disabled"); err != nil {
				return nil, nil, err
			}
			continue
		}
		prefs, err := a.memberPrefs.get(ctx, row.Owner, child.TaskID)
		if err != nil {
			return nil, nil, err
		}
		// 例行事件（后台仍在跑、进展、恢复、已被声明覆盖的一轮结束）只入事件流，不打扰派发者。
		class, _ := sessiontools.ClassifyEvent(row.Event.Kind, eventDetail(row.Event))
		if class == sessiontools.ClassRoutine {
			if err := a.markMemberNotice(ctx, row, "routine"); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !memberRowAllowed(prefs, row.Event) {
			if err := a.markMemberNotice(ctx, row, "disabled"); err != nil {
				return nil, nil, err
			}
			continue
		}
		a.memberQueue.noteState(row.Member, row.Event.Cursor, "pending")
		// 合并去抖：不需要派发者马上处理的静 3 秒并成一条；报错停下对谁都先静，打断成员时新一轮稍后才开，立刻送会误报。
		if (isTurnErrorEvent(row.Event) || !actionHost && class != sessiontools.ClassDispatcher) && !row.Event.CreatedAt.IsZero() && time.Since(row.Event.CreatedAt) < memberNoticeDebounce {
			a.hnTrace(row, "skip_debounce")
			continue
		}
		// 没人主持的代号行动：提醒挂在行动名下等新主对话，不当作「派发者没了」丢掉；每个行动名下最多留 heldNoticeMaxRows 条，
		// 超出的从最旧的丢（事件本身仍在事件日志里，list_member_events 查得到）。
		if isHoldRecipient(recipient) {
			a.hnTrace(row, "held_no_host")
			heldKept[recipient] = append(heldKept[recipient], row)
			continue
		}
		if target, ok := a.sessions.Get(recipient); ok && reconcileAbsentRecoverable(target, a.sessions.now()) {
			a.hnTrace(row, "skip_absent_recoverable")
			continue // Preserve queued events until the inferred absence is confirmed.
		}
		// 派发者已结束或离线：不送、不堆积。
		if target, ok := a.sessions.Get(recipient); !ok || !target.Running || !a.hub.DaemonOnline(target.MachineID) {
			if err := a.memberNoticeDrop(ctx, row, "recipient_gone"); err != nil {
				return nil, nil, err
			}
			continue
		}
		actionHosts[recipient] = actionHosts[recipient] || actionHost
		groups[row.Recipient] = append(groups[row.Recipient], row)
	}
	for _, kept := range heldKept {
		if over := len(kept) - heldNoticeMaxRows; over > 0 {
			sort.SliceStable(kept, func(i, j int) bool { return kept[i].Event.Cursor < kept[j].Event.Cursor })
			for _, row := range kept[:over] {
				if err := a.memberNoticeDrop(ctx, row, "overflow"); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	return groups, actionHosts, nil
}

func (a *App) rerouteChangedMemberNotice(ctx context.Context, row memberNoticeRow, recipient string) error {
	// An issued frame keeps its original recipient until its receipt or
	// timeout. The next attempt is then routed using current ownership.
	q := a.memberQueue
	q.mu.Lock()
	inFlight := false
	for id, pending := range q.pending {
		for _, item := range pending {
			if item.Owner == row.Owner && item.Member == row.Member && item.Event.Cursor == row.Event.Cursor {
				if sent := q.legacySent[id]; !sent.IsZero() && time.Since(sent) < 30*time.Second {
					inFlight = true
				} else {
					delete(q.pending, id)
					delete(q.boundaries, id)
					delete(q.legacySent, id)
				}
				break
			}
		}
	}
	q.mu.Unlock()
	if inFlight {
		return nil
	}
	if recipient != "" {
		next := row
		next.Recipient = recipient
		if (isHoldRecipient(row.Recipient) || row.Status == "busy") && !isHoldRecipient(recipient) {
			// An unavailable or busy former host already consumed the original delivery window.
			next.Event.CreatedAt = time.Now().UTC()
		}
		return a.rerouteMemberNotice(ctx, row, next)
	}
	return a.markMemberNotice(ctx, row, "superseded")
}

func (a *App) memberNoticeTarget(recipient string, group []memberNoticeRow) (Session, string, bool) {
	target, ok := a.sessions.Get(recipient)
	if !ok || !target.Running || !attendedSession(target) {
		a.hnTraceGroup(group, "skip_recipient_unattended")
		return Session{}, "", false
	}
	owner := group[0].Owner
	if !a.activeSessionExecutionAllowed(owner, recipient, "member.notice") || !a.allowSessionInput(owner, target.MachineID, "") {
		a.hnTraceGroup(group, "skip_input_denied")
		return Session{}, "", false
	}
	if inputOwner, mirror := a.attaches.mirrorInputOwner(recipient); mirror && inputOwner != attachInputUser {
		a.hnTraceGroup(group, "skip_observe_only")
		return Session{}, "", false
	}
	if !a.sessionAccessibleTo(owner, recipient) || a.loopOwnerOf(target) != owner {
		a.hnTraceGroup(group, "skip_not_accessible")
		return Session{}, "", false
	}
	if _, allowed, err := a.sessionWorkspacePolicy(owner, target); err != nil || !allowed {
		a.hnTraceGroup(group, "skip_workspace_policy")
		return Session{}, "", false
	}
	return target, owner, true
}

func (a *App) dispatchMemberNoticeGroup(ctx context.Context, recipient string, group []memberNoticeRow, actionHost bool) error {
	target, owner, ok := a.memberNoticeTarget(recipient, group)
	if !ok {
		return nil
	}
	sort.Slice(group, func(i, j int) bool { return group[i].Event.Cursor < group[j].Event.Cursor })
	if len(group) > 20 {
		group = group[:20]
	}
	names := a.noticeNames()
	loc := a.agentLocaleOf(recipient)
	size, count := 0, 0
	// Stable ID for the exact batch. Both delivery paths accept at most 160 bytes.
	id := noticeBatchPrefix + recipient
	for _, row := range group {
		cursor := strconv.FormatUint(row.Event.Cursor, 10)
		size += len(memberNoticeText(loc, []memberNoticeRow{row}, names).Body)
		if size > 15000 || len(id)+1+len(cursor) > 160 {
			break
		}
		id += ":" + cursor
		count++
	}
	if count == 0 {
		return nil
	}
	group = group[:count]
	urgent := false
	for _, row := range group {
		// 需要派发者的、会话的显式声明、结束与严重事件不受普通间隔限制；普通间隔只节制「这一轮停下」这类。
		class, severity := sessiontools.ClassifyEvent(row.Event.Kind, eventDetail(row.Event))
		urgent = urgent || class == sessiontools.ClassDispatcher || row.Event.Kind == sessiontools.EventSessionEnded || row.Event.Kind == sessiontools.EventActionUserUpdate ||
			row.Event.Kind == sessiontools.EventSessionStatus || severity == sessiontools.SeverityAlert
	}
	prefs, err := a.memberPrefs.get(ctx, owner, target.TaskID)
	if err != nil {
		return err
	}
	q := a.memberQueue
	q.mu.Lock()
	last := q.last[recipient]
	retry := q.retry[recipient]
	q.mu.Unlock()
	if !actionHost && !urgent && time.Since(last) < time.Duration(prefs.IntervalSeconds)*time.Second {
		a.hnTraceGroup(group, "skip_interval")
		return nil
	}
	if time.Now().Before(retry.next) {
		a.hnTraceGroup(group, "skip_backoff")
		return nil
	}
	if !a.hub.DaemonSupportsMemberEvents(target.MachineID) || !a.hub.DaemonSupportsTermDeliver(target.MachineID) {
		for _, row := range group {
			if err := a.markMemberNotice(ctx, row, "outdated"); err != nil {
				return err
			}
		}
		return nil
	}
	q.mu.Lock()
	awaitingReceipt := false
	gaveUpID := ""
	var gaveUpRows []memberNoticeRow
	for pendingID, pendingRows := range q.pending {
		if len(pendingRows) == 0 || pendingRows[0].Recipient != recipient {
			continue
		}
		sent := q.legacySent[pendingID]
		if !sent.IsZero() && time.Since(sent) < 30*time.Second {
			awaitingReceipt = true
			break
		}
		turn := q.boundaries[pendingID].Generation
		sameTurn := turn != "" && turn == target.PhaseGeneration && target.Phase == wire.PhaseTurnRunning
		if sameTurn && isACPSession(target) {
			awaitingReceipt = true
			break
		}
		r := q.retry[recipient]
		if r.batch != "" && r.batch != pendingID {
			delete(q.retry, recipient)
			r = memberNoticeRetry{}
		}
		if !sent.IsZero() {
			// 30 秒没有回执：这次发送只在这里计一次，按实际在途批次记。
			r.batch = pendingID
			r.tries++
			q.retry[recipient] = r
			delete(q.legacySent, pendingID)
		} else if r.batch == "" && r.tries > 0 {
			r.batch = pendingID
			q.retry[recipient] = r
		}
		if r.batch == pendingID && r.tries >= memberNoticeMaxTries {
			gaveUpID, gaveUpRows = pendingID, pendingRows
			break
		}
		if sameTurn {
			// Retry the same batch after a missing receipt, even if a member
			// produced a newer event while its reminder was in flight.
			id, group = pendingID, pendingRows
			break
		}
		// Receipt loss is not proof that input was rejected. Keep the issued
		// generation valid for a late real completion; never synthesize cancellation.
		delete(q.pending, pendingID)
		delete(q.boundaries, pendingID)
	}
	if gaveUpID == "" && !awaitingReceipt {
		if r := q.retry[recipient]; r.tries >= memberNoticeMaxTries && (r.batch == "" || r.batch == id) {
			gaveUpID, gaveUpRows = id, group
		}
	}
	if gaveUpID != "" {
		// 在途批次到顶：只收口这一批，不替收件对话结束那一轮。
		delete(q.retry, recipient)
		if issued := q.issued[recipient]; issued != nil && issued.id == gaveUpID {
			delete(q.issued, recipient)
		}
		delete(q.pending, gaveUpID)
		delete(q.boundaries, gaveUpID)
		delete(q.legacySent, gaveUpID)
		q.noteSettledLocked(gaveUpID, "failed")
	}
	boundary, exists := q.boundaries[id]
	q.mu.Unlock()
	if gaveUpID != "" {
		for _, row := range gaveUpRows {
			if err := a.markMemberNotice(ctx, row, "gave_up"); err != nil {
				return err
			}
		}
		if gaveUpID == id {
			return nil
		}
	}
	if awaitingReceipt {
		return nil
	}
	return a.sendMemberNoticeBatch(ctx, target, owner, recipient, group, id, actionHost, boundary, exists)
}

func (a *App) sendMemberNoticeBatch(ctx context.Context, target Session, owner, recipient string, group []memberNoticeRow, id string, actionHost bool, boundary turnStartBoundary, exists bool) error {
	// 主持正在一轮里：要紧的（交审、停下等人、异常结束、CI 失败）用「立即发送」并进这一轮；
	// 其余、或这台电脑 / 这种对话接不了并入的，等主持这一轮做完再送。
	interject := false
	for _, row := range group {
		interject = interject || memberNoticeInterjects(row.Event)
	}
	canJoin := !isACPSession(target) && a.hub.DaemonSupportsTermDeliverJoin(target.MachineID)
	joinable := canJoin && (!actionHost || interject) && target.Phase == wire.PhaseTurnRunning && target.PhaseGeneration != ""
	idle := turnStartBlockedReason(target, false) == turnStartOK
	hostBusy := actionHost && !exists && target.Phase == wire.PhaseTurnRunning && !(interject && canJoin)
	if hostBusy || !exists && !idle && !joinable {
		a.memberQueue.hnMarkHostBusy(recipient)
		a.hnTraceGroup(group, "skip_turn_not_started")
		if actionHost && target.Phase == wire.PhaseTurnRunning {
			for _, row := range group {
				if row.Status == "pending" {
					if err := a.markMemberNotice(ctx, row, "busy"); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	names := a.noticeNames()
	loc := a.agentLocaleOf(recipient)
	entries := make([]wire.MemberNoticeEntry, 0, len(group))
	for _, row := range group {
		entries = append(entries, wire.MemberNoticeEntry{ID: recipient + ":" + strconv.FormatUint(row.Event.Cursor, 10), Text: memberNoticeText(loc, []memberNoticeRow{row}, names).Body})
	}
	notice, entries := a.actionDigestNotice(ctx, owner, recipient, memberNoticeText(loc, group, names), entries)
	a.memberQueue.mu.Lock()
	if issued := a.memberQueue.issued[recipient]; issued != nil && issued.id == id {
		notice, entries = issued.notice, issued.entries // 同一个编号重送，正文不变。
	}
	a.memberQueue.mu.Unlock()
	next := &issuedNotice{id: id, rows: group, notice: notice, entries: entries}
	if asked, err := a.confirmIssuedNotice(ctx, target, next, joinable, idle); err != nil {
		a.log.Warn("relay: 成员提醒的编号查不到，这一轮先不发", zap.String("recipient", recipient), zap.Error(err))
		return nil
	} else if asked {
		return nil
	}
	// 先落库再发（NT I2）：编号记不下来，这一轮就不发；提醒仍在队列里，等下一轮重来。
	// 放在登记在途批次和起新一轮之前，失败时没有任何要回滚的状态。
	if err := a.noticeRefs.put(ctx, noticeRefRecord{Owner: owner, SessionID: recipient, NoticeID: id, Source: noticeSourceMember, Summary: noticeSummaryOf(notice.Body), Refs: notice.Refs}); err != nil {
		a.log.Warn("relay: 成员提醒的编号没能落库，这一轮先不发", zap.String("recipient", recipient), zap.Error(err))
		return nil
	}
	// 普通派发的提醒可以并入当前轮；代号会话的主持只并入要紧的，其余在它轮末另起一轮处理。
	join, joinGeneration := false, ""
	joinCurrent := func() bool {
		if (actionHost && !interject) || !canJoin {
			return false
		}
		cur, ok := a.sessions.Get(recipient)
		if !ok || !cur.Running || cur.Phase != wire.PhaseTurnRunning || cur.PhaseGeneration == "" {
			return false
		}
		join, joinGeneration = true, cur.PhaseGeneration
		return true
	}
	if !exists {
		var started bool
		if idle {
			boundary, started = a.prepareTurnStarted(recipient)
		}
		if !started && joinCurrent() {
			boundary, started = turnStartBoundary{}, true
		}
		if !started {
			if idle {
				q := a.memberQueue
				q.mu.Lock()
				if q.registered == nil {
					q.registered = map[string]struct{}{}
				}
				q.registered[id] = struct{}{}
				q.mu.Unlock()
				q.hnMarkHostBusy(recipient) // 开不了新一轮＝它这一轮还没结束：提醒攒着，不按普通过期丢
			}
			a.hnTraceGroup(group, "skip_turn_not_started")
			return nil
		}
	}
	next.generation, next.join = boundary.Generation, join
	if join {
		next.generation = joinGeneration
	}
	generation := next.generation
	q := a.memberQueue
	q.mu.Lock()
	delete(q.registered, id)
	if r, ok := q.retry[recipient]; ok {
		old := q.issued[recipient]
		if r.batch != "" && r.batch != id || old != nil && old.id != id {
			delete(q.retry, recipient)
		}
	}
	q.pending[id] = group
	q.boundaries[id] = boundary
	if q.legacySent == nil {
		q.legacySent = map[string]time.Time{}
	}
	q.legacySent[id] = time.Now()
	q.issued[recipient] = next
	q.mu.Unlock()
	frame, err := a.memberNoticeFrame(target, next, generation, join)
	if err == nil && a.hub.SendToDaemon(target.MachineID, frame) {
		a.hnTraceGroup(group, "sent")
	} else {
		a.settleMemberNoticeReceipt(target, id, generation, "failed")
	}
	return nil
}

func (a *App) noteMemberNoticeReceipt(machineID string, ev wire.MemberNoticeReceipt) {
	var seen []memberNoticeRow
	turn := ev.Generation
	defer func() { a.recordNoticeReceived(ev.SessionID, turn, seen) }() // 在 routeMu 放开之后落库
	a.memberQueue.routeMu.Lock()
	defer a.memberQueue.routeMu.Unlock()
	target, ok := a.daemonSessionForEvent(machineID, ev.SessionID, wire.TypeMemberNoticeReceipt)
	if !ok {
		return
	}
	switch ev.Status {
	case "injected", "busy", "draft", "unknown_screen", "ended", "failed", "unconfirmed":
		seen, turn = a.settleMemberNoticeReceipt(target, ev.NoticeID, ev.Generation, ev.Status)
	default:
		return
	}
}

func (a *App) noteACPMemberNoticeReceipt(target Session, ev wire.TermDelivered) {
	var status string
	switch ev.Outcome {
	case wire.DeliverWritten, wire.DeliverDelivered:
		status = "injected"
	case wire.DeliverNotConfirmed:
		status = "unconfirmed"
	case wire.DeliverFailed:
		status = "failed"
		if ev.Reason == "ended" {
			status = "ended"
		}
	default:
		return
	}
	var seen []memberNoticeRow
	turn := ev.Generation
	defer func() { a.recordNoticeReceived(target.ID, turn, seen) }()
	a.memberQueue.routeMu.Lock()
	defer a.memberQueue.routeMu.Unlock()
	// 确认帧查过账本未命中会走到 0-deadline 超时，只此刻算没写过；空轮次的未送出/升级中只说明没确认，保持确认态。
	if status == "failed" && ev.Generation == "" && a.memberQueue.confirmingNotice(target.ID, ev.DeliveryID) {
		switch ev.Reason {
		case "timeout":
			status = "busy"
		case wire.DeliverReasonNotSent, wire.DSRErrorDaemonUpgrading:
			return
		}
	}
	seen, turn = a.settleMemberNoticeReceipt(target, ev.DeliveryID, ev.Generation, status)
}

// settleMemberNoticeReceipt runs with routeMu held. 返回已送到的行和它们落在哪一轮，由调用方放开锁后记录。
func (a *App) settleMemberNoticeReceipt(target Session, noticeID, generation, receiptStatus string) ([]memberNoticeRow, string) {
	q := a.memberQueue
	q.mu.Lock()
	rows := q.pending[noticeID]
	boundary := q.boundaries[noticeID]
	if len(rows) == 0 || rows[0].Recipient != target.ID || boundary.Generation != "" && generation != boundary.Generation {
		q.mu.Unlock()
		return nil, generation
	}
	issued := q.issued[target.ID]
	if issued != nil && issued.id != noticeID {
		issued = nil
	}
	unwritten := receiptStatus == "busy" || receiptStatus == "draft" || receiptStatus == "unknown_screen"
	confirming := issued != nil && issued.confirming
	if confirming && unwritten && generation != "" {
		q.mu.Unlock() // 更早那次发送的回执晚到了，不是这次确认的答复。
		return nil, generation
	}
	delete(q.pending, noticeID)
	delete(q.boundaries, noticeID)
	delete(q.legacySent, noticeID)
	switch {
	case issued == nil:
	case unwritten:
		// 并进去之后回忙：钩子随后可能取走，下次开轮前还得再问。
		issued.unwritten, issued.confirming = confirming || !issued.join || receiptStatus != "busy", false
	default:
		delete(q.issued, target.ID)
	}
	if confirming {
		if issued.generation != "" {
			generation = issued.generation
		}
		if receiptStatus == "busy" { // 只是「可以写」，不算一次没送进去。
			q.mu.Unlock()
			a.kickSA("member.notices")
			return nil, generation
		}
	}
	q.noteSettledLocked(noticeID, receiptStatus)
	if receiptStatus == "injected" {
		q.last[target.ID] = time.Now()
	}
	q.noteAttemptLocked(target.ID, noticeID, receiptStatus)
	q.mu.Unlock()
	if receiptStatus != "injected" && boundary.Generation != "" {
		unlock := a.lockSessionLifecycle(target.ID)
		current, _ := a.sessions.Get(target.ID)
		if current.Phase == wire.PhaseTurnRunning && current.PhaseGeneration == boundary.Generation && a.validateTurnGeneration(target.ID, boundary.Generation) {
			switch receiptStatus {
			case "busy", "draft", "unknown_screen":
				a.cancelTurnStartedWith(boundary, "relay_input_deferred", agenttext.T(a.agentLocaleOf(target.ID), "notice.member.delivery_deferred", nil))
			case "unconfirmed":
				a.cancelTurnStartedWith(boundary, turnInputUnconfirmedCode, agenttext.T(a.agentLocaleOf(target.ID), "notice.member.delivery_unconfirmed", nil))
			default:
				a.cancelTurnStarted(boundary)
			}
		}
		unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, row := range rows {
		status := receiptStatus
		if status != "injected" {
			if to, known := a.noticeRecipientOf(row); known && to != row.Recipient {
				status = "pending"
			}
		}
		if err := a.markMemberNotice(ctx, row, status); err != nil {
			a.log.Warn("member notice receipt persistence failed", zap.Error(err))
		}
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: rows[0].Owner, MachineID: target.MachineID, SessionID: target.ID, Result: receiptStatus, Detail: "source=member_events"})
	if receiptStatus == "injected" {
		a.advanceNoticeCursorFor(target, rows)
		a.markUpdateRepliesDelivered(rows)
		return rows, generation
	}
	return nil, generation
}
func (a *App) runMemberNotices(ctx context.Context) {
	a.startSAJobs(ctx, "member.notices")
}

// noteAttemptLocked 记一次投递尝试的结果：送进去了就清零；派发者忙 / 有草稿 / 认不出屏幕就退避。
func (q *memberNoticeQueue) noteAttemptLocked(recipient, noticeID, status string) {
	if q.retry == nil {
		q.retry = map[string]memberNoticeRetry{}
	}
	q.hnNoteReceiptLocked(recipient, status)
	switch status {
	case "busy", "draft", "unknown_screen", "outdated":
		r := q.retry[recipient]
		if r.batch != "" && r.batch != noticeID {
			r = memberNoticeRetry{}
		}
		r.batch = noticeID
		if hnCountsTowardGiveUp(status) {
			r.tries++
		} else {
			r.waits++
		}
		backoff := time.Duration(1<<min(r.tries+r.waits, 5)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		r.next = time.Now().Add(backoff)
		q.retry[recipient] = r
	default:
		delete(q.retry, recipient)
	}
}

func isTurnErrorEvent(ev AgentEvent) bool { return eventDetail(ev)["source"] == turnErrorSource }

// memberRowAllowed：这一行按行动的通知设置送不送。报错停下也是一轮结束，「一轮结束」「状态声明」任一开着就送。
func memberRowAllowed(p memberEventPrefs, ev AgentEvent) bool {
	return memberPrefsAllow(p, ev.Kind) || eventDetail(ev)[memberTimerExhaustedExtra] != nil ||
		isTurnErrorEvent(ev) && memberPrefsAllow(p, sessiontools.EventSessionIdle)
}

// memberPrefsAllow：任务设置里勾掉的类型不推；设置早于某个类型出现时（例如 的 session.status），
// 新类型按默认开启——不能因为旧设置里没有它就悄悄不送。
func memberPrefsAllow(p memberEventPrefs, kind string) bool {
	// 成员等主持、协理路的推送与检查结论不在可勾选的类型里：它们是点名送给收件人的，偏好管不着。
	// 定时器次数用完的兜底通知同样点名送给派发者：默认开启，历史已保存的偏好里没有它也照收（派发通知总开关照常生效）。
	if kind == sessiontools.EventMemberWaitingHost || kind == sessiontools.EventSessionTimerExhausted || isLaneEvent(kind) {
		return true
	}
	for _, k := range p.Events {
		if k == kind {
			return true
		}
	}
	switch kind {
	case sessiontools.EventSessionIdle, sessiontools.EventSessionWaiting, sessiontools.EventSessionStalled, sessiontools.EventSessionStalledByModel, sessiontools.EventSessionEnded, sessiontools.EventSessionResumed:
		return false
	}
	return !p.explicit(kind)
}

// modelStopNoticeText 给派出方解释停下的原因；不向它暴露内部码。
func modelStopNoticeText(loc agenttext.Locale, detail map[string]any) string {
	str := func(m map[string]any, key string) string { v, _ := m[key].(string); return v }
	auto, _ := detail["autoContinue"].(map[string]any)
	switch str(detail, "class") {
	case "general":
		code := str(detail, "code")
		name := str(detail, "title")
		if code == wire.ModelStopCodeLogin {
			return agenttext.T(loc, "notice.model_stop.login", agenttext.P{"name": name})
		}
		if code == wire.ModelStopCodeQuota {
			if str(detail, "limit") == "rate" {
				return agenttext.T(loc, "notice.model_stop.quota_rate", agenttext.P{"name": name})
			}
			if resumeAt, err := time.Parse(time.RFC3339, str(detail, "resumeAt")); err == nil {
				return agenttext.T(loc, "notice.model_stop.quota_reset", agenttext.P{"name": name, "time": resumeAt.UTC().Format("2006-01-02 15:04 UTC")})
			}
		}
		reasonKey := map[string]string{"capacity": "notice.model_stop.reason.capacity", "quota": "notice.model_stop.reason.quota", "account": "notice.model_stop.reason.account"}[code]
		if reasonKey == "" {
			reasonKey = "notice.model_stop.reason.unavailable"
		}
		return agenttext.T(loc, "notice.model_stop.general", agenttext.P{"reason": agenttext.T(loc, reasonKey, nil)})
	case "transient":
		if str(auto, "suppressed") == "not_confirmed" {
			return agenttext.T(loc, "notice.model_stop.transient_unconfirmed", nil)
		}
		if str(auto, "state") == "scheduled" {
			if at, err := time.Parse(time.RFC3339Nano, str(auto, "nextAt")); err == nil {
				seconds := int(time.Until(at).Seconds())
				if seconds < 0 {
					seconds = 0
				}
				return agenttext.T(loc, "notice.model_stop.transient_scheduled", agenttext.P{"seconds": seconds})
			}
			return agenttext.T(loc, "notice.model_stop.transient_scheduled_soon", nil)
		}
		reasonKey := map[string]string{
			"watched":        "notice.model_stop.continue_reason.watched",
			"breaker":        "notice.model_stop.continue_reason.breaker",
			"limit":          "notice.model_stop.continue_reason.limit",
			"not_confirmed":  "notice.model_stop.continue_reason.not_confirmed",
			"waiting_draft":  "notice.model_stop.continue_reason.waiting_draft",
			"draft":          "notice.model_stop.continue_reason.draft",
			"waiting_answer": "notice.model_stop.continue_reason.waiting_answer",
			"waiting":        "notice.model_stop.continue_reason.waiting",
			"unsupported":    "notice.model_stop.continue_reason.unsupported",
			"vendor":         "notice.model_stop.continue_reason.vendor",
		}[str(auto, "suppressed")]
		if reasonKey == "" {
			reasonKey = "notice.model_stop.continue_reason.unknown"
		}
		return agenttext.T(loc, "notice.model_stop.transient_no_continue", agenttext.P{"reason": agenttext.T(loc, reasonKey, nil)})
	case "needs_action":
		if str(detail, "code") == "context" {
			return agenttext.T(loc, "notice.model_stop.context", nil)
		}
		return agenttext.T(loc, "notice.model_stop.needs_action", nil)
	default:
		summary := textx.SanitizeForNotify(str(detail, "excerpt"), 120)
		if summary != "" {
			return agenttext.T(loc, "notice.model_stop.unknown_excerpt", agenttext.P{"excerpt": summary})
		}
		return agenttext.T(loc, "notice.model_stop.unknown", nil)
	}
}

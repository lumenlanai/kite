package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/cache"
)

// memberWaitingHostPayload is shared with the notification center.
type memberWaitingHostPayload struct {
	NoticeKind     string `json:"noticeKind"`
	ActionID       string `json:"actionId"`
	ActionCodename string `json:"actionCodename"`
	LaneKey        string `json:"laneKey"`
	Subject        string `json:"subject"`
	WaitedMinutes  int    `json:"waitedMinutes"`
}

const memberWaitingAfter = 10 * time.Minute
const memberWaitingWindow = 6 * time.Hour

// memberWaitingSeenAfter：主持已经看到（提醒送到、其后做完过一轮）的，多等到这时仍没处理才催。
const memberWaitingSeenAfter = time.Hour

type memberWaitingCacheKey struct {
	Owner, Notice string
}
type memberWaitingCacheSeed struct{}

func newMemberWaitingHostCache(r *cache.Registry) *cache.External[memberWaitingCacheKey, time.Time] {
	return cache.NewExternal(r, cache.ExternalSpec[memberWaitingCacheKey, time.Time]{
		Name: "action.member_waiting_host.done", Source: "action.member_waiting_host.delivery",
		TTL: memberWaitingWindow, MaxStale: memberWaitingWindow, MaxEntries: 4096,
		Owner: func(k memberWaitingCacheKey) string { return k.Owner },
		Load: func(ctx context.Context, _ memberWaitingCacheKey) (time.Time, bool, error) {
			at, ok := ctx.Value(memberWaitingCacheSeed{}).(time.Time)
			return at, ok, nil
		},
	})
}

// eventNoticeReceived 是内部记录：一条成员提醒已送到收件对话（SessionID 是收件对话，cursor 是送到的那条事件）。
// 它不是成员事件（isMemberEvent 不认它），直接追加进事件日志，不叫醒任何人。
const eventNoticeReceived = "relay.notice_received"

// recordNoticeReceived 在回执之后旁路记下送到了哪几条；写失败只记日志。同一对话同一游标只记一次。
func (a *App) recordNoticeReceived(sessionID, generation string, rows []memberNoticeRow) {
	if a.agentEvents == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, row := range rows {
		cursor := row.Event.Cursor
		ev := AgentEvent{Owner: row.Owner, Kind: eventNoticeReceived, SessionID: sessionID, Payload: jsonx.Must(map[string]any{"cursor": cursor, "generation": generation})}
		if _, _, err := a.agentEvents.AppendAgentEvent(ctx, ev, "seen:"+sessionID+":"+strconv.FormatUint(cursor, 10)); err != nil {
			a.log.Warn("relay: 记录提醒送达失败", zap.String("recipient", sessionID), zap.Uint64("cursor", cursor), zap.Error(err))
		}
	}
}

// noticeSeen：这条事件的提醒已送到该对话，且该对话做完过一轮——要么就是回执带的那一轮（轮末可能比送达记录先落库，
// 只要求在提醒对应的事件之后），要么是送达记录之后的任意一轮。查不到一律按没看到。
// 上一轮的结束晚到、落在记录之后会被误认，后果只是推迟到 60 分钟才催。
func (a *App) noticeSeen(ctx context.Context, owner, sessionID string, cursor uint64) bool {
	q := AgentEventQuery{Owner: owner, SessionIDs: []string{sessionID}, Kinds: []string{eventNoticeReceived}, After: cursor, Limit: 200}
	for {
		rows, err := a.agentEvents.ListSessionEvents(ctx, q)
		if err != nil {
			return false
		}
		for _, r := range rows {
			d := eventDetail(r)
			if got, _ := d["cursor"].(float64); uint64(got) != cursor {
				continue
			}
			generation, _ := d["generation"].(string)
			ends := AgentEventQuery{Owner: owner, SessionIDs: q.SessionIDs, Kinds: []string{sessiontools.EventSessionIdle, sessiontools.EventSessionBackground}, After: cursor, Newest: true, Limit: 200}
			ended, err := a.agentEvents.ListSessionEvents(ctx, ends)
			return err == nil && slices.ContainsFunc(ended, func(e AgentEvent) bool {
				return e.Cursor > r.Cursor || generation != "" && eventDetail(e)["generation"] == generation
			})
		}
		if len(rows) < q.Limit {
			return false
		}
		q.After = rows[len(rows)-1].Cursor
	}
}

// memberStoppedAsking：内存里的自述丢了（relay 重启、成员开了新一轮）时，判断成员是否已经不在等了：
// 它正在一轮里，或 after 之后又有了别的动静。提问那一轮自己的收尾（coveredBy，或同一 generation）不算。
func (a *App) memberStoppedAsking(ctx context.Context, owner, sessionID string, after uint64, generation string) (bool, error) {
	if a.turnInFlight(sessionID) {
		return true, nil
	}
	rows, err := a.agentEvents.ListSessionEvents(ctx, AgentEventQuery{Owner: owner, SessionIDs: []string{sessionID}, Kinds: []string{
		sessiontools.EventSessionStatus, sessiontools.EventSessionResumed, sessiontools.EventSessionEnded, sessiontools.EventSessionIdle, sessiontools.EventSessionBackground,
	}, After: after, Limit: 10})
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		turnEnd := r.Kind == sessiontools.EventSessionIdle || r.Kind == sessiontools.EventSessionBackground
		d := eventDetail(r)
		if !turnEnd || d["coveredBy"] == nil && (generation == "" || d["generation"] != generation) {
			return true, nil
		}
	}
	return false, nil
}

func (a *App) sweepMembersWaitingHost(ctx context.Context, now time.Time) {
	q := AgentEventWindowQuery{Kinds: []string{sessiontools.EventSubmissionRequested, sessiontools.EventSessionStatus}, From: now.Add(-memberWaitingWindow), To: now.Add(-memberWaitingAfter), Limit: 200}
	q.After.At = q.From
	for {
		rows, err := a.agentEvents.ListAgentEventsInWindow(ctx, q)
		if err != nil {
			return
		}
		for _, ev := range rows {
			d := eventDetail(ev)
			member, ok := a.sessions.Get(ev.SessionID)
			if !ok || !member.Running {
				continue
			}
			eventTaskID, _ := d["taskId"].(string)
			if eventTaskID == "" || eventTaskID != member.TaskID {
				continue
			}
			t, ok := a.taskOf(eventTaskID)
			if !ok || t.Owner != ev.Owner || !t.hasCodename() || t.EndedAt != nil || t.DeletedAt != nil {
				continue
			}
			recipient := a.memberRecipient(nil, member)
			if recipient == "" || isHoldRecipient(recipient) {
				continue
			}
			if a.turnInFlight(recipient) {
				continue
			}
			subject, ref := "", ""
			if ev.Kind == sessiontools.EventSubmissionRequested {
				ref, _ = d["submissionId"].(string)
				row, err := a.actionWorkRecord(ctx, t, "submission", ref)
				if err != nil {
					continue
				}
				var sub actionSubmission
				if json.Unmarshal(row.Data, &sub) != nil || sub.State != "submitted" || sub.ReviewMode == "direct" {
					continue
				}
				subject = "submission"
			} else {
				if !member.Running || d["state"] != sessiontools.StatusNeedsInput {
					continue
				}
				if st := a.lastStatusOf(member.ID); st == nil {
					generation, _ := d["generation"].(string)
					if stopped, err := a.memberStoppedAsking(ctx, ev.Owner, member.ID, ev.Cursor, generation); err != nil || stopped {
						continue
					}
				} else if st.State != sessiontools.StatusNeedsInput || st.Summary != d["summary"] || !a.declared.reportIsCurrent(member.ID, st.At) || st.At.Before(ev.CreatedAt) || st.At.Sub(ev.CreatedAt) > time.Second {
					continue
				}
				ref, _ = d["sourceEventId"].(string)
				if ref == "" {
					continue
				}
				subject = "needs_input"
			}
			key := memberWaitingCacheKey{Owner: t.Owner, Notice: memberWaitingKey(t.ID, subject, ref)}
			if _, done, err := a.memberWaitingDone.Get(ctx, key); done || err != nil {
				continue
			}
			if now.Sub(ev.CreatedAt) < memberWaitingSeenAfter && a.noticeSeen(ctx, t.Owner, recipient, ev.Cursor) {
				continue
			}
			if a.emitMemberWaitingHost(ctx, t, member, subject, ref, ev.CreatedAt, now) == nil {
				_, _, _ = a.memberWaitingDone.Get(context.WithValue(ctx, memberWaitingCacheSeed{}, ev.CreatedAt), key)
			}
		}
		if len(rows) < q.Limit {
			return
		}
		last := rows[len(rows)-1]
		q.After = AgentEventWindowCursor{At: last.CreatedAt, Owner: last.Owner, Cursor: last.Cursor}
	}
}

func memberWaitingKey(taskID, subject, ref string) string {
	part := "sb:"
	if subject == "needs_input" {
		part = "ni:"
	}
	return "member_waiting:" + taskID + ":" + part + ref
}

func (a *App) emitMemberWaitingHost(ctx context.Context, t AgentTask, member Session, subject, ref string, since, now time.Time) error {
	recipient := a.memberRecipient(nil, member)
	locale := a.agentLocaleOf(recipient)
	n := int(now.Sub(since) / time.Minute)
	params := agenttext.P{"action": t.Codename, "lane": member.TaskLane, "n": strconv.Itoa(n)}
	detail := map[string]any{"taskId": t.ID, "laneKey": member.TaskLane, "subject": subject, "waitingSince": since.UTC().Format(time.RFC3339), "waitedMinutes": n, "summary": agenttext.T(locale, "action.member_waiting.summary."+subject, params), "v": 1}
	if subject == "submission" {
		detail["submissionId"] = ref
	}
	key := memberWaitingKey(t.ID, subject, ref)
	if err := a.storeLoopEventContext(ctx, t.Owner, sessiontools.EventMemberWaitingHost, &member, "", "", detail, key); err != nil {
		return err
	}
	if !a.notifyEnabled() {
		return nil
	}
	payload := memberWaitingHostPayload{NoticeKind: "member_waiting_host", ActionID: t.ID, ActionCodename: t.Codename, LaneKey: member.TaskLane, Subject: subject, WaitedMinutes: n}
	_, _, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: t.Owner, Type: notify.TypeAgentNotice, Category: notify.CategorySession, Title: agenttext.T(locale, "action.member_waiting.title", nil), Body: agenttext.T(locale, "action.member_waiting.body."+subject, params), Payload: jsonx.Must(payload), DedupeKey: key})
	return err
}

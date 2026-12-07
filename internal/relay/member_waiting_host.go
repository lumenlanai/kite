package relay

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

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
			recipient := a.memberRecipient(member)
			if recipient == "" || isHoldRecipient(recipient) {
				continue
			}
			if a.agentEventWaiters.waitingNow(t.Owner, recipient, member.ID) || a.turnInFlight(recipient) {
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
				st := a.lastStatusOf(member.ID)
				if st == nil || st.State != sessiontools.StatusNeedsInput || st.Summary != d["summary"] || !a.declared.reportIsCurrent(member.ID, st.At) || st.At.Before(ev.CreatedAt) || st.At.Sub(ev.CreatedAt) > time.Second {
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
	recipient := a.memberRecipient(member)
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

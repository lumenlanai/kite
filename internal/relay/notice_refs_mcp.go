package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// notice_refs_mcp.go —— get_notice_refs：按通知取编号（NT 设计）。
//
// 云鸢送进对话的提醒和答复，正文不带编号。智能体要编号时调这个：只回调用方这个对话自己的记录，最新的在最前。
// 它也是「用户本人答复」的凭据：来源是 decision / decision_forward 的记录只由 relay 的决策送达路径写入，
// 清单里能找到对应的一条，才是云鸢转达的用户本人答复。

type noticeRefViewRef struct {
	Kind     string   `json:"kind"`
	ID       string   `json:"id"`
	Label    string   `json:"label,omitempty"`
	Parent   string   `json:"parent,omitempty"`
	ReadWith []string `json:"readWith,omitempty"`
}

type noticeRefView struct {
	NoticeID string             `json:"noticeId"`
	At       string             `json:"at"`
	Source   string             `json:"source"`
	Summary  string             `json:"summary"`
	Delivery string             `json:"delivery"`
	Refs     []noticeRefViewRef `json:"refs"`
}

type noticeRefsReply struct {
	Notices []noticeRefView `json:"notices"`
	Next    string          `json:"next,omitempty"`
}

func (a *App) getNoticeRefs(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	sid := callerSessionOf(c)
	if sid == "" {
		return nil, errors.New("session_only")
	}
	var p struct {
		Limit    int    `json:"limit"`
		Before   string `json:"before"`
		NoticeID string `json:"noticeId"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.Limit < 0 || p.Limit > sessiontools.NoticeRefsMaxLimit || len(p.Before) > 128 || len(p.NoticeID) > 1024 {
		return nil, errInvalidArguments
	}
	if a.noticeRefs == nil {
		return nil, errors.New("request_unavailable")
	}
	// 归属：调用方对话本身要在它账号名下；记录再按 owner 和对话双重限定（NT I4）。
	if s, ok := a.sessions.Get(sid); !ok || !a.sessionAccessibleTo(c.Owner, s.ID) {
		return nil, errors.New("not_found")
	}
	var recs []noticeRefRecord
	next := ""
	if p.NoticeID != "" {
		rec, found, err := a.noticeRefs.get(ctx, c.Owner, sid, p.NoticeID)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if !found {
			return nil, errors.New("not_found") // 别人的、已清理的、不存在的一律同一个码，不区分
		}
		recs = []noticeRefRecord{rec}
	} else {
		limit := p.Limit
		if limit == 0 {
			limit = sessiontools.NoticeRefsDefaultLimit
		}
		page, more, err := a.noticeRefs.recent(ctx, c.Owner, sid, limit, p.Before)
		if errors.Is(err, errNoticeRefsPage) {
			return nil, errInvalidArguments
		}
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		recs = page
		if more && len(page) > 0 {
			next = noticePageToken(page[len(page)-1])
		}
	}
	out := noticeRefsReply{Notices: make([]noticeRefView, 0, len(recs)), Next: next}
	for _, r := range recs {
		out.Notices = append(out.Notices, a.noticeRefView(ctx, r))
	}
	return out, nil
}

func (a *App) noticeRefView(ctx context.Context, r noticeRefRecord) noticeRefView {
	v := noticeRefView{
		NoticeID: r.NoticeID, At: r.CreatedAt.UTC().Format(time.RFC3339Nano), Source: r.Source, Summary: r.Summary,
		Delivery: a.noticeDelivery(ctx, r), Refs: make([]noticeRefViewRef, 0, len(r.Refs)),
	}
	for _, ref := range r.Refs {
		v.Refs = append(v.Refs, noticeRefViewRef{Kind: ref.Kind, ID: ref.ID, Label: ref.Label, Parent: ref.Parent, ReadWith: sessiontools.NoticeRefReadWith(ref.Kind)})
	}
	return v
}

// noticeDelivery 现算这条通知送到了没有，不另存一列：成员提醒看在途批次和回执，决策类看送达事务的现状。
func (a *App) noticeDelivery(ctx context.Context, r noticeRefRecord) string {
	if r.Source == noticeSourceMember {
		return a.memberQueue.noticeDelivery(r.NoticeID)
	}
	if a.deliveries == nil || r.DeliveryID == "" {
		return sessiontools.NoticeDeliveryPending
	}
	d, err := a.deliveries.lookup(ctx, r.Owner, r.SessionID, r.DeliveryID)
	if errors.Is(err, sql.ErrNoRows) {
		return sessiontools.NoticeDeliveryFailed // 登记了编号，却没有任何送达记录：这条没送出去
	}
	if err != nil {
		return sessiontools.NoticeDeliveryPending
	}
	switch receiptOf(d) {
	case "failed":
		return sessiontools.NoticeDeliveryFailed
	case "delivered", "committed", "queued":
		return sessiontools.NoticeDeliveryDelivered
	}
	return sessiontools.NoticeDeliveryPending
}

// noticeDelivery：在途批次是 pending；回执落定的按回执；都查不到（重启之后）按已送达算——
// 记录是发出之前写的，relay 在这中间重启的窗口很窄，重启后的补发沿用同一个批次编号。
func (q *memberNoticeQueue) noticeDelivery(noticeID string) string {
	if q == nil {
		return sessiontools.NoticeDeliveryPending
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, inFlight := q.pending[noticeID]; inFlight {
		return sessiontools.NoticeDeliveryPending
	}
	if _, registered := q.registered[noticeID]; registered {
		return sessiontools.NoticeDeliveryPending
	}
	if st, ok := q.settled[noticeID]; ok {
		return st
	}
	return sessiontools.NoticeDeliveryDelivered
}

// 回执落定的批次记多少个（先进先出），只用来回答 get_notice_refs 的 delivery。
const memberNoticeSettledKeep = 512

// noteSettledLocked 记下一个批次的落定结果；调用方持有 q.mu。
func (q *memberNoticeQueue) noteSettledLocked(noticeID, status string) {
	state := ""
	switch status {
	case "injected":
		state = sessiontools.NoticeDeliveryDelivered
	case "failed", "ended", "unconfirmed":
		state = sessiontools.NoticeDeliveryFailed
	default:
		return // busy / draft / unknown_screen：还会按同一个编号重试，仍算在途
	}
	delete(q.registered, noticeID)
	if q.settled == nil {
		q.settled = map[string]string{}
	}
	if _, seen := q.settled[noticeID]; !seen {
		q.settledOrder = append(q.settledOrder, noticeID)
		if len(q.settledOrder) > memberNoticeSettledKeep {
			delete(q.settled, q.settledOrder[0])
			q.settledOrder = q.settledOrder[1:]
		}
	}
	q.settled[noticeID] = state
}

package relay

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Deliberately separate from the delivery row: body, length, sender and draft
// metadata cannot accidentally escape through this MCP projection.
type recentSessionDelivery struct {
	queuedDelivery sessionDelivery
	QueuedUntil    string     `json:"queuedUntil,omitempty"`
	DeliveryID     string     `json:"deliveryId"`
	Source         string     `json:"source"`
	Class          string     `json:"class"`
	State          string     `json:"state"`
	Outcome        string     `json:"outcome"`
	Reason         string     `json:"reason"`
	WaitingSince   *time.Time `json:"waitingSince,omitempty"`
	Attempt        int        `json:"attempt,omitempty"`
	BlockedBy      string     `json:"blockedBy,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	TerminalAt     *time.Time `json:"terminalAt"`
}

// deliveryClassOf 把送达来源收成读者看得懂的性质：user 用户亲手发的；notice 云鸢提醒；resume 行动续接；
// session 另一个会话（含主持）发来的；decision 用户决定的回执。读对话的智能体靠它区分「用户本人的话」和「云鸢替用户送入的话」，
// 不必去猜正文开头。
func deliveryClassOf(source string) string {
	switch source {
	case "web":
		return "user"
	case "member_notice", deliverySourceAutoContinue:
		return "notice"
	case "resume":
		return "resume"
	case "decision":
		return "decision"
	}
	return "session"
}

func recentDeliveryView(d sessionDelivery) recentSessionDelivery {
	v := recentSessionDelivery{queuedDelivery: sessionDelivery{SessionID: d.SessionID, Source: d.Source, State: d.State, Outcome: d.Outcome, Reason: d.Reason, WhenBusy: d.WhenBusy, Origin: d.Origin}, DeliveryID: d.DeliveryID, Source: d.Source, Class: deliveryClassOf(d.Source), State: d.State, Outcome: d.Outcome, Reason: publicDeliveryReason(d.Reason), WaitingSince: d.WaitingSince, Attempt: d.Attempt, BlockedBy: d.BlockedBy, CreatedAt: d.CreatedAt}
	// update only accepts pending/inflight rows. Offer/ACK changes neither this
	// timestamp nor the outcome, so updated_at is the immutable terminal time.
	if !deliveryPending(d) {
		at := d.UpdatedAt
		v.TerminalAt = &at
	}
	return v
}
func (s *sessionDeliveryStore) recent(ctx context.Context, owner, sid, id string) ([]recentSessionDelivery, error) {
	out := []recentSessionDelivery{}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range s.deliveries {
			if d.Owner != owner || d.SessionID != sid || id != "" && d.DeliveryID != id {
				continue
			}
			out = append(out, recentDeliveryView(d))
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].DeliveryID < out[j].DeliveryID
			}
			return out[i].CreatedAt.After(out[j].CreatedAt)
		})
		if id == "" && len(out) > 20 {
			out = out[:20]
		}
		return out, nil
	}
	query := "SELECT delivery_id,source,state,outcome,reason,created_at,updated_at,waiting_since,delivery_attempt,blocked_by,when_busy,origin_kind,origin_session FROM session_deliveries WHERE owner=? AND session_id=?"
	args := []any{owner, sid}
	if id != "" {
		query += " AND delivery_id=?"
		args = append(args, id)
	}
	query += " ORDER BY created_at DESC,delivery_id LIMIT 20"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d sessionDelivery
		var waiting sql.NullTime
		var originKind, originSession string
		d.SessionID = sid
		if err := rows.Scan(&d.DeliveryID, &d.Source, &d.State, &d.Outcome, &d.Reason, &d.CreatedAt, &d.UpdatedAt, &waiting, &d.Attempt, &d.BlockedBy, &d.WhenBusy, &originKind, &originSession); err != nil {
			return nil, err
		}
		if originKind != "" {
			d.Origin = &wire.DeliveryOrigin{Kind: originKind, SessionID: originSession}
		}
		if waiting.Valid {
			d.WaitingSince = &waiting.Time
		}
		out = append(out, recentDeliveryView(d))
	}
	return out, rows.Err()
}

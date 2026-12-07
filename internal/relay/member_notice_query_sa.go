package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"time"
)

// Equality on the first index column lets MySQL stream each status in updated_at
// order. The global first 500 must be among these six bounded first-500 streams.
// Failed notices stay behind every open notice, matching the previous expression.
const memberNoticePendingByStatusSA = `SELECT owner,recipient,member,event_json,status,merged,updated_at FROM agent_member_notice_queue FORCE INDEX (idx_member_notice_pending) WHERE status=? ORDER BY updated_at LIMIT 500`

func pendingMemberNoticesSA(ctx context.Context, db *sql.DB) ([]memberNoticeRow, error) {
	type candidate struct {
		row memberNoticeRow
		at  time.Time
	}
	var candidates []candidate
	for _, status := range []string{"pending", "busy", "draft", "unknown_screen", "outdated", "failed"} {
		rows, err := db.QueryContext(ctx, memberNoticePendingByStatusSA, status)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c candidate
			var raw []byte
			if err = rows.Scan(&c.row.Owner, &c.row.Recipient, &c.row.Member, &raw, &c.row.Status, &c.row.Merged, &c.at); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err = json.Unmarshal(raw, &c.row.Event); err != nil {
				_ = rows.Close()
				return nil, err
			}
			c.row.Event.Owner = c.row.Owner
			candidates = append(candidates, c)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if (a.row.Status == "failed") != (b.row.Status == "failed") {
			return a.row.Status != "failed"
		}
		return a.at.Before(b.at)
	})
	out := make([]memberNoticeRow, 0, min(500, len(candidates)))
	for i := 0; i < len(candidates) && i < 500; i++ {
		out = append(out, candidates[i].row)
	}
	return out, nil
}

package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

type modelStateCursorSB struct{ owner, middle, last string }

func modelStateExpiredSB(raw []byte, breaker bool, cutoff time.Time) bool {
	if !breaker {
		var e modelStopEnvelope
		if json.Unmarshal(raw, &e) != nil || e.View.AutoContinue.State == "scheduled" || e.View.AutoContinue.State == "continuing" {
			return false
		}
		return observationExpiredSB(raw, cutoff)
	}
	var e modelBreakerEnvelope
	if json.Unmarshal(raw, &e) != nil {
		return false
	}
	var latest time.Time
	if e.Until != nil {
		latest = *e.Until
	}
	for _, at := range e.Hits {
		if at.After(latest) {
			latest = at
		}
	}
	// An absent timestamp is not evidence of age.
	return !latest.IsZero() && latest.Before(cutoff)
}
func (s *modelStopStore) pruneStateSB(ctx context.Context, breaker bool, cutoff time.Time, cursor *modelStateCursorSB, protected ...func(string, string) bool) (int64, error) {
	if s.db == nil {
		// Never call a resident-store predicate while holding the model-store lock.
		// Snapshot immutable payloads, then recheck the payload under our own lock.
		type memoryItem struct {
			key string
			raw []byte
		}
		s.mu.Lock()
		rows := s.records
		if breaker {
			rows = s.breakers
		}
		page := make([]memoryItem, 0, len(rows))
		for key, raw := range rows {
			page = append(page, memoryItem{key, append([]byte(nil), raw...)})
		}
		s.mu.Unlock()
		var n int64
		for _, row := range page {
			blocked := false
			if !breaker && len(protected) > 0 {
				parts := strings.SplitN(row.key, "\x00", 2)
				if len(parts) == 2 {
					blocked = protected[0](parts[0], parts[1])
				}
			}
			if blocked || !modelStateExpiredSB(row.raw, breaker, cutoff) {
				continue
			}
			s.mu.Lock()
			if bytes.Equal(rows[row.key], row.raw) {
				delete(rows, row.key)
				n++
			}
			s.mu.Unlock()
			if n == sbRetentionBatch {
				break
			}
		}
		return n, nil
	}

	query := `SELECT owner,session_id,'',body FROM session_model_stops WHERE (owner,session_id)>(?,?) AND state NOT IN ('scheduled','continuing') ORDER BY owner,session_id LIMIT ?`
	args := []any{cursor.owner, cursor.middle, sbRetentionBatch}
	if breaker {
		query = `SELECT owner,machine_id,vendor,body FROM model_stop_breakers WHERE (owner,machine_id,vendor)>(?,?,?) ORDER BY owner,machine_id,vendor LIMIT ?`
		args = []any{cursor.owner, cursor.middle, cursor.last, sbRetentionBatch}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	type item struct {
		key modelStateCursorSB
		raw []byte
	}
	var page []item
	for rows.Next() {
		var row item
		if err = rows.Scan(&row.key.owner, &row.key.middle, &row.key.last, &row.raw); err != nil {
			break
		}
		page = append(page, row)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if len(page) == 0 {
		*cursor = modelStateCursorSB{}
		return 0, nil
	}
	var n int64
	for _, row := range page {
		blocked := !breaker && len(protected) > 0 && protected[0](row.key.owner, row.key.middle)
		if !blocked && modelStateExpiredSB(row.raw, breaker, cutoff) {
			query = `DELETE FROM session_model_stops WHERE owner=? AND session_id=? AND body=CAST(? AS JSON) AND state NOT IN ('scheduled','continuing') LIMIT 1`
			args = []any{row.key.owner, row.key.middle, string(row.raw)}
			if breaker {
				query = `DELETE FROM model_stop_breakers WHERE owner=? AND machine_id=? AND vendor=? AND body=CAST(? AS JSON) LIMIT 1`
				args = []any{row.key.owner, row.key.middle, row.key.last, string(row.raw)}
			}
			result, e := s.db.ExecContext(ctx, query, args...)
			if e != nil {
				return n, e
			}
			deleted, e := result.RowsAffected()
			if e != nil {
				return n, e
			}
			n += deleted
		}
		*cursor = row.key
	}
	return n, nil
}
func (a *App) modelStateRetentionJobsSB() []schedule.Job {
	jobs := []schedule.Job{}
	for _, name := range []string{"stops", "breakers"} {
		breaker := name == "breakers"
		cursor := &modelStateCursorSB{}
		jobs = append(jobs, sbSpec("sb.retention.model."+name, time.Minute, schedule.Budget{Reads: 2, Writes: sbRetentionBatch, RowsWritten: sbRetentionBatch}, func(ctx context.Context) (bool, error) {
			if a.modelStops == nil {
				return false, nil
			}
			if a.modelStops.db != nil {
				query := `SELECT EXISTS(SELECT 1 FROM session_model_stops WHERE state NOT IN ('scheduled','continuing') LIMIT 1)`
				if breaker {
					query = `SELECT EXISTS(SELECT 1 FROM model_stop_breakers LIMIT 1)`
				}
				return sbExists(ctx, a.modelStops.db, query)
			}
			a.modelStops.mu.Lock()
			defer a.modelStops.mu.Unlock()
			rows := a.modelStops.records
			if breaker {
				rows = a.modelStops.breakers
			}
			for _, raw := range rows {
				if modelStateExpiredSB(raw, breaker, time.Now().UTC().AddDate(0, 0, -sbRetentionDays)) {
					return true, nil
				}
			}
			return false, nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			return sbCountRun(a.modelStops.pruneStateSB(ctx, breaker, time.Now().UTC().AddDate(0, 0, -sbRetentionDays), cursor, func(_, sid string) bool {
				if !a.sessions.HydrationReady() {
					return true
				}
				session, found := a.sessions.Get(sid)
				return found && session.Running
			}))
		}))
	}
	return jobs
}

// The retained stop state and breaker stores still load through their original
// methods. Only expired, inactive durable facts are removed; no loading changes.

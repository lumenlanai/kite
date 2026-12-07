package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
)

const sbRetentionBatch = 500
const sbRetentionDays = 90

type observationCursorSB struct{ Day, Owner, Session, Event string }

func observationExpiredSB(raw []byte, cutoff time.Time) bool {
	var envelope modelStopEnvelope
	if json.Unmarshal(raw, &envelope) != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, envelope.View.At)
	return err == nil && at.Before(cutoff)
}

// A date prefix is only a candidate bound. Adding two UTC dates covers every
// RFC3339 zone offset; exact eligibility is checked on the parsed instant.
func observationCandidateDaySB(cutoff time.Time) string {
	return cutoff.UTC().AddDate(0, 0, 2).Format("2006-01-02")
}
func (s *modelStopStore) observationsDueSB(ctx context.Context, cutoff time.Time) (bool, error) {
	if s == nil {
		return false, nil
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, raw := range s.observations {
			if observationExpiredSB(raw, cutoff) {
				return true, nil
			}
		}
		return false, nil
	}
	var due bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_stop_observations WHERE retention_day<? LIMIT 1)`, observationCandidateDaySB(cutoff)).Scan(&due)
	return due, err
}

// One bounded page per scheduler turn. Advancing through ineligible or malformed
// payloads prevents them from starving later eligible keys. The cursor is only a
// hint in memory: after restart the scan safely starts again, without an idle DB write.
func (s *modelStopStore) pruneObservationsSB(ctx context.Context, cutoff time.Time, cursor *observationCursorSB) (int64, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var deleted int64
		for key, raw := range s.observations {
			if observationExpiredSB(raw, cutoff) {
				delete(s.observations, key)
				deleted++
				if deleted == sbRetentionBatch {
					break
				}
			}
		}
		return deleted, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT retention_day,owner,session_id,event_key,body FROM model_stop_observations WHERE retention_day<? AND (retention_day,owner,session_id,event_key)>(?,?,?,?) ORDER BY retention_day,owner,session_id,event_key LIMIT ?`, observationCandidateDaySB(cutoff), cursor.Day, cursor.Owner, cursor.Session, cursor.Event, sbRetentionBatch)
	if err != nil {
		return 0, err
	}
	type item struct {
		key observationCursorSB
		raw []byte
	}
	var batch []item
	for rows.Next() {
		var v item
		if err = rows.Scan(&v.key.Day, &v.key.Owner, &v.key.Session, &v.key.Event, &v.raw); err != nil {
			break
		}
		batch = append(batch, v)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return 0, err
	}
	if len(batch) == 0 {
		*cursor = observationCursorSB{}
		return 0, nil
	}
	var deleted int64
	for _, v := range batch {
		if observationExpiredSB(v.raw, cutoff) {
			var envelope modelStopEnvelope
			if err = json.Unmarshal(v.raw, &envelope); err != nil {
				return deleted, err
			}
			result, e := s.db.ExecContext(ctx, `DELETE FROM model_stop_observations WHERE owner=? AND session_id=? AND event_key=? AND JSON_UNQUOTE(JSON_EXTRACT(body,'$.view.at'))=? LIMIT 1`, v.key.Owner, v.key.Session, v.key.Event, envelope.View.At)
			if e != nil {
				return deleted, e
			}
			n, e := result.RowsAffected()
			if e != nil {
				return deleted, e
			}
			deleted += n
		}
		*cursor = v.key // only after a successful delete, or a preserved ineligible row
	}
	if len(batch) < sbRetentionBatch {
		*cursor = observationCursorSB{}
	}
	return deleted, nil
}

func maintenanceDueSB(ctx context.Context, db *sql.DB, cutoff time.Time) (bool, error) {
	if db == nil {
		return false, nil
	}
	var due bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM storage_maintenance_runs WHERE finished_at<? LIMIT 1)`, cutoff).Scan(&due)
	return due, err
}
func pruneMaintenanceSB(ctx context.Context, db *sql.DB, cutoff time.Time) (int64, error) {
	if db == nil {
		return 0, nil
	}
	res, err := db.ExecContext(ctx, `DELETE FROM storage_maintenance_runs WHERE finished_at<? ORDER BY finished_at LIMIT ?`, cutoff, sbRetentionBatch)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func init() {
	registerSchedule("sb", func(a *App) (schedule.Spec, schedule.RunFunc) {
		spec := schedule.Spec{Name: "sb.retention.observations", Every: time.Minute, IdleMax: 8 * time.Minute, Scope: schedule.Global, Budget: schedule.Budget{Reads: 2, Writes: sbRetentionBatch, RowsWritten: sbRetentionBatch}, Probe: func(ctx context.Context) (bool, error) {
			return a.modelStops.observationsDueSB(ctx, time.Now().UTC().AddDate(0, 0, -sbRetentionDays))
		}}
		return spec, func(ctx context.Context) (schedule.Outcome, error) {
			a.observationRetentionMuSB.Lock()
			defer a.observationRetentionMuSB.Unlock()
			n, err := a.modelStops.pruneObservationsSB(ctx, time.Now().UTC().AddDate(0, 0, -sbRetentionDays), &a.observationRetentionCursorSB)
			if err != nil {
				return schedule.Failed, err
			}
			if n == 0 {
				return schedule.Idle, nil
			}
			return schedule.Worked, nil
		}
	})
	registerSchedule("sb", func(a *App) (schedule.Spec, schedule.RunFunc) {
		db := func() *sql.DB {
			return a.sqlDB()
		}
		spec := schedule.Spec{Name: "sb.retention.maintenance", Every: time.Minute, IdleMax: 8 * time.Minute, Scope: schedule.Global, Budget: schedule.Budget{Reads: 1, Writes: 1, RowsWritten: sbRetentionBatch}, Probe: func(ctx context.Context) (bool, error) {
			return maintenanceDueSB(ctx, db(), time.Now().UTC().AddDate(0, 0, -sbRetentionDays))
		}}
		return spec, func(ctx context.Context) (schedule.Outcome, error) {
			n, err := pruneMaintenanceSB(ctx, db(), time.Now().UTC().AddDate(0, 0, -sbRetentionDays))
			if err != nil {
				return schedule.Failed, err
			}
			if n == 0 {
				return schedule.Idle, nil
			}
			return schedule.Worked, nil
		}
	})
}

package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/journey"
)

// Each batch is bounded; pruning never holds a long transaction across all users.
func (r *JourneyRepository) Prune(ctx context.Context, now time.Time) error {
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		for id, e := range r.events {
			if e.ReceivedAt.Before(now.Add(-journey.EventRetention)) {
				delete(r.events, id)
				delete(r.hashes, id)
			} else if e.ReceivedAt.Before(now.Add(-journey.DiagnosticRetention)) {
				e.Scan = nil
				r.events[id] = e
			}
		}
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id,payload FROM journey_events WHERE diagnostic_expires_at<=? LIMIT 100 FOR UPDATE`, now)
	if err != nil {
		return err
	}
	type update struct {
		id      string
		payload []byte
	}
	updates := []update{}
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		var event journey.Event
		if err = r.Open(raw, &event); err != nil {
			_ = rows.Close()
			return err
		}
		event.Scan = nil
		payload, sealErr := r.Seal(event)
		if sealErr != nil {
			_ = rows.Close()
			return sealErr
		}
		updates = append(updates, update{id, payload})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, u := range updates {
		if _, err = tx.ExecContext(ctx, `UPDATE journey_events SET payload=?,diagnostic_expires_at=NULL WHERE id=?`, u.payload, u.id); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM journey_events WHERE received_at<? LIMIT 1000`, now.Add(-journey.EventRetention)); err != nil {
		return err
	}
	return tx.Commit()
}
func (a *App) runJourneyRetention(ctx context.Context) {
	if a.journey == nil {
		return
	}
	a.startSBJob(ctx, "sb.journey.retention", nil)
}

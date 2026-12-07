package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/journey"
)

func (a *App) journeyDueSB(ctx context.Context, now time.Time) (bool, error) {
	r := a.journey
	if r == nil {
		return false, nil
	}
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, e := range r.events {
			if e.ReceivedAt.Before(now.Add(-journey.EventRetention)) || (e.Scan != nil && e.ReceivedAt.Before(now.Add(-journey.DiagnosticRetention))) {
				return true, nil
			}
		}
		return false, nil
	}
	var due bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM journey_events WHERE diagnostic_expires_at<=? OR received_at<? LIMIT 1)`, now, now.Add(-journey.EventRetention)).Scan(&due)
	return due, err
}

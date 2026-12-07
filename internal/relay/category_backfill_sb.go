package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

func categorySpecSB(name string, probe schedule.ProbeFunc) schedule.Spec {
	return schedule.Spec{Name: name, Every: time.Second, IdleMax: 8 * time.Second, Timeout: 30 * time.Second, Scope: schedule.Local, Budget: schedule.Budget{Reads: 360, Writes: 720, RowsWritten: 180000}, Probe: probe}
}
func (a *App) finishCategorySB() {
	a.categoryFinishedSB = true
	a.categoryDoneOnceSB.Do(func() { close(a.categoryDoneSB) })
}

// This method only activates the Handle created by newRelaySchedule. Main can
// retain the original done barrier without registering work after Start.
func (a *App) startSessionCategoryBackfillSB(ctx context.Context) <-chan struct{} {
	a.jobMuSB.Lock()
	h := a.handlesSB["sb.notification.categories"]
	if h != nil {
		a.enabledSB["sb.notification.categories"] = true
	}
	a.jobMuSB.Unlock()
	if h == nil {
		return startSessionCategoryBackfill(ctx, a.db, a.log, a.noticeRules)
	}
	a.categoryWatchOnceSB.Do(func() {
		go func() { <-ctx.Done(); a.categoryMuSB.Lock(); defer a.categoryMuSB.Unlock(); a.finishCategorySB() }()
	})
	h.Kick()
	return a.categoryDoneSB
}
func (a *App) categoryJobSB() schedule.Job {
	spec := categorySpecSB("sb.notification.categories", func(context.Context) (bool, error) {
		a.categoryMuSB.Lock()
		defer a.categoryMuSB.Unlock()
		return !a.categoryFinishedSB, nil
	})
	return schedule.Job{Spec: spec, Run: func(ctx context.Context) (schedule.Outcome, error) {
		a.categoryMuSB.Lock()
		defer a.categoryMuSB.Unlock()
		b := a.categoryWorkerSB
		if b == nil {
			a.log.Info("notification category backfill completed", zap.String("source", schedule.SourceOf(ctx)))
			a.finishCategorySB()
			return schedule.Idle, nil
		}
		if !b.notificationDone {
			if !b.notificationStarted {
				err := b.notificationCeilingSB(ctx)
				if errors.Is(err, sql.ErrNoRows) {
					b.notificationDone = true
				} else if err != nil {
					return schedule.Failed, err
				} else {
					b.notificationStarted = true
				}
			}
			if b.notificationStarted {
				next, err := b.notificationPage(ctx, b.notificationAfter, b.notificationCeiling)
				if err != nil {
					return schedule.Failed, err
				}
				if next != "" {
					b.notificationAfter = next
					return schedule.Worked, nil
				}
				b.notificationDone = true
			}
		}
		if !b.streamDone {
			if !b.streamStarted {
				err := b.streamCeilingSB(ctx)
				if errors.Is(err, sql.ErrNoRows) {
					b.streamDone = true
				} else if err != nil {
					return schedule.Failed, err
				} else {
					b.streamStarted = true
				}
			}
			if b.streamStarted {
				next, err := b.streamPage(ctx, b.streamAfter, b.streamCeiling)
				if err != nil {
					return schedule.Failed, err
				}
				if next.owner != "" {
					b.streamAfter = next
					return schedule.Worked, nil
				}
				b.streamDone = true
			}
		}
		a.log.Info("notification category backfill completed", zap.String("source", schedule.SourceOf(ctx)))
		a.finishCategorySB()
		return schedule.Idle, nil
	}}
}

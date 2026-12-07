package relay

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
)

func (h hostJobs) ScheduleReadinessCheck(machine string) {
	h.a.scheduleReadinessCheck(machine)
}

func (h hostJobs) StartSBJob(ctx context.Context, name string, wake <-chan struct{}) {
	h.a.startSBJob(ctx, name, wake)
}

func (h hostJobs) WakeNotifyAnnouncements() {
	h.a.wakeNotifyAnnouncements()
}

func (h hostJobs) WakeSAAt(name string, at time.Time) {
	h.a.wakeSAAt(name, at)
}

func (h hostJobs) SaExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error) {
	return saExists(ctx, db, query, args...)
}

func (h hostJobs) SbExists(ctx context.Context, db *sql.DB, query string, args ...any) (bool, error) {
	return schedule.ProbeExists(ctx, db, query, args...)
}

func (h hostJobs) StartLoops(ctx context.Context, phase ext.LoopPhase) {
	h.a.startLoops(ctx, loopPhase(phase))
}

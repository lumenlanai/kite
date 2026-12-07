package relay

import (
	"context"

	"github.com/lumenlanai/kite/relay/schedule"
)

func init() {
	registerScheduleBound("cl", func(a *App) (schedule.Spec, schedule.RunFunc) {
		return schedule.Spec{Name: "attach.requests.expiry", Every: attachRequestSweepInterval, IdleMax: attachRequestSweepInterval, FixedInterval: true, Scope: schedule.Local, Budget: schedule.Budget{Reads: 120, Writes: 120, Tx: 120, RowsWritten: 1000}}, func(ctx context.Context) (schedule.Outcome, error) {
			a.sweepExpiredAttachRequestsContext(ctx)
			// C13：接入新电脑的申请到期同样要收口，卡与通知一起结清（惰性清扫之外的后台兜底）。
			a.sweepExpiredEnrollRequestsContext(ctx)
			return schedule.Worked, nil
		}
	}, func(a *App, h *schedule.Handle) {
		a.attaches.mu.Lock()
		a.attaches.expiryHandle = h
		a.attaches.mu.Unlock()
	})
	registerScheduleGroup("cl", func(a *App, s *schedule.Scheduler) { a.registerModelStops(s) })
}

package relay

import "github.com/lumenlanai/kite/relay/schedule"

func init() {
	registerScheduleGroup("ca2", func(a *App, s *schedule.Scheduler) {
		if err := a.bindTrafficLedgersCA2(s); err != nil {
			panic(err)
		}
		if err := a.bindTelemetryBudgetCA2(s); err != nil {
			panic(err)
		}
	})
}

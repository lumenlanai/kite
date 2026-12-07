package relay

import "github.com/lumenlanai/kite/relay/schedule"

func init() {
	registerScheduleGroup("in", func(a *App, s *schedule.Scheduler) { a.registerTerminalInboxSchedule(s) })
}

// Each of at most 1000 retained identities may require a seed and a short
// watermark-first transaction. This is the real upper bound, not an idle write budget.
func terminalInboxPruneBudget() schedule.Budget {
	return schedule.Budget{Reads: 10032, Writes: 4008, Tx: 1000, RowsWritten: 4000}
}

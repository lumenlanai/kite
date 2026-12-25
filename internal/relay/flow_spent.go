package relay

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// What a reader is told about a run that is worked out when read and stored
// nowhere: the address an open environment hands out, and what its servers cost.

// flowOpenAddress is an environment's address, from when its hold starts until
// the run begins to finish.
func flowOpenAddress(frozen flowFrozen, run flowRun, steps []flowRunStep) string {
	if run.State != wire.FlowRunRunning && run.State != wire.FlowRunPaused {
		return ""
	}
	for _, step := range frozen.Definition.Steps {
		if step.Hold != nil && len(step.Hold.Address) != 0 && flowRowOf(steps, wire.FlowGroupSteps, step.ID).StartedAt != 0 {
			address, _ := flowAddress(step.Hold.Address, frozen.Plan.Inputs)
			return address
		}
	}
	return ""
}

// flowSpent estimates, in the run's currency, what its servers have cost: the
// hourly price quoted just before each was asked for, over the time from then
// until it was released, rounded up and at most the run's limit. It is not a bill.
func (a *App) flowSpent(ctx context.Context, r flowSnapshot) (int64, error) {
	book, total := readFlowBook(r.steps), new(big.Int)
	for _, step := range r.frozen.Definition.Steps {
		row := flowRowOf(r.steps, wire.FlowGroupSteps, step.ID)
		if step.Tool == nil || step.Tool.MaxMinutes == 0 || row.CallID == "" {
			continue
		}
		call, err := a.readFlowQuote(ctx, row.CallID)
		if err != nil {
			return 0, err
		}
		// Nothing runs that was never sent, failed, or was looked for and not there.
		if call.sentAt == 0 || !call.built && (call.status == "failed" || slices.Contains(book.Absent, step.ID)) {
			continue
		}
		if call.quote == nil || call.quote.Unit.Currency != r.run.Currency {
			continue
		}
		until := a.flowNow()
		if row.NextCheckAt != 0 {
			until = min(until, row.NextCheckAt) // the vendor takes it back then
		}
		if at, released := flowReleased(r.frozen.Definition, r.run.Outcome, r.steps, step.ID); released {
			until = min(until, at)
		}
		spent := new(big.Int).Mul(big.NewInt(call.quote.Unit.AmountMinor), big.NewInt(max(until-call.sentAt, 0)))
		total.Add(total, flowRoundUp(new(big.Rat).SetFrac(spent, big.NewInt(time.Hour.Milliseconds()))))
	}
	if !total.IsInt64() {
		return r.run.CapMinor, nil
	}
	return min(total.Int64(), r.run.CapMinor), nil
}

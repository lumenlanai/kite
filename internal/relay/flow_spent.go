package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
		var status string
		var sent sql.NullInt64
		var preview, created []byte
		db := a.sqlDB()
		if db == nil {
			return 0, nil // without the database no call was ever sent
		}
		err := db.QueryRowContext(ctx, "SELECT status,flow_sent_at_ms,preview_json,flow_created FROM ops_calls WHERE id=? AND via='flow'", row.CallID).
			Scan(&status, &sent, &preview, &created)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		var made []flowCreated
		_ = json.Unmarshal(created, &made)
		// Nothing runs that was never sent, failed, or was looked for and not there.
		if !sent.Valid || len(made) == 0 && (status == "failed" || slices.Contains(book.Absent, step.ID)) {
			continue
		}
		var shown opsStoredPreview
		if json.Unmarshal(preview, &shown) != nil || shown.Quote == nil || shown.Quote.Unit.Currency != r.run.Currency {
			continue
		}
		until := a.flowNow()
		if row.NextCheckAt != 0 {
			until = min(until, row.NextCheckAt) // the vendor takes it back then
		}
		if at, released := flowReleased(r.frozen.Definition, r.run.Outcome, r.steps, step.ID); released {
			until = min(until, at)
		}
		spent := new(big.Int).Mul(big.NewInt(shown.Quote.Unit.AmountMinor), big.NewInt(max(until-sent.Int64, 0)))
		total.Add(total, flowRoundUp(new(big.Rat).SetFrac(spent, big.NewInt(time.Hour.Milliseconds()))))
	}
	if !total.IsInt64() {
		return r.run.CapMinor, nil
	}
	return min(total.Int64(), r.run.CapMinor), nil
}

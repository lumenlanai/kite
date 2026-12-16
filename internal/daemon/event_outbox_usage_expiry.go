package daemon

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Only final usage facts expire while disconnected (D29).
func (o *eventOutbox) expireUsageSummaries(now time.Time) ([]wire.Frame, error) {
	return o.removeOutboxEntries(func(frame wire.Frame) bool {
		var report wire.SessionUsageReport
		return frame.Type == wire.TypeSessionUsageSummary &&
			frame.Decode(&report) == nil && !report.At.IsZero() && now.Sub(report.At) >= usageLedgerRetention
	})
}

func (o *eventOutbox) retireUnconsumable(summaries, restarts bool) ([]wire.Frame, error) {
	return o.removeOutboxEntries(func(frame wire.Frame) bool {
		return summaries && frame.Type == wire.TypeSessionUsageSummary ||
			restarts && frame.Type == wire.TypeDaemonRestartResult
	})
}

func (o *eventOutbox) removeOutboxEntries(remove func(wire.Frame) bool) ([]wire.Frame, error) {
	o.commitMu.Lock()
	defer o.commitMu.Unlock()
	if err := o.FatalError(); err != nil {
		return nil, err
	}
	current := o.diskSnapshot()
	next := cloneEventOutboxDisk(current)
	next.Entries = next.Entries[:0]
	var consumed []eventOutboxEntry
	var removed []wire.Frame
	for _, entry := range current.Entries {
		if remove(entry.Frame) {
			consumed = append(consumed, entry)
			removed = append(removed, entry.Frame)
		} else {
			next.Entries = append(next.Entries, entry)
		}
	}
	if len(consumed) == 0 {
		return nil, nil
	}
	if err := o.persistOutboxConsumption(next, consumed); err != nil {
		return nil, err
	}
	return removed, nil
}

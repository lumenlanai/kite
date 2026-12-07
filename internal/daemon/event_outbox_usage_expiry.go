package daemon

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Only final usage facts have time-based retirement (D29). Terminal outcomes,
// start barriers, restart receipts and all other reliable events still need ACK.
func (o *eventOutbox) expireUsageSummaries(now time.Time) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fatalErr != nil {
		return nil, o.fatalErr
	}
	expired := []string{}
	for _, entry := range o.disk.Entries {
		if entry.Frame.Type != wire.TypeSessionUsageSummary {
			continue
		}
		var report wire.SessionUsageReport
		if entry.Frame.Decode(&report) != nil || report.At.IsZero() {
			continue
		}
		if now.Sub(report.At) >= usageLedgerRetention {
			expired = append(expired, entry.Frame.DeliveryID)
		}
	}
	if len(expired) == 0 {
		return nil, nil
	}
	remove := make(map[string]bool, len(expired))
	for _, id := range expired {
		remove[id] = true
	}
	next := cloneEventOutboxDisk(o.disk)
	next.Entries = next.Entries[:0]
	for _, entry := range o.disk.Entries {
		if !remove[entry.Frame.DeliveryID] {
			next.Entries = append(next.Entries, entry)
		}
	}
	if o.epochEnabled && o.epochPending && len(next.Entries) == 0 {
		if err := rotateOutboxEpoch(&next); err != nil {
			return nil, err
		}
	}
	if err := o.persist(next); err != nil {
		return nil, err
	}
	o.disk = next
	for _, id := range expired {
		delete(o.sentEpoch, id)
		delete(o.restartSentAt, id)
	}
	if len(next.Entries) == 0 {
		o.epochPending = false
	}
	return expired, nil
}

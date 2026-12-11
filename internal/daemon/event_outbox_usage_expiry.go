package daemon

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Only final usage facts have non-ACK retirement (D29). Other reliable
// events still require ACK.
func (o *eventOutbox) expireUsageSummaries(now time.Time) ([]wire.Frame, error) {
	return o.removeUsageSummaries(func(frame wire.Frame) bool {
		var report wire.SessionUsageReport
		return frame.Decode(&report) == nil && !report.At.IsZero() && now.Sub(report.At) >= usageLedgerRetention
	})
}

func (o *eventOutbox) retireUsageSummaries() ([]wire.Frame, error) {
	return o.removeUsageSummaries(func(wire.Frame) bool { return true })
}

func (o *eventOutbox) removeUsageSummaries(remove func(wire.Frame) bool) ([]wire.Frame, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fatalErr != nil {
		return nil, o.fatalErr
	}
	var removed []wire.Frame
	for _, entry := range o.disk.Entries {
		if frame := entry.Frame; frame.Type == wire.TypeSessionUsageSummary && remove(frame) {
			removed = append(removed, frame)
		}
	}
	if len(removed) == 0 {
		return nil, nil
	}
	ids := make(map[string]bool, len(removed))
	for _, frame := range removed {
		ids[frame.DeliveryID] = true
	}
	next := cloneEventOutboxDisk(o.disk)
	next.Entries = next.Entries[:0]
	for _, entry := range o.disk.Entries {
		if !ids[entry.Frame.DeliveryID] {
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
	for _, frame := range removed {
		delete(o.sentEpoch, frame.DeliveryID)
		delete(o.restartSentAt, frame.DeliveryID)
	}
	if len(next.Entries) == 0 {
		o.epochPending = false
	}
	return removed, nil
}

package daemon

import (
	"slices"
	"sort"

	"github.com/lumenlanai/kite/wire"
)

// Epoch and sequence reset are one journal transaction. Pending legacy entries
// drain under their original identities before activation (I6).
func rotateOutboxEpoch(d *eventOutboxDisk) error {
	epoch, err := newEventDeliveryID()
	if err != nil {
		return err
	}
	d.Epoch = epoch
	d.NextSessionSeq = make(map[string]int64)
	return nil
}

func (o *eventOutbox) negotiateEpoch(enabled bool) error {
	o.commitMu.Lock()
	defer o.commitMu.Unlock()
	if err := o.FatalError(); err != nil {
		return err
	}
	if !enabled {
		o.epochEnabled, o.epochPending = false, false
		return nil
	}
	next := cloneEventOutboxDisk(o.diskSnapshot())
	if len(next.Entries) == 0 {
		if err := rotateOutboxEpoch(&next); err != nil {
			return err
		}
		if err := o.persistCommit(next); err != nil {
			return err
		}
		o.mu.Lock()
		o.publishDiskLocked(next)
		o.mu.Unlock()
		o.needsRotate = false
	}
	o.epochEnabled, o.epochPending = true, false
	pending := make(map[string]bool, len(next.Entries))
	for _, entry := range next.Entries {
		pending[entry.streamKey()] = true
		if entry.Frame.OutboxEpoch != next.Epoch || next.Epoch == "" {
			o.epochPending = true
		}
	}
	o.needsRotate = o.needsRotate || len(next.NextSessionSeq) > len(pending)
	return nil
}

// persistOutboxConsumption commits entry removal and safe sequence reclamation
// together. Callers hold o.commitMu and supply only entries they actually removed.
func (o *eventOutbox) persistOutboxConsumption(next eventOutboxDisk, consumed []eventOutboxEntry) error {
	needsRotate := o.needsRotate
	for _, entry := range consumed {
		switch entry.Frame.Type {
		case wire.TypeDaemonRestartResult:
			var result wire.DaemonRestartResult
			if entry.Frame.Decode(&result) != nil {
				continue
			}
			switch result.Status {
			case "exiting", "rejected", "canceled":
				if !slices.ContainsFunc(next.Entries, func(pending eventOutboxEntry) bool {
					return pending.streamKey() == entry.RestartStream
				}) {
					delete(next.NextSessionSeq, entry.RestartStream)
				}
			}
		case wire.TypeSessionDone:
			needsRotate = needsRotate || o.epochEnabled
		case wire.TypeSessionUsageSummary:
			var report wire.SessionUsageReport
			if entry.Frame.Decode(&report) == nil && report.Final {
				needsRotate = needsRotate || o.epochEnabled
			}
		}
	}
	drained := len(next.Entries) == 0
	rotate := o.epochEnabled && drained && (o.epochPending || needsRotate)
	if rotate {
		if err := rotateOutboxEpoch(&next); err != nil {
			return err
		}
	}
	if err := o.persistCommit(next); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.publishDiskLocked(next)
	o.needsRotate = needsRotate && !rotate
	if drained {
		o.epochPending = false
	}
	for _, entry := range consumed {
		delete(o.unpublished, entry.Frame.DeliveryID)
		delete(o.sentEpoch, entry.Frame.DeliveryID)
		delete(o.restartSentAt, entry.Frame.DeliveryID)
	}
	if o.rrCursor > len(next.Entries) {
		o.rrCursor = 0
	}
	return nil
}

func (o *eventOutbox) eventHello(h wire.Hello) wire.Hello {
	o.mu.Lock()
	defer o.mu.Unlock()
	h.EventOutboxEpoch = o.disk.Epoch
	h.EventOutboxPendingKnown = o.fatalErr == nil
	seen := map[string]bool{}
	for _, entry := range o.disk.Entries {
		if entry.RestartStream != "" {
			continue
		}
		seen[entry.SessionID] = true
		if len(seen) > 512 {
			h.EventOutboxPendingKnown = false
			break
		}
	}
	if h.EventOutboxPendingKnown {
		h.EventOutboxPendingSessions = make([]string, 0, len(seen))
		for id := range seen {
			h.EventOutboxPendingSessions = append(h.EventOutboxPendingSessions, id)
		}
		sort.Strings(h.EventOutboxPendingSessions)
	} else {
		h.EventOutboxPendingSessions = nil
	}
	return h
}

func (l *RelayLink) dmHello(h wire.Hello) wire.Hello {
	if box := l.currentEventOutbox(); box != nil {
		return box.eventHello(h)
	}
	return h // nil/fatal is never an absence proof
}

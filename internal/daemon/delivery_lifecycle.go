package daemon

import (
	"sort"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// The body replay window is shorter than this compaction age. Fixed wakes
// have no relay deadline and close through the original tombstone generation.
const deliveryLedgerCompactAge = sessiontools.DeliveryLedgerCompactAge

type deliveryTombstone struct {
	ID         string    `json:"id"`
	Hash       string    `json:"hash"`
	Outcome    string    `json:"outcome"`
	Generation string    `json:"generation,omitempty"`
	TerminalAt time.Time `json:"terminalAt"`
	// Reason 只有 DSH 写（failed(timeout) 之类要连原因一起原样回报）；PTY 不读它。
	Reason string `json:"reason,omitempty"`
}

func (p *ProcSupervisor) deliveryTime() time.Time {
	if p.deliveryNow != nil {
		return p.deliveryNow()
	}
	return time.Now()
}

// Both retention windows are local facts. An absent legacy timestamp starts a
// conservative new window; sending a receipt never claims a relay commit ACK.
func compactDeliveryLedger(l *deliveryLedger, now time.Time) bool {
	changed := false
	sort.SliceStable(l.Tombstones, func(i, j int) bool { return l.Tombstones[i].TerminalAt.Before(l.Tombstones[j].TerminalAt) })
	makeRoom := func() bool {
		if len(l.Tombstones) >= 5000 {
			sort.SliceStable(l.Tombstones, func(i, j int) bool { return l.Tombstones[i].TerminalAt.Before(l.Tombstones[j].TerminalAt) })
		}
		for len(l.Tombstones) >= 5000 && now.Sub(l.Tombstones[0].TerminalAt) > 7*24*time.Hour {
			l.Tombstones = l.Tombstones[1:]
			changed = true
		}
		return len(l.Tombstones) < 5000
	}
	makeRoom()
	kept := l.Entries[:0]
	for _, e := range l.Entries {
		if deliveryHasResult(e.Outcome) && e.Stage != "waiting" {
			if e.TerminalAt.IsZero() {
				e.TerminalAt = now
				changed = true
			}
			if now.Sub(e.TerminalAt) > deliveryLedgerCompactAge && makeRoom() {
				l.Tombstones = append(l.Tombstones, deliveryTombstone{ID: e.ID, Hash: e.Hash, Outcome: e.Outcome, TerminalAt: e.TerminalAt, Generation: e.Generation, Reason: e.Reason})
				changed = true
				continue
			}
		}
		kept = append(kept, e)
	}
	l.Entries = kept
	return changed
}

// Polling only changes local scheduling. Unchanged outcomes never generate a
// receipt; an explicit duplicate request may replay its cached reply to recover
// a lost network frame without repeating a PTY write.
type deliveryRetryState struct {
	lastID, outcome, reason string
	attempt                 int
}

func (r *deliveryRetryState) changed(res wire.TermDelivered) bool {
	changed := res.DeliveryID != r.lastID || res.Outcome != r.outcome || res.Reason != r.reason || res.Attempt != r.attempt
	r.lastID, r.outcome, r.reason, r.attempt = res.DeliveryID, res.Outcome, res.Reason, res.Attempt
	return changed
}

// 账本维护只做压缩（outcome 已定的条目过期转墓碑）。等待态不在 daemon 记时：等多久由 relay 的回放窗口说了算。
func maintainDeliveryLedger(l *deliveryLedger, now time.Time) bool {
	return compactDeliveryLedger(l, now)
}

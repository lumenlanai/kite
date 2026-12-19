package daemon

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func (l *RelayLink) initDMUsage() {
	l.dmUsage = newUsageLedger(filepath.Join(filepath.Dir(l.eventOutboxPath), "usage-ledger.json"), l.cfg.MachineID, time.Now().UTC())
	if l.dmUsage.loadErr != nil {
		l.logEventOutboxError("打开本机用量账本失败，保留原文件", l.dmUsage.loadErr, wire.TypeSessionUsageSummary)
	}
}
func (l *RelayLink) resetDMConnection() {
	if u := l.dmUsage; u != nil {
		u.mu.Lock()
		u.epochCap.Store(false)
		u.contextCap.Store(false)
		u.summaryCap.Store(false)
		u.modelsCap.Store(false)
		u.sent = map[string]usageSentState{}
		u.mu.Unlock()
	}
}

type outboxNegotiation struct {
	epoch uint64
	box   *eventOutbox
	ok    bool
}

type outboxAckState struct {
	epoch    uint64
	restarts bool // relay acknowledges restart receipts
}

func (l *RelayLink) outboxNegotiatedFor(epoch uint64, box *eventOutbox) bool {
	n := l.outboxNegotiated.Load()
	return n != nil && n.ok && n.epoch == epoch && n.box == box
}

// resetOutboxEpoch withdraws the previous connection's epoch negotiation for connection epoch.
// It shares the usage ledger's commit lock with the hello.ack negotiation, and yields to it
// when that negotiation for the same connection already ran. The write pump takes no outbox
// frame of this connection before one of the two has succeeded.
func (l *RelayLink) resetOutboxEpoch(epoch uint64) {
	if u := l.dmUsage; u != nil {
		u.commitMu.Lock()
		defer u.commitMu.Unlock()
	}
	if n := l.outboxNegotiated.Load(); n != nil && n.epoch == epoch || l.eventEpoch.Load() != epoch {
		return
	}
	if box := l.currentEventOutbox(); box != nil {
		l.negotiateOutboxLocked(box, epoch)
	}
}

// renegotiateOutbox redoes the current connection's negotiation when the journal object changed
// since it ran (a fail-stopped journal was reopened) or when it failed.
func (l *RelayLink) renegotiateOutbox() {
	box := l.currentEventOutbox()
	if box == nil {
		return
	}
	epoch := l.eventEpoch.Load()
	if n := l.outboxNegotiated.Load(); n != nil && n.box == box && (n.ok || n.epoch != epoch) {
		return
	}
	if u := l.dmUsage; u != nil {
		u.commitMu.Lock()
		defer u.commitMu.Unlock()
	}
	if l.outboxNegotiatedFor(epoch, box) || l.currentEventOutbox() != box || l.eventEpoch.Load() != epoch {
		return
	}
	l.negotiateOutboxLocked(box, epoch)
}

// negotiateOutboxLocked negotiates box for connection epoch: before hello.ack it withdraws the
// previous connection's epoch; after it, it applies the acknowledged capabilities and retires
// what the relay can no longer consume. Only success opens the write pump's outbox lane.
// Caller holds the usage ledger's commit lock when a ledger exists.
func (l *RelayLink) negotiateOutboxLocked(box *eventOutbox, epoch uint64) {
	u := l.dmUsage
	ack := l.outboxAck.Load()
	acked := u != nil && ack != nil && ack.epoch == epoch
	if err := box.negotiateEpoch(acked && u.epochCap.Load()); err != nil {
		l.logEventOutboxError("negotiating the event outbox epoch failed", err, wire.TypeHelloAck)
		l.outboxNegotiated.Store(&outboxNegotiation{epoch: epoch, box: box})
		return
	}
	l.outboxNegotiated.Store(&outboxNegotiation{epoch: epoch, box: box, ok: true})
	l.signalEventOutbox()
	if !acked {
		return
	}
	summaries, restarts := !u.summaryCap.Load(), !ack.restarts
	if summaries || restarts {
		l.retireDMUsageSummaries(box, u, summaries, restarts)
	}
}
func (l *RelayLink) onDMHelloAck(ack wire.HelloAck) {
	u := l.dmUsage
	if u == nil {
		return
	}
	u.mu.Lock()
	u.contextCap.Store(wire.HasCap(ack.Caps, wire.CapSessionContextNotice))
	u.summaryCap.Store(wire.HasCap(ack.Caps, wire.CapSessionUsageSummary) && u.loadErr == nil && (l.cfg == nil || u.disk.MachineID == l.cfg.MachineID))
	u.epochCap.Store(wire.HasCap(ack.Caps, wire.CapDaemonOutboxEpoch))
	u.modelsCap.Store(wire.HasCap(ack.Caps, wire.CapSessionUsageModels))
	u.sent = map[string]usageSentState{}
	// Even an unchanged absolute resync must advance revision: relay treats rev<=cur as duplicate.
	for _, r := range u.disk.Records {
		if r.Report.Final {
			continue
		}
		r.Report.Revision++
		u.dirty = true
	}
	contexts := make([]wire.SessionContext, 0, len(u.contexts))
	for _, v := range u.contexts {
		contexts = append(contexts, v)
	}
	u.mu.Unlock()
	// Journal negotiation and retirement can wait on storage independently of the read and write pumps.
	epoch := l.eventEpoch.Load()
	l.outboxAck.Store(&outboxAckState{epoch: epoch, restarts: wire.HasCap(ack.Caps, wire.CapDaemonRestartReceipts)})
	go func() {
		u.commitMu.Lock()
		defer u.commitMu.Unlock()
		box := l.currentEventOutbox()
		if box == nil || l.eventEpoch.Load() != epoch {
			return
		}
		l.negotiateOutboxLocked(box, epoch)
	}()
	for _, v := range contexts {
		f, err := wire.NewFrame(wire.TypeSessionContext, v)
		if err == nil {
			l.enqueueOrdinaryJSON(f)
			if !u.contextCap.Load() {
				legacy, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{SessionID: v.SessionID, NativeSessionID: v.SessionID, Source: "native.context", EventID: "context", Kind: "context", ContextUsed: v.Used, ContextWindow: v.Window, At: time.Now().UTC()})
				if err == nil {
					_ = l.recordDMUsage(legacy)
				}
			}
		}
	}
	l.signalEventOutbox()
}

func (l *RelayLink) recordDMUsage(frame wire.Frame) bool {
	if l.dmUsage == nil {
		return false
	}
	var in localUsageInput
	if frame.Decode(&in) != nil {
		return false
	}
	if err := l.dmUsage.record(in, time.Now().UTC()); err != nil {
		l.logEventOutboxError("记录本机原生用量失败", err, wire.TypeSessionUsage)
		return false
	}
	if in.Kind == "context" && !l.dmUsage.contextCap.Load() {
		// Strip in-process cursor before preserving the old relay's context notice path.
		f, err := wire.NewFrame(wire.TypeSessionUsage, in.SessionUsage)
		if err != nil {
			return false
		}
		return l.emitDMCritical(f)
	}
	return true
}

// usageSourceNeedsModelsCap：这两个来源旧 relay 不认，会整份拒收；只发给声明了 CapSessionUsageModels 的 relay。
func usageSourceNeedsModelsCap(source string) bool {
	return source == wire.UsageSourceDSHProjCache || source == wire.UsageSourceOpenCodePlugin
}

func (l *RelayLink) dmCanSendUsage() bool { return l.dmUsage != nil && l.dmUsage.summaryCap.Load() }
func (l *RelayLink) dmOutbound(f wire.Frame) wire.Frame {
	if l.dmUsage == nil || !l.dmUsage.epochCap.Load() {
		f.OutboxEpoch = ""
	}
	return f
}

// Called by the existing writer wake/retry clock; it creates no polling loop.
func (l *RelayLink) flushDMUsage(now time.Time) {
	u := l.dmUsage
	if u == nil {
		return
	}
	u.mu.Lock()
	scan := u.lastExpiryScan.IsZero() || now.Sub(u.lastExpiryScan) >= time.Second
	if scan {
		u.lastExpiryScan = now
	}
	u.mu.Unlock()
	if scan {
		l.expireDMUsageSummaries(now)
	}
	box := l.currentEventOutbox()
	if err := u.flush(now, false); err != nil {
		l.logEventOutboxError("本机用量检查点落盘失败", err, wire.TypeSessionUsageSummary)
		return
	}
	u.mu.Lock()
	if !u.summaryCap.Load() {
		u.mu.Unlock()
		return
	}
	reports := []wire.SessionUsageReport{}
	modelsCap := u.modelsCap.Load()
	for id, r := range u.disk.Records {
		if r.Rejected || !modelsCap && usageSourceNeedsModelsCap(r.Report.Source) {
			continue
		}
		previous := u.sent[id]
		if r.Report.Final {
			if r.SummaryQueued < r.Report.Revision && (box == nil || !box.hasUsageSummary(id, r.Report.LedgerEpoch)) {
				report := r.Report
				report.Mode = "absolute"
				report.PrevRevision = 0
				reports = append(reports, report)
			}
			continue
		}
		if previous.Report.Revision == r.Report.Revision || !previous.At.IsZero() && now.Sub(previous.At) < 15*time.Second {
			continue
		}
		report := usageDelta(r.Report, previous.Report)
		report.At = now
		reports = append(reports, report)
	}
	u.mu.Unlock()
	if !modelsCap {
		for i := range reports {
			reports[i].Models = nil
		}
	}
	// Never acquire the causal send lock while holding the ledger lock: terminal
	// commits take the causal lock first, then the ledger lock, then the journal.
	for _, report := range reports {
		if !u.summaryCap.Load() {
			return
		}
		typ := wire.TypeSessionUsageDelta
		if report.Final {
			typ = wire.TypeSessionUsageSummary
		}
		f, err := wire.NewFrame(typ, report)
		if err != nil {
			continue
		}
		accepted := false
		if report.Final {
			accepted = l.emitDMCritical(f)
		} else {
			accepted = l.enqueueOrdinaryJSON(f) == 1
		}
		if !accepted {
			continue
		}
		u.mu.Lock()
		if r := u.disk.Records[report.NativeSessionID]; r != nil && r.Report.LedgerEpoch == report.LedgerEpoch {
			if report.Final && u.summaryCap.Load() {
				r.SummaryQueued = report.Revision
				u.dirty = true
			} else if !report.Final {
				previous := u.sent[report.NativeSessionID]
				previous.Report = report
				// sent state must retain the full snapshot, not delta buckets.
				if r.Report.Revision == report.Revision {
					previous.Report = r.Report
				} else {
					// A concurrent intake advanced the aggregate. Rebase with an absolute next time.
					previous.Report = wire.SessionUsageReport{}
				}
				previous.At = now
				u.sent[report.NativeSessionID] = previous
			}
		}
		u.mu.Unlock()
	}
}

func (l *RelayLink) resyncDMUsage(request wire.SessionUsageResync, now time.Time) {
	u := l.dmUsage
	if u == nil {
		return
	}
	u.mu.Lock()
	if !u.summaryCap.Load() {
		u.mu.Unlock()
		return
	}
	r := u.disk.Records[request.NativeSessionID]
	if r == nil || r.Report.Final || r.Report.SessionID != request.SessionID || request.LedgerEpoch != "" && request.LedgerEpoch != r.Report.LedgerEpoch {
		u.mu.Unlock()
		return
	}
	previous := u.sent[request.NativeSessionID]
	if !previous.ResyncAt.IsZero() && now.Sub(previous.ResyncAt) < 10*time.Second {
		u.mu.Unlock()
		return
	}
	report := r.Report
	report.Revision++
	report.Mode = "absolute"
	report.PrevRevision = 0
	report.At = now
	r.Report.Revision = report.Revision
	r.Report.At = now
	u.dirty = true
	// Reserve the rate slot before releasing the lock. Failed sends retain the
	// fact locally; the next normal frame/resync can recover it.
	previous.ResyncAt = now
	u.sent[request.NativeSessionID] = previous
	u.mu.Unlock()
	f, err := wire.NewFrame(wire.TypeSessionUsageDelta, report)
	if err != nil || !u.summaryCap.Load() || l.enqueueOrdinaryJSON(f) != 1 {
		return
	}
	u.mu.Lock()
	previous = u.sent[request.NativeSessionID]
	previous.Report = report
	previous.At = now
	u.sent[request.NativeSessionID] = previous
	u.mu.Unlock()
}

// Keep final usage and session.done inside the journal's existing atomic commit.
// A failed journal write leaves final=false; retry never launches or resumes a CLI.
func (l *RelayLink) enqueueDMTerminal(box *eventOutbox, f wire.Frame) ([]wire.Frame, error) {
	u := l.dmUsage
	// flushDMUsage may have collected a final report immediately before the
	// hello.ack withdrew capability. Recheck under the causal send lock.
	if f.Type == wire.TypeSessionUsageSummary && u != nil && !u.summaryCap.Load() {
		return nil, errors.New("relay usage summary capability unavailable")
	}
	if u == nil || f.Type != wire.TypeSessionDone {
		return box.enqueueBatch(true, f)
	}
	var done wire.SessionDone
	if err := f.Decode(&done); err != nil {
		return nil, err
	}
	u.commitMu.Lock()
	defer u.commitMu.Unlock()
	u.mu.Lock()
	defer u.mu.Unlock()
	frames := []wire.Frame{}
	finals := map[string]wire.SessionUsageReport{}
	now := time.Now().UTC()
	for _, r := range u.disk.Records {
		if r.Report.SessionID == done.SessionID {
			r.TouchedAt = now
			u.dirty = true
		}
	}
	// Commit the retention anchor before publishing the reliable final batch.
	// A later retry may refresh activity, but cannot silently extend a persisted
	// summary: its own At remains the original finalization time.
	if err := u.flushLocked(now, true); err != nil {
		if u.summaryCap.Load() {
			return nil, err
		}
		l.logEventOutboxError("旧 relay 路径的本机用量账本落盘失败", err, wire.TypeSessionUsageSummary)
	}
	if u.summaryCap.Load() {
		modelsCap := u.modelsCap.Load()
		for id, r := range u.disk.Records {
			if r.Report.SessionID != done.SessionID || !modelsCap && usageSourceNeedsModelsCap(r.Report.Source) {
				continue
			}
			report := r.Report
			report.Final = true
			report.Revision++
			report.Mode = "absolute"
			report.PrevRevision = 0
			report.At = now
			sent := report
			if !modelsCap {
				sent.Models = nil // 旧 relay 不认按模型的分桶
			}
			frame, err := wire.NewFrame(wire.TypeSessionUsageSummary, sent)
			if err != nil {
				return nil, err
			}
			frames = append(frames, frame)
			finals[id] = report
		}
	}
	frames = append(frames, f)
	u.mu.Unlock()
	stored, err := box.enqueueBatch(true, frames...)
	u.mu.Lock()
	if err != nil {
		return nil, err
	}
	for id, r := range u.disk.Records {
		if r.Report.SessionID != done.SessionID {
			continue
		}
		if report, ok := finals[id]; ok {
			r.Report = report
			r.SummaryQueued = report.Revision
		} else {
			r.Report.Final = true
			r.Report.Revision++
			r.Report.At = now
		}
		u.dirty = true
	}
	delete(u.contexts, done.SessionID)
	return stored, nil
}

func (l *RelayLink) rejectDMUsage(ack wire.DaemonEventAck) {
	u := l.dmUsage
	if u == nil || ack.IsAccepted() {
		return
	}
	box := l.currentEventOutbox()
	if box == nil {
		return
	}
	box.mu.Lock()
	var report wire.SessionUsageReport
	for _, e := range box.disk.Entries {
		if e.Frame.DeliveryID == ack.DeliveryID && e.Frame.Type == wire.TypeSessionUsageSummary {
			_ = json.Unmarshal(e.Frame.Payload, &report)
			break
		}
	}
	box.mu.Unlock()
	if report.NativeSessionID == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rejectUsageSummaryLocked(report)
}

func (u *daemonUsageState) rejectUsageSummaryLocked(report wire.SessionUsageReport) {
	if r := u.disk.Records[report.NativeSessionID]; r != nil && r.Report.LedgerEpoch == report.LedgerEpoch && !r.Rejected {
		r.Rejected = true
		r.Report.Coverage = "partial"
		r.Report.Revision++
		u.dirty = true
	}
}

// Caller holds the ledger commit lock.
func (l *RelayLink) retireDMUsageSummaries(box *eventOutbox, u *daemonUsageState, summaries, restarts bool) {
	if summaries {
		// Persist the return to the ledger before deleting its delivery. If the
		// journal write fails, hasUsageSummary still guards against requeueing it.
		matched := false
		entries := box.diskSnapshot().Entries
		u.mu.Lock()
		for _, entry := range entries {
			if entry.Frame.Type != wire.TypeSessionUsageSummary {
				continue
			}
			var report wire.SessionUsageReport
			if entry.Frame.Decode(&report) != nil {
				continue
			}
			if r := u.disk.Records[report.NativeSessionID]; r != nil && r.Report.LedgerEpoch == report.LedgerEpoch {
				matched = true
				if r.SummaryQueued != 0 {
					r.SummaryQueued = 0
					u.dirty = true
				}
			}
		}
		if matched {
			if err := u.flushLocked(time.Now().UTC(), true); err != nil {
				l.logEventOutboxError("failed to return queued usage summaries to the ledger", err, wire.TypeSessionUsageSummary)
				summaries = false
			}
		}
		u.mu.Unlock()
	}
	removed, err := box.retireUnconsumable(summaries, restarts)
	if err != nil {
		l.logEventOutboxError("failed to retire outbox entries after capability withdrawal", err, wire.TypeHelloAck)
		return
	}
	summaryCount, restartCount := 0, 0
	for _, frame := range removed {
		if frame.Type == wire.TypeSessionUsageSummary {
			summaryCount++
		} else {
			restartCount++
		}
		l.clearCausalBarrier(frame.DeliveryID)
	}
	if l.log != nil {
		if summaryCount > 0 {
			l.log.Warn("returned queued usage summaries to the ledger after relay capability withdrawal", zap.Int("count", summaryCount))
		}
		if restartCount > 0 {
			l.log.Warn("retired queued restart receipts after relay capability withdrawal", zap.Int("count", restartCount))
		}
	}
	if len(removed) > 0 {
		l.signalEventOutbox()
	}
}

// D29: capability withdrawal retires queued summaries immediately on hello.ack.
// Thirty-day expiry covers summaries left in the journal while disconnected.
func (l *RelayLink) expireDMUsageSummaries(now time.Time) {
	box := l.currentEventOutbox()
	if box == nil {
		return
	}
	removed, err := box.expireUsageSummaries(now)
	if err != nil {
		l.logEventOutboxError("删除超过30天的本机用量汇总失败", err, wire.TypeSessionUsageSummary)
		return
	}
	if len(removed) == 0 {
		return
	}
	l.eventCausalMu.Lock()
	for _, frame := range removed {
		delete(l.eventCausalBarriers, frame.DeliveryID)
	}
	l.publishCausalSnapshotLocked()
	l.eventCausalMu.Unlock()
	if l.log != nil {
		l.log.Warn("本机未确认用量汇总超过30天，已过期删除", zap.Int("count", len(removed)))
	}
	l.signalEventOutbox()
}

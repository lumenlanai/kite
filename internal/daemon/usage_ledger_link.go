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
		u.sent = map[string]usageSentState{}
		u.mu.Unlock()
	}
	if box := l.currentEventOutbox(); box != nil {
		_ = box.negotiateEpoch(false)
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
	// Journal fsync stays off the read pump. Serialize with terminal enqueue
	// so barriers disappear with their retired entries.
	epoch := l.eventEpoch.Load()
	go func() {
		box := l.currentEventOutbox()
		if box == nil {
			return
		}
		l.eventCausalMu.Lock()
		defer l.eventCausalMu.Unlock()
		u.mu.Lock()
		defer u.mu.Unlock()
		if l.eventEpoch.Load() != epoch {
			return
		}
		if err := box.negotiateEpoch(u.epochCap.Load()); err != nil {
			l.logEventOutboxError("协商 outbox 纪元落盘失败", err, wire.TypeHelloAck)
		}
		summaries := !u.summaryCap.Load()
		restarts := !wire.HasCap(ack.Caps, wire.CapDaemonRestartReceipts)
		if summaries || restarts {
			l.retireDMUsageSummaries(box, u, summaries, restarts)
		}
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
	u.mu.Lock()
	if err := u.flushLocked(now, false); err != nil {
		u.mu.Unlock()
		l.logEventOutboxError("本机用量检查点落盘失败", err, wire.TypeSessionUsageSummary)
		return
	}
	if !u.summaryCap.Load() {
		u.mu.Unlock()
		return
	}
	reports := []wire.SessionUsageReport{}
	for id, r := range u.disk.Records {
		if r.Rejected {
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
		stored, err := box.Enqueue(f)
		if err != nil {
			return nil, err
		}
		return []wire.Frame{stored}, nil
	}
	var done wire.SessionDone
	if err := f.Decode(&done); err != nil {
		return nil, err
	}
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
		for id, r := range u.disk.Records {
			if r.Report.SessionID != done.SessionID {
				continue
			}
			report := r.Report
			report.Final = true
			report.Revision++
			report.Mode = "absolute"
			report.PrevRevision = 0
			report.At = now
			frame, err := wire.NewFrame(wire.TypeSessionUsageSummary, report)
			if err != nil {
				return nil, err
			}
			frames = append(frames, frame)
			finals[id] = report
		}
	}
	frames = append(frames, f)
	stored, err := box.EnqueueBatch(frames...)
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

// Caller holds the causal send and ledger locks.
func (l *RelayLink) retireDMUsageSummaries(box *eventOutbox, u *daemonUsageState, summaries, restarts bool) {
	if summaries {
		// Persist the return to the ledger before deleting its delivery. If the
		// journal write fails, hasUsageSummary still guards against requeueing it.
		matched := false
		box.mu.Lock()
		for _, entry := range box.disk.Entries {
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
		box.mu.Unlock()
		if matched {
			if err := u.flushLocked(time.Now().UTC(), true); err != nil {
				l.logEventOutboxError("failed to return queued usage summaries to the ledger", err, wire.TypeSessionUsageSummary)
				summaries = false
			}
		}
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
		delete(l.eventCausalBarriers, frame.DeliveryID)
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
	l.eventCausalMu.Unlock()
	if l.log != nil {
		l.log.Warn("本机未确认用量汇总超过30天，已过期删除", zap.Int("count", len(removed)))
	}
	l.signalEventOutbox()
}

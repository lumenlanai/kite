package relay

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type infINState struct {
	claimMu      sync.Mutex
	claimBackoff *schedule.Backoff
	pendingKick  bool
}

func (s *infINState) init(a *App) error {
	_ = inMetrics()
	if r, ok := a.terminalInbox.(*mysqlTerminalEventInbox); ok {
		r.watermarkOnly.Store(a.cfg != nil && a.cfg.Inf.InboxWatermarkOnly)
		r.expiredMachines = func(before time.Time) []string {
			var ids []string
			for _, m := range a.registry.List() {
				if !m.Online && m.LastSeen.Before(before) {
					ids = append(ids, m.ID)
				}
			}
			return ids
		}
	}
	return nil
}

type terminalINMetrics struct {
	gaps          *prometheus.CounterVec
	below         prometheus.Counter
	claimFailures *prometheus.CounterVec
	claimSeconds  prometheus.Histogram
	claimBackoff  prometheus.Gauge
}

var terminalINMetricOnce sync.Once
var terminalINMetricSet terminalINMetrics

func inMetrics() *terminalINMetrics {
	terminalINMetricOnce.Do(func() {
		terminalINMetricSet = terminalINMetrics{
			gaps:          prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_terminal_inbox_seq_gaps_total", Help: "Accepted noncontiguous reliable sequence heads."}, []string{"reason"}),
			below:         prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_terminal_inbox_seq_below_watermark_total", Help: "Replays below the durable admission head."}),
			claimFailures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_terminal_inbox_claim_failures_total", Help: "Failed background inbox claim rounds."}, []string{"reason"}),
			claimSeconds:  prometheus.NewHistogram(prometheus.HistogramOpts{Name: "kite_relay_terminal_inbox_claim_duration_seconds", Help: "Background claim duration."}),
			claimBackoff:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "kite_relay_terminal_inbox_claim_backoff_seconds", Help: "Background claim backoff."}),
		}
		m := Metrics()
		m.reg.MustRegister(terminalINMetricSet.gaps, terminalINMetricSet.below, terminalINMetricSet.claimFailures, terminalINMetricSet.claimSeconds, terminalINMetricSet.claimBackoff)
	})
	return &terminalINMetricSet
}

func (a *App) claimTerminalInboxRound(ctx context.Context, now time.Time) (*TerminalInboxEvent, error) {
	a.claimMu.Lock()
	defer a.claimMu.Unlock()
	if a.claimBackoff == nil {
		a.claimBackoff = schedule.NewBackoff("terminal.inbox.claim", schedule.RetryPolicy{InitialInterval: 250 * time.Millisecond, Multiplier: 2, MaxInterval: 30 * time.Second})
	}
	if !a.claimBackoff.Ready(now) {
		a.pendingKick = true
		return nil, nil
	}
	a.pendingKick = false
	start := time.Now()
	event, err := a.terminalInbox.ClaimReady(ctx, terminalLeaseClaimOwner(a.terminalInboxWorkerID), now, terminalInboxLease)
	inMetrics().claimSeconds.Observe(time.Since(start).Seconds())
	if err != nil {
		failedAt := now.Add(time.Since(start))
		next := a.claimBackoff.Fail(failedAt)
		reason := "other"
		if terminalInboxClaimRetryable(err) {
			reason = "retryable"
		}
		inMetrics().claimFailures.WithLabelValues(reason).Inc()
		inMetrics().claimBackoff.Set(next.Sub(failedAt).Seconds())
	} else {
		a.claimBackoff.Succeed()
		inMetrics().claimBackoff.Set(0)
	}
	return event, err
}

func (a *App) acceptInboxUsage(machine string, conn *wsConn, frame wire.Frame) bool {
	e, err := newTerminalInboxEvent(machine, frame, time.Now())
	if err != nil {
		a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
		a.log.Warn("relay: 拒绝非法 reliable usage frame",
			zap.String("machine", machine), zap.String("delivery", frame.DeliveryID), zap.Error(err))
		if frame.DeliveryID == "" {
			return a.closeDaemonForReliableFrame(machine, frame, daemonCloseInvalidFrameNoDelivery, err)
		}
		return a.enqueueTerminalEventAck(machine, conn, frame.DeliveryID, false, "delivery_conflict")
	}
	if _, ok := a.terminalInbox.(interface {
		LookupEvent(context.Context, TerminalInboxEvent) (*TerminalInboxEvent, error)
	}); !ok {
		return a.acceptUsageWithoutTelemetry(machine, conn, frame)
	}
	// Persist the identity of a negative ACK as well as a positive one.
	if sess, ok := a.sessions.Get(e.SessionID); ok && sess.MachineID != machine {
		e.Status = terminalInboxDead
		e.LastError = acknowledgedTerminalQuarantineDeadPrefix + "session belongs to another machine identity"
	}
	result, err := a.terminalInbox.Put(context.Background(), e)
	if err != nil {
		return a.closeDaemonForReliableFrame(machine, frame, daemonCloseInboxPutFailed, err)
	}
	if result == terminalInboxConflict {
		a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
		a.log.Warn("relay: reliable usage delivery/seq 冲突，拒绝事件",
			zap.String("machine", machine), zap.String("delivery", frame.DeliveryID),
			zap.Int64("sessionSeq", frame.SessionSeq))
		return a.enqueueTerminalEventAck(machine, conn, frame.DeliveryID, false, "delivery_conflict")
	}
	accepted, reason := true, ""
	if e.Status == terminalInboxDead {
		accepted = false
		reason = terminalRejectionReason(e.LastError)
	}
	if result == terminalInboxDuplicate {
		old, lookupErr := terminalInboxLookupEvent(context.Background(), a.terminalInbox, e)
		if lookupErr != nil {
			return a.closeDaemonForReliableFrame(machine, frame, daemonCloseInboxLookupFailed, lookupErr)
		}
		if old != nil {
			accepted = true
			reason = ""
		}
		if old != nil && old.Status == terminalInboxDead && stringsHasTerminalRejection(old.LastError) {
			accepted = false
			reason = terminalRejectionReason(old.LastError)
		}
	}
	a.metrics.actionUsageDropped.WithLabelValues("ingress").Inc()
	if sess, ok := a.sessions.Get(e.SessionID); ok && sess.MachineID == machine {
		var u wire.SessionUsage
		if frame.Decode(&u) == nil {
			a.noteUsageContextPressure(sess, u)
		}
	}
	return a.enqueueTerminalEventAck(machine, conn, frame.DeliveryID, accepted, reason)
}
func stringsHasTerminalRejection(reason string) bool {
	return len(reason) >= len(acknowledgedTerminalInboxDeadPrefix) && reason[:len(acknowledgedTerminalInboxDeadPrefix)] == acknowledgedTerminalInboxDeadPrefix
}

// Only the relay-side context notice is bridged here; accounting belongs to US.
func (a *App) noteInboxContext(machine string, f wire.Frame) {
	if f.Type != wire.TypeSessionContext {
		return
	}
	var e wire.SessionContext
	if f.Decode(&e) != nil {
		return
	}
	sess, ok := a.daemonSessionForEvent(machine, e.SessionID, wire.TypeSessionContext)
	if !ok {
		return
	}
	a.noteUsageContextPressure(sess, wire.SessionUsage{SessionID: e.SessionID, Kind: "context", Source: "native.context", NativeSessionID: e.SessionID, EventID: "context-notice", ContextUsed: e.Used, ContextWindow: e.Window, At: time.Now()})
}

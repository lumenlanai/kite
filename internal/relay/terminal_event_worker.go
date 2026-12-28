package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type permanentTerminalInboxError struct{ err error }

func (e permanentTerminalInboxError) Error() string { return e.err.Error() }
func (e permanentTerminalInboxError) Unwrap() error { return e.err }

func terminalInboxPermanent(format string, args ...any) error {
	return permanentTerminalInboxError{err: fmt.Errorf(format, args...)}
}

func isPermanentTerminalInboxError(err error) bool {
	var target permanentTerminalInboxError
	return errors.As(err, &target)
}

type acknowledgedPermanentTerminalInboxError struct{ permanentTerminalInboxError }

const (
	acknowledgedTerminalInboxDeadPrefix      = "acknowledged terminal rejection: "
	acknowledgedTerminalAdmissionDeadPrefix  = acknowledgedTerminalInboxDeadPrefix + "admission: "
	acknowledgedTerminalQuarantineDeadPrefix = acknowledgedTerminalInboxDeadPrefix + "quarantine: "
)

func (e acknowledgedPermanentTerminalInboxError) Unwrap() error {
	return e.permanentTerminalInboxError
}

func terminalInboxPermanentAck(format string, args ...any) error {
	return acknowledgedPermanentTerminalInboxError{permanentTerminalInboxError{
		err: fmt.Errorf(acknowledgedTerminalAdmissionDeadPrefix+format, args...),
	}}
}

func sameTerminalEventSemantics(left, right wire.Frame) bool {
	left.Seq, right.Seq = 0, 0
	left.MachineID, right.MachineID = "", ""
	left.DeliveryID, right.DeliveryID = "", ""
	left.SessionSeq, right.SessionSeq = 0, 0
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

// acceptReliableTerminalFrame 是 daemon ACK 的唯一出口。返回 false 会关闭连接且不 ACK；
// daemon 保留磁盘 outbox，重连后重投。已受理和同摘要重投回肯定确认，
// 永久不可受理（冲突或非法）且有 delivery ID 时回否定确认。无法确认、写库失败和未协商能力仍断开。
func (a *App) acceptReliableTerminalFrame(machineID string, conn *wsConn, frame wire.Frame) bool {
	if conn == nil || !conn.eventAckCap || !a.terminalInboxReady || a.terminalInbox == nil || !a.terminalInbox.Durable() {
		a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
		return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseAckNotNegotiated, nil)
	}
	if r, ok := a.terminalInbox.(*mysqlTerminalEventInbox); ok {
		r.watermarkOnly.Store(a.cfg != nil && a.cfg.Inf.InboxWatermarkOnly)
	}
	if frame.Type == wire.TypeSessionUsageSummary {
		return a.acceptUsageSummaryUS(machineID, conn, frame)
	}
	if frame.Type == wire.TypeSessionUsage {
		return a.acceptInboxUsage(machineID, conn, frame)
	}
	now := time.Now()
	event, err := newTerminalInboxEvent(machineID, frame, now)
	if err != nil {
		a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
		a.log.Warn("relay: 拒绝非法 reliable terminal frame",
			zap.String("machine", machineID), zap.String("type", string(frame.Type)),
			zap.String("delivery", frame.DeliveryID), zap.Error(err))
		if frame.DeliveryID == "" {
			return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseInvalidFrameNoDelivery, err)
		}
		return a.enqueueTerminalEventAck(machineID, conn, frame, false, "delivery_conflict")
	}
	// 已知 session 明确属于另一机器是安全冲突；未知 session 则仍 durable 接管并 ACK。
	// 后者常见于 relay 已收尸/用户已删除、daemon 离线后才补 session.done。worker 会
	// 保持 pending 并告警，且 FIFO 仅挡这个不存在的 session，不得用它自我 DoS 整台机。
	quarantine := false
	if sess, ok := a.sessions.Get(event.SessionID); ok && sess.MachineID != machineID {
		// A daemon re-enrollment changes machine identity while its disk outbox can
		// legitimately retain old-session entries.  No-ACK/disconnect would poison every
		// reconnect forever.  Durably quarantine and ACK without applying cross-machine
		// state; the dead row remains auditable.
		quarantine = true
		event.Status = terminalInboxDead
		// Persist the explicit ACK contract. If the first ACK is lost and the
		// conflicting session is then deleted, an exact started replay reaches the
		// duplicate barrier path and must still release the daemon's FIFO.
		event.LastError = acknowledgedTerminalQuarantineDeadPrefix + "session belongs to another machine identity"
		a.log.Warn("relay: reliable terminal frame 来源机器与会话不匹配，durable 隔离并 ACK",
			zap.String("machine", machineID), zap.String("session", event.SessionID),
			zap.String("delivery", event.DeliveryID))
	}
	if _, ok := a.sessions.Get(event.SessionID); !ok {
		a.noteTerminalBeforeRegistration(event)
		// session.started 本身就是登记：它到达时 relay 里当然还没有这个会话，不是异常，不告警（C21 R3）。
		if event.Type != wire.TypeSessionStarted {
			a.log.Warn("relay: durable 接管未知 session 的终态，等待会话恢复或人工处置",
				zap.String("machine", machineID), zap.String("session", event.SessionID),
				zap.String("delivery", event.DeliveryID))
		}
	}
	putCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	result, err := a.terminalInbox.Put(putCtx, event)
	cancel()
	if err != nil {
		return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseInboxPutFailed, err)
	}
	switch result {
	case terminalInboxAccepted:
		a.metrics.terminalInboxEvents.WithLabelValues("accepted").Inc()
		if quarantine {
			a.metrics.terminalInboxDead.Inc()
		} else {
			a.metrics.terminalInboxPending.Inc()
		}
	case terminalInboxDuplicate:
		a.metrics.terminalInboxEvents.WithLabelValues("duplicate").Inc()
	case terminalInboxConflict:
		a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
		a.log.Warn("relay: reliable terminal delivery/seq 冲突，拒绝事件",
			zap.String("machine", machineID), zap.String("delivery", frame.DeliveryID),
			zap.Int64("sessionSeq", frame.SessionSeq))
		return a.enqueueTerminalEventAck(machineID, conn, frame, false, "delivery_conflict")
	default:
		return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseInboxPutFailed,
			fmt.Errorf("unknown terminal inbox put result %d", result))
	}
	if result == terminalInboxDuplicate {
		old, lookupErr := terminalInboxLookupEvent(context.Background(), a.terminalInbox, event)
		if lookupErr != nil {
			return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseInboxLookupFailed, lookupErr)
		}
		if old != nil && (old.Status == terminalInboxApplied || old.Type != wire.TypeSessionStarted && !(old.Status == terminalInboxDead && strings.HasPrefix(old.LastError, acknowledgedTerminalInboxDeadPrefix))) {
			return a.enqueueTerminalEventAck(machineID, conn, frame, true, "")
		}
		if old != nil && old.Status == terminalInboxDead && strings.HasPrefix(old.LastError, acknowledgedTerminalInboxDeadPrefix) {
			return a.enqueueTerminalEventAck(machineID, conn, frame, false, terminalRejectionReason(old.LastError))
		}
	}
	if quarantine {
		return a.enqueueTerminalEventAck(machineID, conn, frame, false,
			"session belongs to another machine identity")
	}
	if event.Type == wire.TypeSessionStarted {
		// Durable ingress already runs in the bounded asynchronous worker pool;
		// waiting here does not block the socket's heartbeat reader. Session outbox
		// entries are sent once per connection, so relay must retry a busy barrier.
		retryCtx, retryCancel := context.WithCancel(context.Background())
		defer retryCancel()
		// Disconnection must interrupt a pending retry immediately, without leaving
		// a goroutine behind after the request returns or its budget expires.
		go func() {
			select {
			case <-conn.closed:
				retryCancel()
			case <-retryCtx.Done():
			}
		}()
		var outcome barrierOutcome
		lastWait := ""
		_ = schedule.Retry(retryCtx, "terminal.inbox.barrier", schedule.RetryPolicy{
			InitialInterval: 250 * time.Millisecond, Multiplier: 2,
			MaxInterval: time.Second, Budget: terminalInboxBarrierBusyBudget,
		}, func(ctx context.Context) (bool, error) {
			outcome = a.applySessionStartedBarrier(ctx, event)
			if outcome.Wait == "" {
				return false, nil
			}
			if outcome.Wait != lastWait {
				lastWait = outcome.Wait
				a.metrics.terminalInboxBarrierWaits.WithLabelValues(outcome.Wait).Inc()
				a.logStartedBarrierWait("relay: session.started barrier waiting; connection kept", event, outcome)
			}
			// 「还没轮到」「被占着」是进行中状态：踢一下 worker 让前驱尽快结掉，再等（I2）。
			a.kickTerminalInbox()
			return true, errTerminalInboxClaimBusy
		})
		if outcome.Ack {
			return a.enqueueTerminalEventAck(machineID, conn, frame, outcome.Accepted, outcome.Reason)
		}
		// 预算耗尽或连接已关：不关连接、不发确认。行仍是 barrier（或租约中），
		// available_at 一到由后台 worker 结掉并主动确认（I3）。
		select {
		case <-conn.closed:
			a.metrics.terminalInboxBarrierHandoffs.WithLabelValues("disconnected").Inc()
		default:
			a.metrics.terminalInboxBarrierBusyTimeouts.Inc()
			a.metrics.terminalInboxBarrierHandoffs.WithLabelValues("budget").Inc()
		}
		a.logStartedBarrierWait("relay: session.started barrier handed off to the inbox worker", event, outcome)
		return true

	} else if result == terminalInboxAccepted {
		a.kickTerminalInbox()
	}
	return a.enqueueTerminalEventAck(machineID, conn, frame, true, "")
}

// terminalInboxBarrierBusyBudget 是 started 同步等待的上限，也是 barrier 行交给后台
// worker 之前的 available_at 偏移。仅供测试调小。
var terminalInboxBarrierBusyBudget = 30 * time.Second

type barrierOutcome struct {
	Ack      bool   // true：按 Accepted/Reason 回确认
	Accepted bool   // ACK 为 true，NACK 为 false
	Reason   string // NACK 原因
	Wait     string // 非空：暂不确认，值为 terminalInboxWait* 等待码
	Blocker  terminalInboxClaim
	Err      error // 等待时最近一次错误，只用于日志
}

// applySessionStartedBarrier 把 receipt ACK 提升为“session 已持久、可路由”栅栏。daemon
// 会等待 started delivery ACK 后再放行后续 output；因此只有 exact history、SessionStore
// 与 inbox applied 三者都成功后才回肯定确认。结局只有两类：确认（ACK/NACK）
// 或等待（带等待码），不存在「关连接」。
func (a *App) applySessionStartedBarrier(ctx context.Context, event TerminalInboxEvent) barrierOutcome {
	claimCtx, claimCancel := context.WithTimeout(ctx, 10*time.Second)
	claimOwner := terminalLeaseClaimOwner(a.terminalInboxWorkerID)
	claim, err := a.terminalInbox.ClaimDelivery(claimCtx, event.MachineID, event.DeliveryID,
		claimOwner, time.Now(), terminalInboxLease)
	claimCancel()
	if err != nil {
		if errors.Is(err, errTerminalInboxClaimBusy) {
			return barrierOutcome{Wait: terminalInboxWaitLock, Err: err}
		}
		return barrierOutcome{Wait: terminalInboxWaitStore, Err: err}
	}
	if !claim.Claimed {
		if claim.Wait != "" {
			return barrierOutcome{Wait: claim.Wait, Blocker: claim}
		}
		lookupCtx, lookupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		existing, lookupErr := terminalInboxLookupEvent(lookupCtx, a.terminalInbox, event)
		lookupCancel()
		if lookupErr != nil {
			return barrierOutcome{Wait: terminalInboxWaitStore, Err: lookupErr}
		}
		if existing == nil {
			return barrierOutcome{Wait: terminalInboxWaitStore, Err: errors.New("session.started inbox row not found")}
		}
		switch existing.Status {
		case terminalInboxApplied:
			return barrierOutcome{Ack: true, Accepted: true}
		case terminalInboxDead:
			// 不论有没有确认前缀（旧版 relay 写下的 dead 行没有）一律 NACK（F-AGY3 P1）。
			return barrierOutcome{Ack: true, Reason: terminalRejectionReason(existing.LastError)}
		default:
			// barrier/pending/processing：别处正在结掉它，与「被占着」同样等待。
			return barrierOutcome{Wait: terminalInboxWaitLeased}
		}
	}
	event.LeaseOwner = claimOwner
	return a.settleClaimedSessionStarted(ctx, event)
}

// settleClaimedSessionStarted 处理已持租约的 started 行，同步栅栏与后台 worker 共用。
// 永久错误一律加确认前缀落 dead 并 NACK；非永久错误放回 barrier 按退避等待。
// parent 是同步预算或调度任务的上下文：预算用尽或调度取消时 apply 与续租一并退出，
// 结局按暂错放回 barrier；之后的落库确认用独立的短时上下文写完。
func (a *App) settleClaimedSessionStarted(parent context.Context, event TerminalInboxEvent) barrierOutcome {
	applyCtx, applyCancel := context.WithCancel(parent)
	leaseResult := make(chan error, 1)
	go a.renewTerminalInboxLease(applyCtx, applyCancel, event, leaseResult)
	applyErr := a.applyReliableSessionStarted(applyCtx, event)
	applyCancel()
	leaseErr := <-leaseResult
	if leaseErr != nil {
		a.metrics.terminalInboxApplyFails.Inc()
		a.log.Error("relay: session.started barrier apply 期间 lease 续租失败",
			zap.String("machine", event.MachineID), zap.String("delivery", event.DeliveryID), zap.Error(leaseErr))
		return barrierOutcome{Wait: terminalInboxWaitStore, Err: leaseErr}
	}
	if applyErr != nil {
		a.metrics.terminalInboxApplyFails.Inc()
		mutationCtx, mutationCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer mutationCancel()
		if isPermanentTerminalInboxError(applyErr) {
			reason := applyErr.Error()
			if !strings.HasPrefix(reason, acknowledgedTerminalInboxDeadPrefix) {
				reason = acknowledgedTerminalAdmissionDeadPrefix + reason
			}
			if len(reason) > 1024 {
				reason = reason[:1024]
			}
			if markErr := a.terminalInbox.MarkDead(mutationCtx, event.MachineID, event.DeliveryID,
				event.LeaseOwner, reason, time.Now()); markErr != nil {
				return barrierOutcome{Wait: terminalInboxWaitStore, Err: markErr}
			}
			a.metrics.terminalInboxDead.Inc()
			a.metrics.terminalInboxPending.Dec()
			return barrierOutcome{Ack: true, Reason: terminalRejectionReason(reason)}
		}
		reason := applyErr.Error()
		if len(reason) > 1024 {
			reason = reason[:1024]
		}
		retryAt := time.Now().Add(terminalInboxRetryDelay(event.Attempts + 1))
		if releaseErr := a.terminalInbox.ReleaseBarrier(mutationCtx, event.MachineID, event.DeliveryID,
			event.LeaseOwner, reason, retryAt); releaseErr != nil {
			return barrierOutcome{Wait: terminalInboxWaitStore, Err: releaseErr}
		}
		// Transient errors keep retrying and keep blocking the session, as for every
		// other inbox event; each round is counted and logged so a stuck start shows.
		a.metrics.terminalInboxStartedRetries.Inc()
		a.log.Warn("relay: session.started apply failed transiently; released for retry",
			zap.String("machine", event.MachineID), zap.String("session", event.SessionID),
			zap.String("delivery", event.DeliveryID), zap.Int64("sessionSeq", event.SessionSeq),
			zap.Int("attempt", event.Attempts+1), zap.Time("retryAt", retryAt), zap.Error(applyErr))
		return barrierOutcome{Wait: terminalInboxWaitApplyRetry, Err: applyErr}
	}
	markCtx, markCancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := a.terminalInbox.MarkApplied(markCtx, event.MachineID, event.DeliveryID,
		event.LeaseOwner, time.Now())
	markCancel()
	if err != nil {
		a.metrics.terminalInboxApplyFails.Inc()
		return barrierOutcome{Wait: terminalInboxWaitStore, Err: err}
	}
	a.metrics.terminalInboxPending.Dec()
	return barrierOutcome{Ack: true, Accepted: true}
}

func (a *App) logStartedBarrierWait(msg string, event TerminalInboxEvent, outcome barrierOutcome) {
	a.log.Warn(msg,
		zap.String("machine", event.MachineID), zap.String("session", event.SessionID),
		zap.String("delivery", event.DeliveryID), zap.Int64("sessionSeq", event.SessionSeq),
		zap.String("waitReason", outcome.Wait), zap.Int64("blockerSeq", outcome.Blocker.BlockerSeq),
		zap.String("blockerType", string(outcome.Blocker.BlockerType)),
		zap.String("blockerStatus", outcome.Blocker.BlockerStatus), zap.Error(outcome.Err))
}

// 可靠帧处理中仍须关整机连接的原因码（F-AGY3 R6）。只在连接级故障时用。
const (
	daemonCloseAckNotNegotiated       = "ack_not_negotiated"
	daemonCloseInvalidFrameNoDelivery = "invalid_frame_no_delivery"
	daemonCloseInboxPutFailed         = "inbox_put_failed"
	daemonCloseInboxLookupFailed      = "inbox_lookup_failed"
	daemonCloseUsageStoreFailed       = "usage_store_failed"
	daemonCloseAckEnqueueFailed       = "ack_enqueue_failed"
	daemonCloseReconcileSaveFailed    = "reconcile_save_failed"
	daemonCloseAdmissionBusy          = "admission_busy"
)

// closeDaemonForReliableFrame 写结构化 Warn 并计数，返回 false 让调用方关连接。
func (a *App) closeDaemonForReliableFrame(machineID string, frame wire.Frame, closeReason string, err error) bool {
	session, _ := terminalEventSessionID(frame)
	a.metrics.daemonConnClosed.WithLabelValues(closeReason).Inc()
	a.log.Warn("relay: 可靠事件处理失败，断开 daemon 连接",
		zap.String("machine", machineID), zap.String("session", session),
		zap.String("delivery", frame.DeliveryID), zap.String("type", string(frame.Type)),
		zap.Int64("sessionSeq", frame.SessionSeq), zap.String("closeReason", closeReason), zap.Error(err))
	return false
}

func terminalRejectionReason(lastError string) string {
	reason := strings.TrimSpace(strings.TrimPrefix(lastError, acknowledgedTerminalInboxDeadPrefix))
	reason = strings.TrimSpace(strings.TrimPrefix(reason, "admission:"))
	reason = strings.TrimSpace(strings.TrimPrefix(reason, "quarantine:"))
	if reason == "" {
		return "session start rejected"
	}
	return reason
}

// enqueueTerminalEventAck 确认 frame（被确认的原帧，日志据它带会话、类型与序号）。
// conn 为 nil 或已被顶替时（后台 worker 结掉 barrier 后主动确认）发给该机器当前连接；
// 发不出去时记 Warn 与计数并返回 false，不重试：下次重投拿 durable 结果。
func (a *App) enqueueTerminalEventAck(machineID string, conn *wsConn, frame wire.Frame, accepted bool, reason string) bool {
	ack, err := wire.NewFrame(wire.TypeDaemonEventAck, wire.DaemonEventAck{
		DeliveryID: frame.DeliveryID, Accepted: &accepted, Reason: strings.TrimSpace(reason),
	})
	if err != nil {
		return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseAckEnqueueFailed, err)
	}
	a.hub.mu.RLock()
	if conn != nil && a.hub.daemons[machineID] == conn {
		sent := conn.enqueue(ack)
		a.hub.mu.RUnlock()
		if !sent {
			return a.closeDaemonForReliableFrame(machineID, frame, daemonCloseAckEnqueueFailed,
				errors.New("daemon send queue full"))
		}
		return true
	}
	a.hub.mu.RUnlock()
	if err := a.hub.SendToDaemonChecked(machineID, ack); err != nil {
		session, _ := terminalEventSessionID(frame)
		a.metrics.terminalInboxAckUnsent.Inc()
		a.log.Warn("relay: reliable event acknowledgement not sent; the next replay gets the durable result",
			zap.String("machine", machineID), zap.String("session", session),
			zap.String("delivery", frame.DeliveryID), zap.String("type", string(frame.Type)),
			zap.Int64("sessionSeq", frame.SessionSeq), zap.Bool("accepted", accepted), zap.Error(err))
		return false
	}
	return true
}

func (a *App) kickTerminalInbox() {
	if h := a.terminalInboxSchedule.Load(); h != nil {
		h.Kick()
		return
	}
	select {
	case a.terminalInboxKick <- struct{}{}:
	default:
	}
}

func terminalInboxRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := min(attempt-1, 7)
	delay := 250 * time.Millisecond * time.Duration(1<<shift)
	return min(delay, 30*time.Second)
}

// The inbox preserves per-session FIFO. After this bounded recovery window, an unknown
// terminal event is an orphan rather than a session.started that is merely still in flight.
const terminalInboxUnknownSessionMaxAttempts = 32

const (
	terminalInboxAppliedRetention = 24 * time.Hour
	terminalInboxDeadRetention    = 7 * 24 * time.Hour
	terminalInboxStaleAge         = 24 * time.Hour
	terminalInboxPruneBatch       = 1000
	terminalInboxPrunePerMinute   = 1000
	terminalInboxPruneInterval    = time.Minute
)

// terminalInboxCountsInterval is a floor under the capacity aggregate, whatever
// schedules it (today the 5-minute metrics tick).
const terminalInboxCountsInterval = 30 * time.Second

func (a *App) terminalInboxCountsDue(now time.Time) bool {
	last := a.terminalInboxCountsAt.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < terminalInboxCountsInterval {
		return false
	}
	return a.terminalInboxCountsAt.CompareAndSwap(last, now.UnixNano())
}

func (a *App) refreshTerminalInboxPending(ctx context.Context) {
	if a.terminalInbox == nil || a.metrics == nil {
		return
	}
	count, err := a.terminalInbox.PendingCount(ctx)
	if err != nil {
		a.log.Warn("relay: 读取 terminal inbox pending 指标失败", zap.Error(err))
		return
	}
	a.metrics.terminalInboxPending.Set(float64(count))
	stale, err := a.terminalInbox.StalePendingCount(ctx, time.Now().Add(-terminalInboxStaleAge))
	if err != nil {
		a.log.Warn("relay: 读取 terminal inbox stale 指标失败", zap.Error(err))
		return
	}
	a.metrics.terminalInboxStale.Set(float64(stale))
}

// refreshTerminalInboxStored runs only on the low-frequency metrics tick.
func (a *App) refreshTerminalInboxStored(ctx context.Context) {
	if !a.terminalInboxCountsDue(time.Now()) {
		return
	}
	counts, err := a.terminalInbox.Counts(ctx)
	if err != nil {
		a.log.Warn("relay: 读取 terminal inbox tombstone 容量指标失败", zap.Error(err))
		return
	}
	a.metrics.terminalInboxStored.WithLabelValues("applied").Set(float64(counts.Applied))
	a.metrics.terminalInboxStored.WithLabelValues("dead").Set(float64(counts.Dead))
	a.metrics.terminalInboxStored.WithLabelValues("total").Set(float64(counts.Total))
}

func (a *App) terminalInboxScheduledReady() bool {
	return a.terminalInbox != nil && a.terminalInbox.Durable() && a.terminalInboxReady
}

func (a *App) startTerminalInboxSchedule(ctx context.Context) {
	if !a.terminalInboxScheduledReady() {
		return
	}
	a.terminalInboxScheduleStarted.Store(true)
	a.refreshTerminalInboxPending(ctx)
	a.kickTerminalInbox()
}

func (a *App) drainTerminalEventInbox(ctx context.Context, limit int) int {
	if a.terminalInbox == nil || !a.terminalInbox.Durable() || !a.terminalInboxReady || limit <= 0 {
		return 0
	}
	processed := 0
	for processed < limit && ctx.Err() == nil {
		now := time.Now()
		event, err := a.claimTerminalInboxRound(ctx, now)
		if err != nil {
			// A server-side execution stop (MySQL 3024) is retryable: no row was
			// leased, so the next round simply claims again.
			a.log.Warn("relay: claim terminal inbox 失败", zap.Error(err),
				zap.Bool("serverTimeout", isTerminalInboxServerTimeout(err)))
			break
		}
		if event == nil {
			break
		}
		processed++
		if event.Type == wire.TypeSessionStarted {
			a.settleStartedFromWorker(ctx, *event)
			continue
		}
		applyCtx, applyCancel := context.WithCancel(ctx)
		leaseResult := make(chan error, 1)
		go a.renewTerminalInboxLease(applyCtx, applyCancel, *event, leaseResult)
		applyErr := a.applyTerminalInboxEvent(applyCtx, *event)
		applyCancel()
		leaseErr := <-leaseResult
		if leaseErr != nil {
			a.metrics.terminalInboxApplyFails.Inc()
			a.log.Error("relay: terminal inbox apply 期间 lease 续租失败；放弃本次提交",
				zap.String("machine", event.MachineID), zap.String("delivery", event.DeliveryID), zap.Error(leaseErr))
			continue
		}
		if applyErr != nil {
			a.metrics.terminalInboxApplyFails.Inc()
			reason := applyErr.Error()
			if len(reason) > 1024 {
				reason = reason[:1024]
			}
			if isPermanentTerminalInboxError(applyErr) {
				if deadErr := a.terminalInbox.MarkDead(ctx, event.MachineID, event.DeliveryID,
					event.LeaseOwner, reason, time.Now()); deadErr != nil {
					a.log.Error("relay: terminal inbox 标记 dead 失败；lease 到期后将重试",
						zap.String("machine", event.MachineID), zap.String("delivery", event.DeliveryID), zap.Error(deadErr))
					continue
				}
				a.metrics.terminalInboxDead.Inc()
				a.metrics.terminalInboxPending.Dec()
				a.log.Error("relay: terminal inbox 确定性错误已隔离为 dead",
					zap.String("machine", event.MachineID), zap.String("session", event.SessionID),
					zap.String("delivery", event.DeliveryID), zap.Error(applyErr))
				continue
			}
			retryAt := time.Now().Add(terminalInboxRetryDelay(event.Attempts))
			if releaseErr := a.terminalInbox.Release(ctx, event.MachineID, event.DeliveryID,
				event.LeaseOwner, reason, retryAt); releaseErr != nil && !errors.Is(releaseErr, errTerminalInboxLeaseLost) {
				a.log.Warn("relay: terminal inbox 释放重试 lease 失败",
					zap.String("machine", event.MachineID), zap.String("delivery", event.DeliveryID), zap.Error(releaseErr))
			}
			a.log.Warn("relay: terminal inbox 应用失败，保留等待重试",
				zap.String("machine", event.MachineID), zap.String("session", event.SessionID),
				zap.String("delivery", event.DeliveryID), zap.Int("attempt", event.Attempts), zap.Error(applyErr))
			continue
		}
		if err := a.terminalInbox.MarkApplied(ctx, event.MachineID, event.DeliveryID,
			event.LeaseOwner, time.Now()); err != nil {
			a.metrics.terminalInboxApplyFails.Inc()
			a.log.Warn("relay: terminal inbox 标记 applied 失败；lease 到期后将幂等重试",
				zap.String("machine", event.MachineID), zap.String("delivery", event.DeliveryID), zap.Error(err))
			continue
		}
		a.metrics.terminalInboxPending.Dec()
	}
	if processed > 0 {
		a.refreshTerminalInboxPending(ctx)
	}
	return processed
}

// settleStartedFromWorker 结掉过了同步等待期的 barrier 行（F-AGY3 R5、P2）：结局与同步
// 栅栏相同，确认在 MarkApplied/MarkDead 返回之后、任何库事务之外主动发出。
func (a *App) settleStartedFromWorker(ctx context.Context, event TerminalInboxEvent) {
	outcome := a.settleClaimedSessionStarted(ctx, event)
	if !outcome.Ack {
		a.logStartedBarrierWait("relay: inbox worker left session.started waiting", event, outcome)
		return
	}
	a.enqueueTerminalEventAck(event.MachineID, nil, event.Frame, outcome.Accepted, outcome.Reason)
}

func (a *App) renewTerminalInboxLease(ctx context.Context, cancelApply context.CancelFunc,
	event TerminalInboxEvent, result chan<- error) {
	var renewErr error
	stop, err := schedule.StartRenewer(ctx, "terminal.inbox.lease", terminalInboxLease, terminalInboxLease/3, func(renewCtx context.Context) error {
		if renewErr != nil {
			return renewErr
		}
		renewErr = a.terminalInbox.RenewLease(context.WithoutCancel(renewCtx), event.MachineID, event.DeliveryID, event.LeaseOwner, time.Now(), terminalInboxLease)
		if renewErr != nil {
			cancelApply()
		}
		return renewErr
	})
	if err != nil {
		cancelApply()
		result <- err
		return
	}
	<-ctx.Done()
	stop()
	result <- renewErr
}

func (a *App) applyTerminalInboxEvent(ctx context.Context, inbox TerminalInboxEvent) error {
	if inbox.Frame.DeliveryID != inbox.DeliveryID || inbox.Frame.SessionSeq != inbox.SessionSeq ||
		inbox.Frame.Type != inbox.Type || inbox.Frame.MachineID != inbox.MachineID {
		return terminalInboxPermanent("terminal inbox envelope/frame mismatch")
	}
	switch inbox.Type {
	case wire.TypeSessionUsage:
		return a.applyStoredUsageWithoutTelemetry(inbox)
	case wire.TypeSessionRuntimeOptions:
		var event wire.SessionRuntimeOptions
		if err := inbox.Frame.Decode(&event); err != nil {
			return terminalInboxPermanent("invalid runtime snapshot: %v", err)
		}
		session, ok := a.sessions.Get(event.SessionID)
		if !ok {
			if inbox.Attempts >= terminalInboxUnknownSessionMaxAttempts {
				return terminalInboxPermanent("runtime snapshot session remained unknown after bounded recovery")
			}
			return fmt.Errorf("runtime snapshot session unavailable: %s", event.SessionID)
		}
		if session.MachineID != inbox.MachineID {
			return terminalInboxPermanent("runtime snapshot belongs to another machine")
		}
		a.canonRuntimeOptionsIn(ctx, inbox.MachineID, session.Agent, &event.Options)
		changed, err := a.sessions.SetRuntimeOptions(event.SessionID, event.Options)
		if err == nil && changed {
			a.broadcastFleet()
		}
		if err == nil && event.Options.Source == "user_switch" {
			a.switchOnUserSwitchSnapshot(event.SessionID) // 迟到的回显可能把 unconfirmed 转成 applied
		}
		if err == nil {
			if sess, ok := a.sessions.Get(event.SessionID); ok {
				if changed && a.sendNowChanged(session, sess) {
					a.pushBusyStaged(sess)
				}
				a.noteActionTelemetryFailure(a.recordActionCarrier(ctx, sess, "runtime_options", inbox.DeliveryID, event.Options.At))
			}
		}
		return err
	case wire.TypeSessionEffortState:
		var event wire.SessionEffortState
		if err := inbox.Frame.Decode(&event); err != nil {
			return terminalInboxPermanent("invalid effort state: %v", err)
		}
		session, ok := a.sessions.Get(event.SessionID)
		if !ok {
			if inbox.Attempts >= terminalInboxUnknownSessionMaxAttempts {
				return terminalInboxPermanent("effort state session remained unknown after bounded recovery")
			}
			return fmt.Errorf("effort state session unavailable: %s", event.SessionID)
		}
		if session.MachineID != inbox.MachineID {
			return terminalInboxPermanent("effort state belongs to another machine")
		}
		if (event.State != "requested" && event.State != "confirmed" && event.State != "rejected") || len(event.Requested) > 40 || len(event.Effective) > 40 {
			return terminalInboxPermanent("invalid effort state payload")
		}
		if event.Effective != "" && !wire.EffortValueValid(event.Effective) {
			event.Effective = "" // 不合法按「读不到」处理。
		}
		if a.sessions.SetEffortState(event.SessionID, event.State, event.Effective) {
			a.broadcastFleet()
		}
		return nil
	case wire.TypeSessionMCPState:
		var event wire.SessionMCPState
		if err := inbox.Frame.Decode(&event); err != nil {
			return terminalInboxPermanent("invalid mcp state: %v", err)
		}
		session, ok := a.sessions.Get(event.SessionID)
		if !ok {
			if inbox.Attempts >= terminalInboxUnknownSessionMaxAttempts {
				return terminalInboxPermanent("mcp state session remained unknown after bounded recovery")
			}
			return fmt.Errorf("mcp state session unavailable: %s", event.SessionID)
		}
		if session.MachineID != inbox.MachineID {
			return terminalInboxPermanent("mcp state belongs to another machine")
		}
		if a.applyMCPState(event.SessionID, event.ToolsAttached, sanitizeMCPState(event.MCP)) {
			a.broadcastFleet()
		}
		return nil
	case wire.TypeSessionReady:
		var event wire.SessionReady
		if err := inbox.Frame.Decode(&event); err != nil {
			return terminalInboxPermanent("invalid session.ready: %v", err)
		}
		return a.applySessionReady(inbox.MachineID, event)
	case wire.TypeSessionStarted:
		return a.applyReliableSessionStarted(ctx, inbox)
	case wire.TypeTurnStarted:
		return a.applyArbiterTurnStarted(ctx, inbox)
	case wire.TypeTurnDone:
		return a.applyReliableTurnDone(ctx, inbox)
	case wire.TypeSessionDone:
		return a.applyReliableSessionDone(ctx, inbox)
	default:
		return terminalInboxPermanent("unsupported terminal inbox type %q", inbox.Type)
	}
}

// validateTerminalSessionStartAdmissionLocked runs under machine→session lifecycle
// locks. It binds both reliable and legacy session.started payloads to the machine's
// current durable scope, and closes two resurrection windows: a queued frame cannot
// recreate a purged machine, and a deleted session ID with a lifetime 0044 tombstone
// cannot be silently recreated unless an explicit resume is still in flight. PATCH
// scope commits hold the same machine lock, so scope read and session projection form
// one ordered admission decision during relay-first mixed-version rollout as well.
func (a *App) validateTerminalSessionStartAdmissionLocked(ctx context.Context, machineID string,
	event wire.SessionStarted, requireActiveMachine bool,
) error {
	if a.upgradeScheduler.isDraining(machineID) {
		// The web command gate prevents normal starts before process creation. This
		// second barrier covers an old/in-flight command crossing the exact drain
		// boundary; reliable daemons receive a replayable NACK and cancel the child.
		return terminalInboxPermanentAck("machine is draining for automatic upgrade")
	}
	if a.cfg.ReleaseMaintenance {
		// 发布维护窗口只保留 daemon 连接用于受控升级；任何新会话都必须在进程创建
		// 栅栏前被确定性拒绝。可靠协议会把该决定落成可重放的 NACK tombstone，旧协议
		// 则 fail closed 丢弃 frame，二者都不会投影 running session。
		return terminalInboxPermanentAck("relay release maintenance admission is closed")
	}
	if requireActiveMachine {
		scope, active, err := lookupMachineScope(a.authn, machineID)
		if err != nil {
			// An unavailable scope backend is not a deterministic denial. Reliable
			// ingress keeps its inbox row pending with no ACK/NACK; legacy ingress
			// drops the frame fail-closed because the old protocol has no receipt retry.
			return fmt.Errorf("verify session.started machine admission: %w", err)
		}
		if !active {
			return terminalInboxPermanentAck("machine token is no longer active")
		}
		if _, registered := a.registry.Get(machineID); !registered {
			return terminalInboxPermanentAck("machine registry entry no longer exists")
		}
		scopeKey := event.Agent
		if event.Kind == wire.SessionKindShell {
			scopeKey = wire.SessionKindShell
		}
		if !scope.AllowsAgent(scopeKey) {
			return terminalInboxPermanentAck("session agent is outside active machine scope")
		}
		if !scope.AllowsWorkspace(event.Workspace) {
			return terminalInboxPermanentAck("session workspace is outside active machine scope")
		}
	}
	if _, exists := a.sessions.Get(event.SessionID); exists || a.terminalFinalizationOutbox == nil {
		return nil
	}
	finalized, err := a.terminalFinalizationOutbox.HasSession(ctx, event.SessionID)
	if err != nil {
		return fmt.Errorf("check deleted session lifecycle tombstone: %w", err)
	}
	if finalized && (a.resumeInflight == nil || !a.resumeInflight.active(event.SessionID)) {
		return terminalInboxPermanentAck("session was finalized and deleted")
	}
	return nil
}

func (a *App) applyReliableSessionStarted(ctx context.Context, inbox TerminalInboxEvent) error {
	var event wire.SessionStarted
	if err := inbox.Frame.Decode(&event); err != nil {
		return err
	}
	a.canonSessionStartedModels(ctx, inbox.MachineID, &event)
	unlockMachine := a.lockMachineLifecycle(inbox.MachineID)
	unlockLifecycle := a.lockSessionLifecycle(event.SessionID)
	runID := phaseFrameRunID(inbox.Frame)
	resume := a.resumeRuns.get(event.SessionID, runID).state != resumeRunUnknown
	defer func() {
		unlockLifecycle()
		unlockMachine()
		a.confirmPermissionResume(event.SessionID)
		if !resume {
			a.upgradeScheduler.completeStart(inbox.MachineID)
		}
		a.wakeUpgrade(inbox.MachineID)
	}()
	if a.ignoreEndedStart(inbox.MachineID, event.SessionID, runID) {
		// The run already ended: close it and refuse the reservation.
		return terminalInboxPermanentAck("run_not_current")
	}
	switch a.admitSessionStartedLocked(inbox.MachineID, event, runID) {
	case startedNACK:
		return terminalInboxPermanentAck("run_not_current")
	case startedKillThenACK:
		a.killDaemonSession(inbox.MachineID, event.SessionID)
		return nil
	case startedACKDrop:
		return nil
	}
	if err := a.validateTerminalSessionStartAdmissionLocked(ctx, inbox.MachineID, event, true); err != nil {
		return err
	}
	// 行动身份与 legacy ingress 共用同一耐久图校验：reliable envelope 只保证投递完整性，
	// 不能把 daemon 自报的 role/project 当授权事实。否则前端会把伪造字段渲成“领队/执行”标识。
	if err := a.validateActionSessionStarted(ctx, inbox.MachineID, event); err != nil {
		if a.actionStarts != nil {
			if pending, taken := a.actionStarts.take(event.RequestID); taken {
				a.failActionStart(pending)
			}
		}
		return terminalInboxPermanentAck("action session identity rejected")
	}
	if known, exists := a.sessions.Get(event.SessionID); exists {
		if known.MachineID != inbox.MachineID {
			return terminalInboxPermanent("session.started would overwrite another machine")
		}
		if known.EndedAt != nil {
			if err := a.finalizeAndConvergeEndedSessionLocked(ctx, known.ID, known.Code, "", notifySessionOwner); err != nil {
				return fmt.Errorf("converge previous lifecycle before session.started: %w", err)
			}
		}
	}
	existing, alreadyPersisted, err := a.sessions.EventByDelivery(event.SessionID, inbox.DeliveryID)
	if err != nil {
		return err
	}
	if alreadyPersisted && existing.Type != wire.TypeSessionStarted {
		return terminalInboxPermanent("deliveryId already belongs to another session event type")
	}
	if alreadyPersisted {
		if !sameTerminalEventSemantics(existing.Frame, inbox.Frame) {
			return terminalInboxPermanent("session.started deliveryId already exists with different payload")
		}
		// The inbox has finite retention while session history is the longer-lived
		// idempotency anchor.  An ancient daemon outbox entry can therefore return
		// after its applied inbox row was pruned.  If this start was followed by a
		// later start/end lifecycle boundary, it belongs to an old incarnation and
		// must be ACKed without reviving the now-ended session.  With no later
		// boundary we still run Start below: that is the required recovery for a
		// crash after AppendDurable but before SaveSession.
		if _, superseded, err := a.sessions.LifecycleEventAfter(event.SessionID, existing.Seq); err != nil {
			return fmt.Errorf("check session.started lifecycle successor: %w", err)
		} else if superseded {
			return nil
		}
	}
	seq, inserted, err := a.sessions.AppendDurable(event.SessionID, inbox.Frame, inbox.DeliveryID)
	if err != nil {
		return fmt.Errorf("persist session.started history: %w", err)
	}
	before, existed := a.sessions.Get(event.SessionID)
	event.MachineID = inbox.MachineID
	// 发起渠道：新版 daemon 走这条可靠投递，与直通那条同一处判定（resolveSessionStartedVia）。
	event.StartedVia = a.resolveSessionStartedVia(event)
	a.setDeviceTerminalTarget(&event)
	// history 已存在 + 当前同机会话仍 Running 表示前一 lease 已完成 Start；重试只能
	// 补后续幂等副作用，绝不能重建 Session 抹掉中途 Blocked/TermSnapshot/UpdatedAt。
	if inserted || !existed || !before.Running || before.SuspendedAt != nil {
		if err := a.sessions.Start(event); err != nil {
			if errors.Is(err, errReservationFenced) {
				a.fencedLateStart(inbox.MachineID, event) // 占位已围栏：这次迟到的启动不登记，已经让 daemon 终结它
				return nil
			}
			return fmt.Errorf("persist session.started state: %w", err)
		}
	}
	if !event.AwaitReady {
		// 新 daemon 由实际 session.ready 收口；旧 daemon 的 started 在通过
		// 准入与持久化之后才同时作为就绪证据，不能让准备登记吞掉启动失败。
		if previous := a.startOutcomes.note(event.RequestID, startOutcomeStarted); previous == startOutcomeError {
			if a.metrics != nil {
				a.metrics.startOutcomeFlip.WithLabelValues("error_then_started").Inc()
			}
		}
		a.finishPhaseStart(inbox.MachineID, event.RequestID, event.SessionID)
	}
	a.initialSessionStarted(inbox.MachineID, event.SessionID)
	if sess, ok := a.sessions.Get(event.SessionID); ok {
		a.noteActionTelemetryFailure(a.recordActionCarrier(ctx, sess, "started", inbox.DeliveryID, inbox.ReceivedAt, event.Resumed))
	}
	a.sessionOrigins.Delete(event.SessionID)
	if err := a.recordJourneySessionStart(ctx, inbox.MachineID, event.SessionID); err != nil {
		return fmt.Errorf("persist journey session attribution: %w", err)
	}
	if a.actionStarts != nil {
		a.actionStarts.complete(event.RequestID, event)
	}
	transitioned := !existed || !before.Running || before.Phase == wire.PhasePreparing || before.EndedAt != nil || before.SuspendedAt != nil
	a.resumeInflight.clear(event.SessionID)
	if event.AwaitReady {
		a.resumeRuns.advance(event.SessionID, runID, resumeRunAdmitted, a.sessions.now().Add(resumeReadyBudget))
	} else {
		a.resumeRuns.advance(event.SessionID, runID, resumeRunEstablished, time.Time{})
	}
	if transitioned {
		a.emitSessionStart(inbox.MachineID, event)
	}
	a.setInitialSessionTitle(ctx, inbox.MachineID, event)
	// 开会话顺手把工作目录记成项目（C32）；与直通那条同一处记录，重投幂等。
	a.rememberSessionWorkspace(ctx, inbox.MachineID, event)
	if started, ok := a.sessions.Get(event.SessionID); ok {
		if !event.AwaitReady && (event.Resumed == nil || !*event.Resumed) {
			a.attachReadyLane(started)
		}
		a.emitLaneStarted(ctx, started, event.Resumed != nil && *event.Resumed)
	}
	frame := inbox.Frame
	frame.Seq = seq
	a.broadcastSessionEvent(event.SessionID, frame)
	if transitioned {
		_ = a.publishCurrentPhase(event.SessionID)
		a.broadcastFleet()
	}
	return nil
}

func (a *App) emitSessionStart(machineID string, event wire.SessionStarted) {
	a.sessionObserver().EmitOps(opsEventSessionStart, map[string]any{
		"session_id": event.SessionID, "machine_id": machineID,
		"agent": event.Agent, "vendor": event.Vendor, "kind": string(event.Kind),
	})
}

func (a *App) applyReliableTurnDone(ctx context.Context, inbox TerminalInboxEvent) error {
	var event wire.TurnDone
	if err := inbox.Frame.Decode(&event); err != nil {
		return err
	}
	unlockLifecycle := a.lockSessionLifecycle(event.SessionID)
	defer unlockLifecycle()
	sess, ok := a.daemonSessionForEvent(inbox.MachineID, event.SessionID, wire.TypeTurnDone)
	if !ok {
		if known, exists := a.sessions.Get(event.SessionID); exists && known.MachineID != inbox.MachineID {
			return terminalInboxPermanent("turn.done session belongs to another machine")
		}
		if inbox.Attempts >= terminalInboxUnknownSessionMaxAttempts {
			return terminalInboxPermanent("turn.done session remained unknown after bounded recovery")
		}
		return errors.New("turn.done session is unknown or belongs to another machine")
	}
	if !phaseRunAccepts(sess, phaseFrameRunID(inbox.Frame)) {
		_ = a.phaseFrameAllowed(inbox.MachineID, event.SessionID, phaseFrameRunID(inbox.Frame), wire.TypeTurnDone)
		return nil
	}
	// ACP 的回合边界由 daemon 自己开的情况：relay 账上这一轮还在跑、本轮代号
	// 未被消费，而 daemon 报的是它自签的逐轮代号（d:<sid>:n）。只认序号严格前进的合法自签值，
	// 并折成 relay 本轮代号走完后面的去重 / 消费 / 历史，保证同一轮只有一个终态口径。
	applied := inbox.Frame
	noAgent := event.Code == wire.TurnDoneCodeNoAgentTurn
	if !noAgent && !phaseTurnMatches(sess, event.Generation) {
		relayGeneration, accepted := a.acceptDaemonTurnGenerationForACP(sess, event.Generation)
		if !accepted {
			if sess.PhaseLegacy {
				return a.persistSupersededTurnDone(inbox, event)
			}
			return nil
		}
		rewritten, rewriteErr := turnDoneWithGeneration(inbox.Frame, relayGeneration)
		if rewriteErr != nil {
			return terminalInboxPermanent("rewrite daemon turn generation: %s", rewriteErr.Error())
		}
		applied = rewritten
		event.Generation = relayGeneration
	}
	existing, alreadyPersisted, err := a.sessions.EventByDelivery(event.SessionID, inbox.DeliveryID)
	if err != nil {
		return err
	}
	if alreadyPersisted && existing.Type != wire.TypeTurnDone {
		return terminalInboxPermanent("deliveryId already belongs to another session event type")
	}
	if !alreadyPersisted && !noAgent && sess.Phase == wire.PhaseEnded {
		_ = a.phaseFrameAllowed(inbox.MachineID, event.SessionID, phaseFrameRunID(inbox.Frame), wire.TypeTurnDone)
		return nil
	}
	if alreadyPersisted && !sameTerminalEventSemantics(existing.Frame, applied) {
		return terminalInboxPermanent("turn.done deliveryId already exists with different payload")
	}
	if alreadyPersisted {
		if _, superseded, boundaryErr := a.sessions.LifecycleEventAfter(event.SessionID, existing.Seq); boundaryErr != nil {
			return fmt.Errorf("check turn.done lifecycle successor: %w", boundaryErr)
		} else if superseded {
			// A pre-v0.6.15 relay may already have deleted its inbox receipt.  The durable
			// history proves this exact delivery was consumed, while a later turn/session
			// boundary proves the live state belongs to a newer generation.  ACK it without
			// rebroadcasting or completing the current turn.
			return nil
		}
		if noAgent && sess.PhaseGeneration != event.Generation {
			return nil
		}
	}
	if !alreadyPersisted && event.Generation != "" {
		// Check history even when an issued boundary is still cached as unconsumed:
		// the previous worker may have crashed between history append and commit.
		settled, found, findErr := a.sessions.TurnDoneByGeneration(event.SessionID, event.Generation)
		if findErr != nil {
			return findErr
		}
		if found {
			// 失败回执先到时，这一轮的结束是云端补写的，没记成员事件；真正的报错或正常结束到了在这里补记。
			if settledByDeliveryFailure(settled) &&
				!noAgent && event.Code != wire.DSRErrorCancelled && event.Code != turnInputNotDeliveredCode {
				return a.storeLoopTurnDone(ctx, sess, event.Generation, event)
			}
			a.noteDuplicateTurnDone(inbox, event)
			return nil
		}
		if strings.HasPrefix(event.Generation, wire.DaemonGenerationPrefix) {
			if !wire.ValidateDaemonGeneration(event.Generation, event.SessionID) {
				return terminalInboxPermanent("invalid daemon turn generation")
			}
		} else if !a.validateTurnGeneration(event.SessionID, event.Generation) {
			return terminalInboxPermanent("turn.done generation was not issued by relay or was already consumed")
		}
	}
	seq := existing.Seq
	if !alreadyPersisted {
		if noAgent && (event.Generation == "" || strings.HasPrefix(event.Generation, wire.DaemonGenerationPrefix) ||
			sess.Phase != wire.PhaseTurnRunning || sess.PhaseGeneration != event.Generation) {
			return terminalInboxPermanent("no_agent_turn requires the active relay generation")
		}
		seq, _, err = a.sessions.AppendDurable(event.SessionID, applied, inbox.DeliveryID)
		if err != nil {
			return fmt.Errorf("persist turn.done history: %w", err)
		}
	}
	if err := a.phaseTurnDone(event); err != nil {
		return err
	}
	// 历史已落才消费 generation；重试若同 delivery 已落，false 只表示内存态已消费，不是错误。
	_ = a.markTurnGenerationConsumed(event.SessionID, event.Generation)
	a.resolveUnconfirmedOnIdle(inbox.MachineID, event.SessionID)
	a.hnHostTurnEnded(event.SessionID)

	frame := applied
	frame.Seq = seq
	if noAgent {
		a.broadcastSessionEvent(event.SessionID, frame)
		return nil
	}
	if event.ModelStop != nil {
		a.broadcastSessionEvent(event.SessionID, frame)
		return a.storeLoopTurnDone(ctx, sess, event.Generation, event)
	}
	if err := a.notifyReliableTurnDone(ctx, inbox, sess, event); err != nil {
		return err
	}
	a.broadcastSessionEvent(event.SessionID, frame)
	// 这一轮做完了：派它的智能体可以醒了（事件按会话 + 轮次去重，重投不重复记）。
	source := event.Generation
	if source == "" {
		source = inbox.DeliveryID
	}
	// Agent event persistence is part of applying the reliable fact; a DB error
	// must leave the inbox retryable. The delivery ID also deduplicates old daemons.
	return a.storeLoopTurnDone(ctx, sess, source, event)
}

// settledByDeliveryFailure：这条结束记录是云端按送达失败补写的（不经可靠收件，没有投递编号）。
// 云端补写带 MachineID；legacy streamToWeb 写入的历史没有，不能当成云端补写。
func settledByDeliveryFailure(stored StoredEvent) bool {
	var done wire.TurnDone
	if stored.DeliveryID != "" || stored.Frame.MachineID == "" || stored.Frame.Decode(&done) != nil {
		return false
	}
	switch done.Code {
	case wire.DeliverReasonAgentError, wire.DeliverReasonKeyMissing, turnInputNotDeliveredCode, turnInputUnconfirmedCode:
		return true
	}
	return false
}

// notifyReliableTurnDone tells the session owner that a reliable turn.done arrived: the
// durable in-app item and, for a turn with a summary, the lock-screen push.
func (a *App) notifyReliableTurnDone(ctx context.Context, inbox TerminalInboxEvent, sess Session, event wire.TurnDone) error {
	// reliable frame 已在 daemon 的 blocked/完成仲裁之后产生；重放时 sess.Blocked 可能
	// 已属于下一轮，不能用当前态抑制上一轮通知。legacy 路仍保留原纵深门。
	owner, ownerOK, ownerErr := a.sessionNotificationRecipient(sess)
	if ownerErr != nil {
		return fmt.Errorf("resolve turn.done notification recipient: %w", ownerErr)
	}
	if ownerOK && a.memberQuietUnderHost(sess) {
		// 行动有主持：成员做完一轮是给主持看的（storeLoopSessionIdle 照常记事件），不逐轮通知用户。
		a.log.Debug("relay: 行动有主持，成员 turn.done 不通知用户", zap.String("session", event.SessionID))
	} else if ownerOK {
		notifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := a.emitTurnDoneDurable(notifyCtx, owner, sess, event.Generation, inbox.DeliveryID, event.Message)
		cancel()
		if err != nil {
			return fmt.Errorf("persist turn.done notification: %w", err)
		}
		// 无摘要的一轮不打扰用户：站内条目（emitTurnDoneDurable）与锁屏推送同守 turnDoneWorthNotifying。
		if turnDoneWorthNotifying(event.Message) {
			push := turnDonePushEvent(owner, event.SessionID, event.Generation, inbox.DeliveryID, event.Message)
			// Timestamp is part of the persisted JSON/hash.  Use the inbox receipt time so a
			// lifecycle retry recreates byte-identical intent rather than conflicting on now().
			push.TS = inbox.ReceivedAt.Unix()
			if err := a.enqueueTerminalPush(ctx, push, inbox.ReceivedAt); err != nil {
				return fmt.Errorf("persist turn.done push intent: %w", err)
			}
		}
	} else {
		// Authorization revocation is durable external state, not a transient delivery
		// failure.  Retrying forever would keep this turn at the per-session FIFO head and
		// prevent the following session.done from ever applying.  Privacy wins: omit both
		// notification channels, retain/broadcast the authorized history, and ACK.
		a.log.Info("relay: turn.done 发起者已无会话可见权，跳过通知并继续收敛",
			zap.String("session", event.SessionID), zap.String("startedBy", sess.StartedBy))
	}
	return nil
}

// J16: diagnostic drops belong to metrics and structured logs, not platform audit.
func (a *App) noteDuplicateTurnDone(inbox TerminalInboxEvent, event wire.TurnDone) {
	a.metrics.turnDoneDuplicates.Inc()
	a.log.Info("duplicate turn terminal suppressed", zap.String("machineId", inbox.MachineID),
		zap.String("sessionId", event.SessionID), zap.String("runId", event.RunID),
		zap.String("generation", event.Generation), zap.String("reason", "duplicate_generation"))
}

// The pre-ACK ingress shares the same generation and lifecycle gates, under
// the session lifecycle lock taken by its caller (the stripe lock is not
// reentrant: do not take it a second time on this path).
// persistSupersededTurnDone：legacy 会话里新一代际顶替了当前轮之后，旧代际迟到的 done 仍是一条真实发生过的完成。
// 保留 PH 之前的行为：带着它自己的代际写进历史并直播，但不动阶段（I1：不得结束新一轮）、不发通知（那一轮已被顶替）。
func (a *App) persistSupersededTurnDone(inbox TerminalInboxEvent, event wire.TurnDone) error {
	existing, alreadyPersisted, err := a.sessions.EventByDelivery(event.SessionID, inbox.DeliveryID)
	if err != nil {
		return err
	}
	if alreadyPersisted {
		if existing.Type != wire.TypeTurnDone {
			return terminalInboxPermanent("deliveryId already belongs to another session event type")
		}
		return nil
	}
	if event.Generation == "" {
		return nil
	}
	if _, found, findErr := a.sessions.TurnDoneByGeneration(event.SessionID, event.Generation); findErr != nil {
		return findErr
	} else if found {
		a.noteDuplicateTurnDone(inbox, event)
		return nil
	}
	if strings.HasPrefix(event.Generation, wire.DaemonGenerationPrefix) {
		if !wire.ValidateDaemonGeneration(event.Generation, event.SessionID) {
			return terminalInboxPermanent("invalid daemon turn generation")
		}
	} else if !a.validateTurnGeneration(event.SessionID, event.Generation) {
		return terminalInboxPermanent("turn.done generation was not issued by relay or was already consumed")
	}
	seq, _, err := a.sessions.AppendDurable(event.SessionID, inbox.Frame, inbox.DeliveryID)
	if err != nil {
		return fmt.Errorf("persist superseded turn.done history: %w", err)
	}
	_ = a.markTurnGenerationConsumed(event.SessionID, event.Generation)
	frame := inbox.Frame
	frame.Seq = seq
	a.broadcastSessionEvent(event.SessionID, frame)
	return nil
}

func (a *App) consumeArbiterTurnGeneration(machineID string, event wire.TurnDone) bool {
	if event.Generation == "" {
		return a.consumeTurnGeneration(event.SessionID, event.Generation)
	}
	_, found, err := a.sessions.TurnDoneByGeneration(event.SessionID, event.Generation)
	if err != nil {
		return false
	}
	if found {
		a.noteDuplicateTurnDone(TerminalInboxEvent{MachineID: machineID}, event)
		return false
	}
	if strings.HasPrefix(event.Generation, wire.DaemonGenerationPrefix) {
		return wire.ValidateDaemonGeneration(event.Generation, event.SessionID) && a.markTurnGenerationConsumed(event.SessionID, event.Generation)
	}
	return a.consumeTurnGeneration(event.SessionID, event.Generation)
}

func (a *App) applyReliableSessionDone(ctx context.Context, inbox TerminalInboxEvent) (retErr error) {
	var event wire.SessionDone
	if err := inbox.Frame.Decode(&event); err != nil {
		return err
	}
	unlockMachine := a.lockMachineLifecycle(inbox.MachineID)
	unlockLifecycle := a.lockSessionLifecycle(event.SessionID)
	failStarting := false
	defer func() {
		unlockLifecycle()
		if retErr == nil {
			a.wakeUpgrade(inbox.MachineID)
		}
		unlockMachine()
		if failStarting {
			a.failStartingDeliveries(event.SessionID, "resume_not_started")
		}
	}()
	sess, ok := a.daemonSessionForEvent(inbox.MachineID, event.SessionID, wire.TypeSessionDone)
	if !ok {
		if known, exists := a.sessions.Get(event.SessionID); exists && known.MachineID != inbox.MachineID {
			return terminalInboxPermanent("session.done session belongs to another machine")
		}
		if inbox.Attempts >= terminalInboxUnknownSessionMaxAttempts {
			return terminalInboxPermanent("session.done session remained unknown after bounded recovery")
		}
		return errors.New("session.done session is unknown or belongs to another machine")
	}
	if !phaseRunAccepts(sess, phaseFrameRunID(inbox.Frame)) {
		_ = a.phaseFrameAllowed(inbox.MachineID, event.SessionID, phaseFrameRunID(inbox.Frame), wire.TypeSessionDone)
		return nil
	}
	// 若本 delivery 已落历史，说明是 apply 后 mark 前的重试，继续做幂等收口。
	// 即便 reconnect reconcile 已先合成终态，也必须保留 daemon 的 exact session.done
	// 历史，并让真实 code/resumable 细化 synthetic 状态。
	existing, alreadyPersisted, err := a.sessions.EventByDelivery(event.SessionID, inbox.DeliveryID)
	if err != nil {
		return err
	}
	if alreadyPersisted && existing.Type != wire.TypeSessionDone {
		return terminalInboxPermanent("deliveryId already belongs to another session event type")
	}
	// 已 ended 的会话，只有 relay 合成的结束（见 phaseEndedAccepts）才接受真实 done 来细化；真实终态之后的 done 按吸收态丢弃。
	if !alreadyPersisted && sess.Phase == wire.PhaseEnded && !phaseEndedAccepts(sess, wire.TypeSessionDone) {
		_ = a.phaseFrameAllowed(inbox.MachineID, event.SessionID, phaseFrameRunID(inbox.Frame), wire.TypeSessionDone)
		return nil
	}
	if alreadyPersisted && !sameTerminalEventSemantics(existing.Frame, inbox.Frame) {
		return terminalInboxPermanent("session.done deliveryId already exists with different payload")
	}
	if alreadyPersisted {
		if _, superseded, boundaryErr := a.sessions.LifecycleEventAfter(event.SessionID, existing.Seq); boundaryErr != nil {
			return fmt.Errorf("check session.done lifecycle successor: %w", boundaryErr)
		} else if superseded {
			// Do not let an old exact delivery end a resumed lifecycle that reused the same
			// session ID after a legacy receiver pruned its inbox row.
			return nil
		}
	}
	seq, _, err := a.sessions.AppendDurable(event.SessionID, inbox.Frame, inbox.DeliveryID)
	if err != nil {
		return fmt.Errorf("persist session.done history: %w", err)
	}
	entry := a.resumeRuns.get(event.SessionID, event.RunID)
	resume := entry.state != resumeRunUnknown && entry.state != resumeRunEstablished
	runCancelCap := entry.runCancelCap
	if conn, connected := a.hub.DaemonConn(inbox.MachineID); connected {
		runCancelCap = conn.runCancelCap
	}
	resumable := event.Resumable
	if resume && !runCancelCap {
		switch event.Code {
		case "resume_no_record", "resume_no_context", "resume_unsupported", "resume_state_corrupt":
		default:
			resumable = true
		}
	}
	transitioned, refined, err := a.sessions.DoneDurable(event.SessionID, event.Code, resumable)
	if err != nil {
		return fmt.Errorf("persist session.done state: %w", err)
	}
	ended, exists := a.sessions.Get(event.SessionID)
	if !exists || ended.EndedAt == nil {
		return errors.New("session.done state missing after durable transition")
	}
	if err := a.fenceFailedMemberStart(ctx, inbox.MachineID, event.SessionID); err != nil {
		return fmt.Errorf("settle failed member start: %w", err)
	}
	if resume && sess.Phase == wire.PhasePreparing {
		failStarting = a.closeFailedResumeLocked(inbox.MachineID, event.SessionID, "", event.Code, true)
	}
	a.resumeRuns.advance(event.SessionID, event.RunID, resumeRunTerminal, time.Time{})
	if a.isPermissionSwitching(ended.ID) {
		a.settleLegacyInitial(ended.ID, true)
		a.sessionQuestions.Delete(ended.ID)
		a.nativeQuestionWaits.Delete(ended.ID)
		frame := inbox.Frame
		frame.Seq = seq
		a.broadcastSessionEvent(ended.ID, frame)
		_ = a.publishCurrentPhase(ended.ID)
		a.permissionProcessEnded(ended.ID)
		return nil
	}
	// Hand off the user-visible notification/push and once-only ops/traffic effects as
	// soon as the durable EndedAt exists.  Review/delegation/attach cleanup is retryable
	// auxiliary work and must not prevent the finalization worker from notifying the user.
	// If later cleanup fails, this inbox row remains pending and retries cleanup while the
	// finalization intent independently converges through its own dedupe keys.
	if err := a.ensureSessionFinalization(ctx, ended, event.Code, notifySessionOwner); err != nil {
		return fmt.Errorf("persist session.done finalization intent: %w", err)
	}
	a.handleActionSessionEnded(ended)
	a.hnRecipientEnded(ended.ID)
	a.sessionObserver().SecretOnSessionEnded(ended.MachineID, ended.ID)
	if err := a.storeLoopSessionEnded(ended); err != nil {
		return err
	}
	if err := a.convergeEndedSession(ended, event.Message); err != nil {
		return fmt.Errorf("converge session.done history and cleanup: %w", err)
	}
	// Station notification and mobile push are lifecycle-finalization effects keyed by
	// session incarnation (not this delivery).  The finalization worker covers real,
	// synthetic and synthetic→real refinement without duplicate user notifications.
	frame := inbox.Frame
	frame.Seq = seq
	a.broadcastSessionEvent(event.SessionID, frame)
	if transitioned || refined {
		_ = a.publishCurrentPhase(event.SessionID)
		a.broadcastFleet()
	}
	return nil
}

// turnStartErrorCode 把「这一轮为什么起不来」翻成网页按码查文案的稳定码。
// 一因一码：轮次标记落不了库 / 这一轮还没结束 / 编码失败 / 机器不在线，各有各的说法。
func turnStartErrorCode(blocked string) string {
	switch blocked {
	case turnStartBlockedRunning:
		return "turn_in_progress"
	case turnStartBlockedMark:
		return "turn_mark_unavailable"
	case turnStartBlockedEnded:
		return wire.DeliverReasonSessionEnded
	default:
		return "turn_start_failed"
	}
}

// emitTurnStartError 给发起连接一个带真实原因的失败回执；无连接上下文（二进制内部入口/单测）
// 时按会话广播。只回码，文案由网页按码查（relay 不写用户可见中文）。
// 错误不落会话历史，避免 DB 故障时再次依赖同一失败路径。
func (a *App) emitTurnStartError(origin *wsConn, sessionID, machineID, code string) {
	if code == "" {
		code = "turn_start_failed"
	}
	frame, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{
		SessionID: sessionID, MachineID: machineID, Code: code,
	})
	if err != nil {
		return
	}
	if origin != nil {
		origin.enqueue(frame)
		return
	}
	a.broadcastSessionEvent(sessionID, frame)
}

// acceptDaemonTurnGenerationForACP 判定一条 daemon 自签代际能否关掉 relay 账上正在跑的这一轮（仅 ACP）。
// 条件（缺一不可）：ACP 承载、phase=turn_running、relay 本轮代号未被消费、代际是本会话的合法
// d:<sid>:<n> 且序号严格大于已记账水位。旧代际（序号不前进）一律不认——它可能属于上一轮或更早的进程。
func (a *App) acceptDaemonTurnGenerationForACP(sess Session, generation string) (string, bool) {
	if !isACPSession(sess) || sess.Phase != wire.PhaseTurnRunning || sess.PhaseGeneration == "" {
		return "", false
	}
	seq, ok := wire.DaemonGenerationSeq(generation, sess.ID)
	if !ok {
		return "", false
	}
	if seq <= sess.DaemonTurnSeq {
		return "", false
	}
	if !a.sessions.HasUnconsumedTurnGeneration(sess.ID, sess.PhaseGeneration) {
		return "", false
	}
	if !a.sessions.SetDaemonTurnSeq(sess.ID, seq) {
		return "", false
	}
	return sess.PhaseGeneration, true
}

// turnDoneWithGeneration 只改 turn.done 载荷里的 generation，其余字段与载荷字节保持不变。
func turnDoneWithGeneration(frame wire.Frame, generation string) (wire.Frame, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(frame.Payload, &payload); err != nil {
		return wire.Frame{}, err
	}
	encoded, err := json.Marshal(generation)
	if err != nil {
		return wire.Frame{}, err
	}
	payload["generation"] = encoded
	body, err := json.Marshal(payload)
	if err != nil {
		return wire.Frame{}, err
	}
	frame.Payload = body
	return frame, nil
}

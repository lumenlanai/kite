package relay

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) appendRestartAudit(entry AuditEntry) error {
	if checked, ok := a.audit.(interface{ LogChecked(AuditEntry) error }); ok {
		return checked.LogChecked(entry)
	}
	a.audit.Log(entry)
	return nil
}

// restartDenied records a refused restart request. The caller-chosen machine id goes
// into the machine column only once ownership is established (owned): before that
// it would let any account append rows to somebody else's machine history and slow
// its restart recovery query. An unowned target id is kept, length-checked, in the
// detail text, which no index reads.
func (a *App) restartDenied(owner, machine string, owned bool, stage string, err error, origin auditOrigin) {
	suppressed := uint64(0)
	if a.restartAuditLimiter != nil {
		source := "web"
		if origin.Via != "" {
			source = "user"
			if _, credential, ok := strings.Cut(origin.Via, " credential="); ok {
				source = credential
			}
		}
		allowed, count := a.restartAuditLimiter.AllowSample(restartSourceKey(owner, source))
		if !allowed {
			return
		}
		suppressed = count
	}
	detail := stage + ":" + err.Error()
	if machine != "" && !owned && len(machine) <= 128 && !strings.ContainsFunc(machine, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		detail += " target=" + machine
	}
	if suppressed > 0 {
		detail += fmt.Sprintf(" suppressed=%d", suppressed)
	}
	if !owned {
		machine = ""
	}
	a.audit.Log(origin.entry(AuditEntry{Kind: AuditDaemonRestart, MachineID: machine, Actor: owner, Result: "denied", Detail: detail}))
}
func restartPhaseRank(status string) int {
	switch status {
	case "dispatched":
		return 1
	case "accepted":
		return 2
	case "draining":
		return 3
	case "exiting", "rejected", "canceled":
		return 4
	}
	return 0
}

// A daemon may report only an authorized command dispatched to its authenticated
// machine. The dispatched audit row authorizes the separately committed receipt.
// At most four monotonic phases exist per command; never page before folding phases.
type restartDispatch struct {
	RemoteCommandIDs []string `json:"remoteCommandIds"`
	Via              string   `json:"via,omitempty"`
	StartedAt        string   `json:"startedAt"`
	Mode             string   `json:"mode"`
	SessionIDs       []string `json:"sessionIds"`
}
type restartExitObservation struct {
	Generation string
	Counted    bool
}

type restartPending struct {
	Mode      string
	StartedAt string
	Rank      int
}

func (h *Hub) restartConnection(machine string) *wsConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.daemons[machine]
}
func (a *App) lockRestartResult(machine string) func() {
	unlock, _ := a.restartResultLocks.LockCtx(context.Background(), machine)
	return unlock
}
func restartAuditState(rows []AuditEntry) (actor, started, mode string, rank int) {
	for _, e := range rows {
		if e.Result == "dispatched" {
			actor = e.Actor
			var d restartDispatch
			_ = json.Unmarshal([]byte(e.Detail), &d)
			started = d.StartedAt
			mode = d.Mode
		}
		rank = max(rank, restartPhaseRank(e.Result))
	}
	return
}

// Reconciliation is deliberately bounded and runs off the hello hot path. A full
// page is an overload signal, never a partial reconstruction granting permission.
const restartAuditWindow = 48 * time.Hour
const restartAuditMaxRows = 1024
const restartAuditBudget = 2 * time.Second

func (a *App) restartRetryStart() time.Duration {
	if a.restartRetryBase > 0 {
		return a.restartRetryBase
	}
	return time.Second
}

func (a *App) restartBudget() time.Duration {
	if a.restartAttemptBudget > 0 {
		return a.restartAttemptBudget
	}
	return restartAuditBudget
}

// Result lookups are by target, which is not indexed; keep them inside a bounded
// time range. Older requests read as not_found.
const restartResultWindow = 30 * 24 * time.Hour

func restartRecoveryQuery(machine string) AuditQuery {
	return AuditQuery{MachineKindTimeIndex: true, Kind: AuditDaemonRestart, MachineID: machine, Since: time.Now().Add(-restartAuditWindow), TargetNotEmpty: true,
		Results: []string{"dispatched", "accepted", "draining", "exiting", "rejected", "canceled"}, Limit: restartAuditMaxRows + 1}
}

// queryRestartHistory projects committed business facts into the existing result
// representation. Receipt audits have stable audit targets, not request targets.
func (a *App) queryRestartHistory(ctx context.Context, q AuditQuery) ([]AuditEntry, error) {
	rows, _, err := a.queryRestartHistoryReceipts(ctx, q)
	return rows, err
}

func (a *App) queryRestartHistoryReceipts(ctx context.Context, q AuditQuery) ([]AuditEntry, []restartReceipt, error) {
	rows, err := queryAuditContext(ctx, a.audit, q)
	if err != nil {
		return nil, nil, err
	}
	if q.Limit > 0 && len(rows) >= q.Limit {
		return rows, nil, nil
	}
	out := make([]AuditEntry, 0, len(rows))
	for _, row := range rows {
		if !strings.HasPrefix(row.Target, "kite:restart:") {
			out = append(out, row)
		}
	}
	receipts, err := a.restartReceipts.List(ctx, q.MachineID, q.Target, q.Since, q.Limit)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range receipts {
		if (q.Actor == "" || row.Actor == q.Actor) && (q.Result == "" || row.Result.Status == q.Result) && (len(q.Results) == 0 || hasScope(q.Results, row.Result.Status)) {
			out = append(out, row.event())
		}
	}
	return out, receipts, nil
}
func (a *App) reconcileRestartContext(ctx context.Context, machine string, conn *wsConn, started string) error {
	if _, err := time.Parse(time.RFC3339Nano, started); err != nil {
		return errors.New("invalid_process_generation")
	}
	conn.restartMu.Lock()
	conn.restartReconciling = true
	conn.restartMu.Unlock()
	rows, _, err := a.queryRestartHistoryReceipts(ctx, restartRecoveryQuery(machine))
	if err != nil {
		return err
	}
	if len(rows) > restartAuditMaxRows {
		return errors.New("restart_history_overflow")
	}
	if a.hub.restartConnection(machine) != conn {
		return errors.New("connection_replaced")
	}
	// I12′: only business history expires. The independent pending index also
	// returns audit debt older than that window, oldest first and at most 100.
	receipts, err := a.restartReceipts.PendingAudit(ctx, machine, restartAuditCursor{}, time.Time{}, restartStartupAuditBatch)
	if err != nil {
		return err
	}
	auditBatchFull := len(receipts) == restartStartupAuditBatch
	for _, row := range receipts {
		rows = append(rows, row.event())
	}
	grouped := map[string][]AuditEntry{}
	for _, row := range rows {
		grouped[row.Target] = append(grouped[row.Target], row)
	}
	receiptRows := map[string][]restartReceipt{}
	for _, row := range receipts {
		receiptRows[row.Result.RequestID] = append(receiptRows[row.Result.RequestID], row)
	}
	pending := map[string]restartPending{}
	for id, events := range grouped {
		actor, birth, mode, rank := restartAuditState(events)
		// A terminal business fact does not prove its audit was confirmed. Real
		// receipts and synthetic endings carry the same durable retry intent.
		for _, row := range receiptRows[id] {
			if row.Audit != nil {
				if err := a.ensureRestartReceiptAudit(ctx, &row); err != nil {
					return err
				}
			}
		}
		if auditBatchFull {
			continue
		}
		if actor == "" || rank >= 4 {
			continue
		}
		status, reason := "", ""
		// All synthetic branches use one complete, covered proof; never splice hello
		// attempt fields together with a later outbox-only update.
		if attempt, covered := conn.canSynthesizeRestart(id, birth); covered && !restartAttemptProtects(attempt, id, mode) {
			if birth == "" || birth != started {
				status, reason = "canceled", "connector_restarted"
				if mode == "now" && rank >= 2 {
					status = "exiting"
				}
			}
			if birth == started && (attempt == nil || attempt.RequestID != id) {
				status, reason = "canceled", "restart_not_pending"
			}
			// An attempt is not a receipt: snapshot phase alone never authorizes bypassing the outbox.
		}
		if status != "" {
			if a.hub.restartConnection(machine) != conn {
				return errors.New("connection_replaced")
			}
			result := wire.DaemonRestartResult{RequestID: id, StartedAt: birth, Status: status, Reason: reason}
			row, err := a.restartReceipts.Put(ctx, machine, result, true, a.restartDispatchLock(machine, id))
			if err != nil {
				return err
			}
			// Only a committed old-generation synthetic ending proves absence.
			// canSynthesizeRestart already excluded pending/unknown/uncovered
			// proofs and active attempts. Keep the observation across audit retry,
			// but publish it only when the entire reconciliation succeeds.
			if row != nil && birth != "" && birth != started {
				conn.restartMu.Lock()
				if conn.restartExitObservations == nil {
					conn.restartExitObservations = map[string]restartExitObservation{}
				}
				if _, seen := conn.restartExitObservations[id]; !seen {
					conn.restartExitObservations[id] = restartExitObservation{Generation: birth}
				}
				conn.restartMu.Unlock()
			}
			if err = a.ensureRestartReceiptAudit(ctx, row); err != nil {
				return err
			}
			if row != nil {
				rank = restartPhaseRank(row.Result.Status)
			}
		}
		if rank < 4 {
			pending[id] = restartPending{StartedAt: birth, Rank: rank, Mode: mode}
		}
	}
	if auditBatchFull {
		return errors.New("restart_audit_backlog")
	}
	if a.hub.restartConnection(machine) != conn {
		return errors.New("connection_replaced")
	}
	conn.restartMu.Lock()
	for id, observation := range conn.restartExitObservations {
		if !observation.Counted {
			a.metrics.restartExitUnconfirmed.Inc()
			a.log.Warn("restart exit remains unconfirmed after process change", zap.String("machine", machine), zap.String("requestId", id), zap.String("generation", observation.Generation))
			observation.Counted = true
			conn.restartExitObservations[id] = observation
		}
	}
	conn.restartStartedAt = started
	conn.restartPending = pending
	conn.restartReconciling = false
	conn.restartMu.Unlock()
	return nil
}

func (conn *wsConn) canSynthesizeRestart(id, birth string) (*wire.DaemonRestartAttempt, bool) {
	conn.restartMu.Lock()
	defer conn.restartMu.Unlock()
	proof := conn.restartProof
	if conn.restartIdentityUncertain || !proof.RestartOutboxKnown || !proof.RestartAttemptKnown || proof.RestartOutboxPending == nil {
		return nil, false
	}
	if seq, current := conn.restartDispatched[id]; current && proof.RestartSeenThrough < seq {
		return nil, false
	}
	for _, pending := range proof.RestartOutboxPending {
		if pending.RequestID == id && pending.StartedAt == birth {
			return nil, false
		}
	}
	return proof.RestartAttempt, true
}

// Missing cancel IDs in a legacy active attempt are unknown, not an empty set.
func restartAttemptProtects(attempt *wire.DaemonRestartAttempt, id, mode string) bool {
	if attempt == nil {
		return false
	}
	if attempt.RequestID == id || (mode == "cancel" && attempt.CancelRequestIDs == nil) {
		return true
	}
	for _, cancelID := range attempt.CancelRequestIDs {
		if cancelID == id {
			return true
		}
	}
	return false
}
func validRestartProof(proof wire.DaemonRestartOutbox) bool {
	if !proof.RestartOutboxKnown || !proof.RestartAttemptKnown || proof.RestartOutboxPending == nil || len(proof.RestartOutboxPending) > wire.RestartOutboxMaxPending {
		return false
	}
	validID := func(id string) bool { raw, err := hex.DecodeString(id); return err == nil && len(raw) == 32 }
	for _, p := range proof.RestartOutboxPending {
		if !validID(p.RequestID) {
			return false
		}
		if _, err := time.Parse(time.RFC3339Nano, p.StartedAt); err != nil {
			return false
		}
	}
	if a := proof.RestartAttempt; a != nil {
		if !validID(a.RequestID) || restartPhaseRank(a.Phase) < 2 || len(a.CancelRequestIDs) > wire.RestartAttemptMaxCancelRequests {
			return false
		}
		for _, id := range a.CancelRequestIDs {
			if !validID(id) || id == a.RequestID {
				return false
			}
		}
	}
	return true
}
func (conn *wsConn) replaceRestartProof(proof wire.DaemonRestartOutbox) {
	conn.restartMu.Lock()
	defer conn.restartMu.Unlock()
	// An incomplete update replaces the whole proof with unknown, never retains old fields.
	if !validRestartProof(proof) || proof.RestartSeenThrough > conn.restartDispatchSeq {
		proof = wire.DaemonRestartOutbox{}
	}
	proof.RestartOutboxPending = append([]wire.RestartOutboxPending{}, proof.RestartOutboxPending...)
	if proof.RestartAttempt != nil {
		copy := *proof.RestartAttempt
		if copy.CancelRequestIDs != nil {
			copy.CancelRequestIDs = append([]string{}, copy.CancelRequestIDs...)
		}
		proof.RestartAttempt = &copy
	}
	conn.restartProof = proof
	if conn.restartRetryWake == nil {
		conn.restartRetryWake = make(chan struct{}, 1)
	}
	select {
	case conn.restartRetryWake <- struct{}{}:
	default:
	}
}

// At most this many connections hydrate their restart history at once; the rest
// wait their turn instead of stampeding the audit store after a relay restart.
const restartRecoverConcurrency = 8

func (a *App) restartRecoverSlot(ctx context.Context) (func(), error) {
	a.restartRecoverOnce.Do(func() { a.restartRecoverSem = make(chan struct{}, restartRecoverConcurrency) })
	select {
	case a.restartRecoverSem <- struct{}{}:
		return func() { <-a.restartRecoverSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// restartRetryDelay adds +/-50% jitter so machines that failed together do not
// retry in lock step; an overflowing history is not going to shrink in seconds, so
// it backs off much longer.
func restartRetryDelay(base time.Duration, err error) time.Duration {
	if err != nil && err.Error() == "restart_history_overflow" {
		base = max(base, 5*time.Minute)
	}
	return base/2 + time.Duration(rand.Int64N(int64(base)))
}

// restartRetryFloor is the shortest gap between two attempts of one loop, however
// quickly new work arrives.
const restartRetryFloor = 100 * time.Millisecond

// restartHydrate recovers the connection's authorized set. Waiting for a slot has
// its own budget, so a crowded queue cannot use up the time the recovery itself needs.
func (a *App) restartHydrate(ctx context.Context, machine string, conn *wsConn, started string) error {
	budget := a.restartBudget()
	slotCtx, stopSlot := context.WithTimeout(ctx, budget)
	release, err := a.restartRecoverSlot(slotCtx)
	stopSlot()
	if err != nil {
		return err
	}
	defer release()
	attemptCtx, stop := context.WithTimeout(ctx, budget)
	defer stop()
	unlock, err := a.restartResultLocks.LockCtx(attemptCtx, machine)
	if err != nil {
		return err
	}
	defer unlock()
	// reconcileRestartContext clears restartReconciling itself, in the same critical
	// section that publishes the recovered set.
	return a.reconcileRestartContext(attemptCtx, machine, conn, started)
}

// One connection owns one retry loop. Disconnect/replacement cancels the MySQL
// query, and only restart readiness is held back; unrelated machine work stays up.
// This loop only hydrates and reconciles proof. Receipt workers separately commit
// replayed frames; the daemon journal owns every unconfirmed receipt.
func (a *App) recoverRestartConnection(machine string, conn *wsConn, started string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn.restartMu.Lock()
	if conn.restartRetryWake == nil {
		conn.restartRetryWake = make(chan struct{}, 1)
	}
	wake := conn.restartRetryWake
	conn.restartMu.Unlock()
	recovery, spec, run := newRestartRecoveryScheduleCL(a.restartRetryStart(), a.restartBudget(), func(ctx context.Context) error {
		if a.hub.restartConnection(machine) != conn {
			cancel()
			return context.Canceled
		}
		return a.restartHydrate(ctx, machine, conn, started)
	})
	scheduler := schedule.New(nil)
	handle, err := scheduler.Register(spec, run)
	if err != nil {
		return
	}
	recovery.wakeAt = handle.WakeAt
	handle.Kick()
	scheduler.Start(ctx)
	defer func() { cancel(); scheduler.Wait() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.closed:
			return
		case <-wake:
			recovery.wake()
		}
	}
}

// On the ingress path, a bounded in-flight worker may try this frame. The daemon
// remains its only unconfirmed keeper; no early, unwritten or handoff queue exists.
func (a *App) handleRestartResultFrom(machine string, conn *wsConn, f wire.Frame) {
	if conn == nil || !conn.restartReceiptsCap {
		return
	}
	conn.restartMu.Lock()
	if conn.restartReceiptLimiter == nil {
		conn.restartReceiptLimiter = ratelimit.NewKeyed(120, 16)
	}
	allowed, _ := conn.restartReceiptLimiter.Allow("receipt")
	reconciling := conn.restartReconciling
	conn.restartMu.Unlock()
	if !allowed || reconciling {
		return
	}
	select {
	case a.restartReceiptSlots <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-a.restartReceiptSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), a.restartBudget())
		defer cancel()
		if err := a.persistRestartFrame(ctx, machine, conn, f); err != nil {
			a.log.Debug("restart receipt unconfirmed; daemon retains it", zap.Error(err))
		}
	}()
}
func (a *App) persistRestartFrame(ctx context.Context, machine string, conn *wsConn, f wire.Frame) error {
	var result wire.DaemonRestartResult
	if f.Decode(&result) != nil || len(result.RequestID) != 64 || restartPhaseRank(result.Status) < 2 || len(result.Reason) > 64 {
		return errors.New("invalid_restart_receipt")
	}
	if id, err := hex.DecodeString(result.RequestID); err != nil || len(id) != 32 {
		return errors.New("invalid_restart_receipt")
	}
	if conn.restartReceiptsCap && (f.DeliveryID == "" || f.SessionSeq <= 0) {
		return errors.New("restart_receipt_identity_missing")
	}
	unlock, err := a.restartResultLocks.LockCtx(ctx, machine)
	if err != nil {
		return err
	}
	defer unlock()
	if a.hub.restartConnection(machine) != conn {
		return errors.New("connection_replaced")
	}
	conn.restartMu.Lock()
	reconciling := conn.restartReconciling
	conn.restartMu.Unlock()
	if reconciling {
		return errors.New("restart_reconciling")
	}
	row, err := a.restartReceipts.Put(ctx, machine, result, false, a.restartDispatchLock(machine, result.RequestID))
	if err != nil {
		reason := ""
		if errors.Is(err, sql.ErrNoRows) || err.Error() == "restart_dispatch_missing" || err.Error() == "restart_dispatch_mismatch" {
			reason = wire.RestartAuthorizationExpired
		}
		if err.Error() == "restart_terminal_conflict" || err.Error() == "restart_receipt_conflict" {
			reason = wire.RestartTerminalConflict
		}
		if reason != "" && conn.restartReceiptsCap {
			a.metrics.restartReceiptRejected.WithLabelValues(reason).Inc()
			accepted := false
			ack, frameErr := wire.NewFrame(wire.TypeDaemonEventAck, wire.DaemonEventAck{DeliveryID: f.DeliveryID, Accepted: &accepted, Reason: wire.RestartReceiptUnacceptable, ReasonCode: reason})
			if frameErr == nil {
				conn.enqueue(ack)
			}
		}
		return err
	}
	if err = a.ensureRestartReceiptAudit(ctx, row); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if row == nil {
		return errors.New("restart_receipt_not_committed")
	}
	conn.restartMu.Lock()
	if restartPhaseRank(result.Status) >= 4 {
		delete(conn.restartPending, result.RequestID)
	} else if old, ok := conn.restartPending[result.RequestID]; ok && restartPhaseRank(result.Status) > old.Rank {
		old.Rank = restartPhaseRank(result.Status)
		conn.restartPending[result.RequestID] = old
	}
	conn.restartMu.Unlock()
	if conn.restartReceiptsCap && !a.enqueueTerminalEventAck(machine, conn, f.DeliveryID, true, "") {
		return errors.New("restart_ack_not_sent")
	}
	return nil
}
func (a *App) handleRestartOutboxFrom(machine string, conn *wsConn, f wire.Frame) {
	if conn == nil || !conn.restartReceiptsCap || a.hub.restartConnection(machine) != conn {
		return
	}
	var proof wire.DaemonRestartOutbox
	if f.Decode(&proof) != nil {
		proof = wire.DaemonRestartOutbox{}
	}
	conn.replaceRestartProof(proof)
}

func (a *App) restartResult(ctx context.Context, owner, machine, requestID string) (any, error) {
	if _, err := a.ownedMachine(owner, machine); err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, machine) {
		return nil, errors.New("machine_scope_denied")
	}
	if b, err := hex.DecodeString(requestID); err != nil || len(b) != 32 {
		return nil, errors.New("invalid_arguments")
	}
	rows, err := a.queryRestartHistory(ctx, AuditQuery{Kind: AuditDaemonRestart, Actor: owner, MachineID: machine, Target: requestID, Since: time.Now().Add(-restartResultWindow)})
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if len(rows) == 0 {
		return nil, errors.New("not_found")
	}
	status := "dispatched"
	events := make([]map[string]any, 0, len(rows))
	for _, e := range rows {
		if restartPhaseRank(e.Result) > restartPhaseRank(status) {
			status = e.Result
		}
		var phase wire.DaemonRestartResult
		_ = json.Unmarshal([]byte(e.Detail), &phase)
		if e.Result == "dispatched" {
			var d restartDispatch
			_ = json.Unmarshal([]byte(e.Detail), &d)
			phase.StartedAt = d.StartedAt
		}
		events = append(events, map[string]any{"status": e.Result, "at": e.At, "code": phase.Reason, "startedAt": phase.StartedAt})
	}
	if restartPhaseRank(status) < 4 {
		newest := time.Time{}
		for _, event := range rows {
			if event.At.After(newest) {
				newest = event.At
			}
		}
		if newest.Before(time.Now().Add(-restartAuditWindow)) {
			status = "expired"
		}
	}
	return map[string]any{"machineId": machine, "requestId": requestID, "status": status, "events": events}, nil
}
func (a *App) getRestartResult(c *gin.Context) {
	out, err := a.restartResult(c.Request.Context(), webActor(c), c.Param("id"), c.Param("requestId"))
	if err != nil {
		restartHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// The connection's recovered authorized set is the source for pending previews.
// No audit read may turn a degraded/manual preview into another DB dependency.
func (a *App) pendingRestartDrain(machine string) (string, error) {
	conn := a.hub.restartConnection(machine)
	if conn == nil {
		return "", nil
	}
	conn.restartMu.Lock()
	defer conn.restartMu.Unlock()
	if conn.restartReconciling {
		return "", nil
	}
	for id, pending := range conn.restartPending {
		if pending.Mode == "drain" && pending.Rank == 3 {
			return id, nil
		}
	}
	return "", nil
}

func restartSourceKey(owner, credential string) string { return owner + "\x00" + credential }

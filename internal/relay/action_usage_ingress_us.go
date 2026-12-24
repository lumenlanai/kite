package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func usageSummarySessionIDUS(frame wire.Frame) (string, error) {
	var report wire.SessionUsageReport
	if err := frame.Decode(&report); err != nil {
		return "", err
	}
	return report.SessionID, nil
}

// decodeUsageReportUS 解出一帧用量报告。旧 daemon（hello.Caps 没有 model.key.v1）的桶是原生写法，在收帧处一次性换成
// 「键@分档」（旧 DSH 的数组写法也在这里换）；新 daemon 的桶本来就是键，不再换。之后的校验、入账、计价都只见到键。
func (a *App) decodeUsageReportUS(machine string, f wire.Frame, v *wire.SessionUsageReport) error {
	if err := f.Decode(v); err != nil {
		return err
	}
	vendor := ""
	if sess, ok := a.sessions.Get(v.SessionID); ok {
		vendor = sessionModelVendor(sess)
	}
	models, ok := mergeLegacyUsageModelsUS(vendor, !a.daemonModelKeyCap(machine), v.Models)
	if !ok {
		return errors.New("invalid_usage_models")
	}
	v.Models = models
	return nil
}

func validUsageReportUS(v wire.SessionUsageReport, final bool) bool {
	if v.SessionID == "" || strings.TrimSpace(v.SessionID) != v.SessionID || len(v.SessionID) > 191 || v.NativeSessionID == "" || strings.TrimSpace(v.NativeSessionID) != v.NativeSessionID || len(v.NativeSessionID) > 191 || v.LedgerEpoch == "" || len(v.LedgerEpoch) > 191 || v.Revision == 0 || v.Revision > math.MaxInt64 || v.Final != final || v.At.IsZero() || v.At.After(time.Now().Add(5*time.Minute)) || v.FirstAt.IsZero() || v.LastAt.Before(v.FirstAt) || v.LastAt.After(v.At.Add(5*time.Minute)) {
		return false
	}
	if v.Mode != "absolute" && v.Mode != "delta" || final && v.Mode != "absolute" || v.Coverage != "complete" && v.Coverage != "partial" {
		return false
	}
	switch v.Source {
	case "claude.transcript", "claude.statusline", "codex.rollout", "daemon.turn", wire.UsageSourceDSHProjCache, wire.UsageSourceOpenCodePlugin:
	default:
		return false
	}
	return validUsageSegmentUS(segmentFromReportUS(v))
}
func segmentFromReportUS(v wire.SessionUsageReport) actionUsageSegmentUS {
	return actionUsageSegmentUS{Segment: usageReportSegmentUS(v)}
}
func (a *App) usageIdentityUS(ctx context.Context, machine string, v wire.SessionUsageReport) (actionUsageSummaryUS, bool, string, error) {
	sess, ok := a.sessions.Get(v.SessionID)
	if !ok {
		return actionUsageSummaryUS{}, false, "usage_session_not_found", nil
	}
	if sess.MachineID != machine {
		return actionUsageSummaryUS{}, false, "session belongs to another machine identity", nil
	}
	if sess.TaskID == "" {
		return actionUsageSummaryUS{}, false, "", nil
	}
	task, found, err := a.TaskEntity().Get(ctx, sess.TaskID)
	if err != nil {
		return actionUsageSummaryUS{}, false, "", err
	}
	if !found || !task.hasCodename() {
		return actionUsageSummaryUS{}, false, "", nil
	}
	// 行动结束之后才到的汇总照收：它记的是行动结束前就开始的那段用量（收尾时还在跑的成员），
	// 此前整份丢弃，那一段整段不计。结束之后才开始的用量不归这个行动。
	if v.At.Before(task.CreatedAt) || task.EndedAt != nil && v.FirstAt.After(*task.EndedAt) {
		return actionUsageSummaryUS{}, false, "", nil
	}
	fenced, err := a.operationHooks().Fenced(ctx, task.Owner)
	if err != nil {
		return actionUsageSummaryUS{}, false, "", err
	}
	if fenced {
		return actionUsageSummaryUS{}, false, "usage_owner_deleted", nil
	}
	row := actionUsageSummaryUS{Key: actionUsageSummaryKeyUS{Owner: task.Owner, TaskID: task.ID, MachineID: machine, NativeSessionID: v.NativeSessionID}, SessionID: sess.ID, LaneKey: sess.TaskLane, Agent: sess.Agent, UpdatedAt: v.At}
	return row, true, "", nil
}
func usageReportSnapshotUS(row actionUsageSummaryUS, v wire.SessionUsageReport) cache.Snapshot {
	segment := segmentFromReportUS(v)
	s := usageSnapshotUS(row, segment)
	s.UpdatedAt = v.At
	s.Final = v.Final
	s.Fields = usageFieldsUS(usageMetadataUS{TaskID: row.Key.TaskID, SessionID: row.SessionID, LaneKey: row.LaneKey, Agent: row.Agent, Source: v.Source}, segment)
	return s
}
func usageReportDeltaUS(s cache.Snapshot, v wire.SessionUsageReport) cache.Delta {
	d := cache.Delta{Key: s.Key, Epoch: s.Epoch, Rev: s.Rev, PrevRev: v.PrevRevision, Absolute: v.Mode == "absolute", Set: s.Fields}
	if !d.Absolute {
		d.Add = make(map[string]int64, 5)
		d.Set = make(map[string]int64, len(s.Fields))
		for name, value := range s.Fields {
			switch name {
			case "input", "output", "cache_read", "cache_write", "messages":
				d.Add[name] = value
			default:
				d.Set[name] = value
			}
		}
	}
	return d
}

// Best-effort deltas use the bounded ingress pool, outside the hub replacement
// gate. Dropping a saturated pool entry is repaired by the next revision gap.
func (a *App) dispatchUsageDeltaUS(machine string, conn *wsConn, data []byte) (bool, bool) {
	var f wire.Frame
	if json.Unmarshal(data, &f) != nil || f.Type != wire.TypeSessionUsageDelta {
		return false, false
	}
	if !a.hub.isCurrentDaemon(machine, conn) {
		return true, false
	}
	if f.DeliveryID != "" || f.SessionSeq != 0 {
		return false, false
	}
	a.registry.Touch(machine)
	select {
	case a.terminalInboxIngress <- struct{}{}:
		go func() { defer func() { <-a.terminalInboxIngress }(); a.applyUsageDeltaUS(machine, f) }()
	default:
	}
	return true, true
}
func (a *App) applyUsageDeltaUS(machine string, f wire.Frame) {
	if !a.actionUsageSummaryEnabledUS() || a.usageLedger == nil {
		return
	}
	var v wire.SessionUsageReport
	if a.decodeUsageReportUS(machine, f, &v) != nil || !validUsageReportUS(v, false) {
		return
	}
	a.groupObserveUsageReport(machine, v)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	row, inScope, reason, err := a.usageIdentityUS(ctx, machine, v)
	if err != nil {
		a.noteActionTelemetryFailure(err)
		return
	}
	if !inScope || reason != "" {
		return
	}
	work, release, err := a.operationHooks().Admit(ctx, row.Key.Owner)
	if err != nil {
		return
	}
	defer release()
	ctx = work
	s := usageReportSnapshotUS(row, v)
	result, err := a.usageLedger.Apply(ctx, usageReportDeltaUS(s, v))
	need := err != nil || result == cache.NeedResync || result == cache.Degraded
	a.rememberUsageUS(s.Key, usageMetadataUS{TaskID: row.Key.TaskID, SessionID: row.SessionID, LaneKey: row.LaneKey, Agent: row.Agent, Source: v.Source}, s.Epoch, s.Rev, need)
	if result == cache.Applied || result == cache.Duplicate {
		if full, found, e := a.usageLedger.Read(ctx, s.Key); e == nil && found {
			a.rememberUsageReplicaUS(full)
		}
	} else {
		a.rememberDegradedUsageUS(s, v)
	}
	if result == cache.NeedResync {
		infUsageResync.WithLabelValues("gap").Inc()
		a.drainUsageResyncUS(1)
	}
	if err != nil {
		a.noteActionTelemetryFailure(err)
	}
}

func (a *App) usageCapabilityUS(durable bool) bool {
	_, mysqlInbox := a.terminalInbox.(*mysqlTerminalEventInbox)
	return durable && mysqlInbox && a.actionUsageSummaryEnabledUS() && a.usageLedger != nil && a.usageSettler != nil && a.usageSettler.store != nil
}

var errUsageConflict = errors.New("usage_conflict")

func (a *App) acceptUsageSummaryUS(machine string, conn *wsConn, frame wire.Frame) bool {
	r, ok := a.terminalInbox.(*mysqlTerminalEventInbox)
	if !ok || a.usageLedger == nil || a.usageSettler == nil || a.usageSettler.store == nil {
		return a.closeDaemonForReliableFrame(machine, frame, daemonCloseUsageStoreFailed, errors.New("usage summary store unavailable"))
	}
	e, err := newTerminalInboxEvent(machine, frame, time.Now())
	if err != nil {
		// 帧非法但带 deliveryId：这条投递的结局用它自己的 NACK 表达，不关整机连接（F-AGY3 R7）。
		if frame.DeliveryID != "" {
			a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
			a.log.Warn("relay: 拒绝非法 reliable usage summary",
				zap.String("machine", machine), zap.String("delivery", frame.DeliveryID), zap.Error(err))
			return a.enqueueTerminalEventAck(machine, conn, frame, false, "delivery_conflict")
		}
		return a.closeDaemonForReliableFrame(machine, frame, daemonCloseInvalidFrameNoDelivery, err)
	}
	var v wire.SessionUsageReport
	reason := ""
	if a.decodeUsageReportUS(machine, frame, &v) != nil || !validUsageReportUS(v, true) {
		reason = "invalid_usage_summary"
	}
	if !a.actionUsageSummaryEnabledUS() {
		reason = "usage_summary_disabled"
	}
	ctx, cancel := context.WithTimeout(schedule.WithSource(context.Background(), "action.usage.final"), 5*time.Second)
	defer cancel()
	var row actionUsageSummaryUS
	inScope := false
	if reason == "" {
		a.groupObserveUsageReport(machine, v)
		row, inScope, reason, err = a.usageIdentityUS(ctx, machine, v)
		if err != nil {
			return a.closeDaemonForReliableFrame(machine, frame, daemonCloseUsageStoreFailed, err)
		}
	}
	if inScope && reason == "" {
		var release func()
		ctx, release, err = a.operationHooks().Admit(ctx, row.Key.Owner)
		if errors.Is(err, ErrWebTokenInvalid) {
			return a.enqueueTerminalEventAck(machine, conn, frame, false, "usage_owner_deleted")
		}
		if err != nil {
			return a.closeDaemonForReliableFrame(machine, frame, daemonCloseUsageStoreFailed, err)
		}
		defer release()
	}
	// Preserve the repository's watermark-first lock order. No Redis call may
	// execute while this lock or the SQL transaction is held.
	unlock := sync.OnceFunc(terminalWatermarkLock(machine, e.SessionID))
	defer unlock()
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return a.closeDaemonForReliableFrame(machine, frame, daemonCloseUsageStoreFailed, err)
	}
	var snapshot cache.Snapshot
	accepted := reason == ""
	written, markErr, err := commitUsageFinalUS(ctx, tx, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		w, _, err := r.lockWatermark(ctx, tx, e)
		if err != nil {
			return false, err
		}
		if e.SessionSeq == w.seq {
			if w.delivery != e.DeliveryID || w.typ != string(e.Type) || w.sha != e.PayloadSHA {
				return false, fmt.Errorf("usage_watermark_conflict: %w", errUsageConflict)
			}
			if w.ack.Valid {
				accepted = w.ack.Bool
				reason = w.reason.String
				return false, nil
			}
		}
		// D29: a higher done admission does not prove an earlier revisioned
		// usage fact was settled. Keep the admission head monotonic and let
		// the locked SQL settlement baseline decide whether anything is new.
		if err = checkUsageDeliveryUS(ctx, tx, e); err != nil {
			return false, err
		}
		settled := false
		if accepted && inScope {
			snapshot = usageReportSnapshotUS(row, v)
			settled, err = a.usageLedger.SettleFinal(ctx, tx, snapshot)
			if err != nil {
				return false, err
			}
		}
		if e.SessionSeq > w.seq {
			var ackReason any
			if !accepted {
				ackReason = reason
			}
			result, err := tx.ExecContext(ctx, `UPDATE terminal_inbox_watermarks SET w_seq=?,w_delivery_id=?,w_type=?,w_payload_sha=?,w_ack=?,w_ack_reason=?,updated_at=? WHERE machine_id=? AND session_id=? AND outbox_epoch=? AND w_seq=?`, e.SessionSeq, e.DeliveryID, string(e.Type), e.PayloadSHA, accepted, ackReason, time.Now().UTC(), e.MachineID, e.SessionID, e.OutboxEpoch, w.seq)
			if err != nil {
				return false, err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return false, err
			}
			if n != 1 {
				return false, errors.New("usage_watermark_cas_lost")
			}
		} else if settled {
			if _, err = tx.ExecContext(ctx, `UPDATE terminal_inbox_watermarks SET updated_at=? WHERE machine_id=? AND session_id=? AND outbox_epoch=?`, time.Now().UTC(), e.MachineID, e.SessionID, e.OutboxEpoch); err != nil {
				return false, err
			}
		}
		return settled, nil
	}, func(context.Context) error {
		unlock() // Neither SQL locks nor the process gate spans Redis I/O.
		markCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		_, mirrorErr := a.usageLedger.Apply(markCtx, usageReportDeltaUS(snapshot, v))
		markErr := a.usageLedger.FinalCommitted(markCtx, snapshot)
		return errors.Join(mirrorErr, markErr)
	})
	if err != nil {
		a.log.Warn("relay: usage summary not committed", zap.Error(err))
		if errors.Is(err, errUsageConflict) {
			a.metrics.terminalInboxEvents.WithLabelValues("conflict").Inc()
			return a.enqueueTerminalEventAck(machine, conn, frame, false, "usage_conflict")
		}
		return a.closeDaemonForReliableFrame(machine, frame, daemonCloseUsageStoreFailed, err)
	}
	if markErr != nil {
		a.noteActionTelemetryFailure(markErr)
	}
	if written {
		infUsageSummaryWrites.WithLabelValues("final", "written").Inc()
	}

	return a.enqueueTerminalEventAck(machine, conn, frame, accepted, reason)
}

func checkUsageDeliveryUS(ctx context.Context, tx *sql.Tx, e TerminalInboxEvent) error {
	for _, table := range []string{"terminal_event_inbox", "terminal_event_tombstones"} {
		var old TerminalInboxEvent
		var typ string
		err := tx.QueryRowContext(ctx, `SELECT machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,payload_sha FROM `+table+` WHERE machine_id=? AND (delivery_id=? OR (session_id=? AND outbox_epoch=? AND session_seq=?)) LIMIT 1`, e.MachineID, e.DeliveryID, e.SessionID, e.OutboxEpoch, e.SessionSeq).Scan(&old.MachineID, &old.DeliveryID, &old.SessionID, &old.OutboxEpoch, &old.SessionSeq, &typ, &old.PayloadSHA)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		old.Type = wire.Type(typ)
		if !sameTerminalInboxEnvelope(old, e) {
			return fmt.Errorf("usage_delivery_conflict: %w", errUsageConflict)
		}
	}
	return nil
}

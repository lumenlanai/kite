package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Shared by repository wrappers. SQL row locks and CAS are the cross-process guard.
var terminalWatermarkLocks [256]sync.Mutex

func terminalWatermarkLock(machine, session string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(machine + "\x00" + session))
	m := &terminalWatermarkLocks[h.Sum32()%uint32(len(terminalWatermarkLocks))]
	m.Lock()
	return m.Unlock
}
func validTerminalOutboxEpoch(epoch string) bool {
	if epoch == "" {
		return true
	}
	if len(epoch) != 32 {
		return false
	}
	for _, c := range epoch {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

type terminalWatermark struct {
	seq                int64
	delivery, typ, sha string
	ack                sql.NullBool
	reason             sql.NullString
	done               bool
	updated            time.Time
}

const terminalWatermarkColumns = `w_seq,w_delivery_id,w_type,w_payload_sha,w_ack,w_ack_reason,session_done,updated_at`

func scanTerminalWatermark(row interface{ Scan(...any) error }) (terminalWatermark, error) {
	var w terminalWatermark
	err := row.Scan(&w.seq, &w.delivery, &w.typ, &w.sha, &w.ack, &w.reason, &w.done, &w.updated)
	return w, err
}

// lockWatermark is always the first locking read. Legacy seed reads use the
// retained session indexes and never scan/rewrite the historical table at migration.
func (r *mysqlTerminalEventInbox) lockWatermark(ctx context.Context, tx *sql.Tx, e TerminalInboxEvent) (terminalWatermark, bool, error) {
	w, err := scanTerminalWatermark(tx.QueryRowContext(ctx, `SELECT `+terminalWatermarkColumns+` FROM terminal_inbox_watermarks WHERE machine_id=? AND session_id=? AND outbox_epoch=? FOR UPDATE`, e.MachineID, e.SessionID, e.OutboxEpoch))
	if err == nil {
		return w, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return w, false, err
	}
	if e.OutboxEpoch == "" {
		for _, table := range []string{"terminal_event_inbox", "terminal_event_tombstones"} {
			var seed terminalWatermark
			var seedStatus string
			var seedReason sql.NullString
			err = tx.QueryRowContext(ctx, `SELECT session_seq,delivery_id,type,payload_sha,status,last_error FROM `+table+` WHERE machine_id=? AND session_id=? AND outbox_epoch='' ORDER BY session_seq DESC LIMIT 1`, e.MachineID, e.SessionID).Scan(&seed.seq, &seed.delivery, &seed.typ, &seed.sha, &seedStatus, &seedReason)
			// Read status locally below; the head's ACK is the original contract.
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return w, false, err
			}
			if err == nil && seed.seq > w.seq {
				seed.ack = terminalWatermarkACK(seed.typ, seedStatus, seedReason.String)
				seed.done = seed.typ == string(wire.TypeSessionDone) && seedStatus == terminalInboxApplied
				seed.reason = sql.NullString{}
				if seed.ack.Valid && !seed.ack.Bool {
					seed.reason = sql.NullString{String: terminalRejectionReason(seedReason.String), Valid: true}
				}
				w = seed
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT IGNORE INTO terminal_inbox_watermarks (machine_id,session_id,outbox_epoch,w_seq,w_delivery_id,w_type,w_payload_sha,w_ack,w_ack_reason,session_done,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, e.MachineID, e.SessionID, e.OutboxEpoch, w.seq, w.delivery, w.typ, w.sha, w.ack, w.reason, w.done, time.Now().UTC())
	if err != nil {
		return w, false, err
	}
	w, err = scanTerminalWatermark(tx.QueryRowContext(ctx, `SELECT `+terminalWatermarkColumns+` FROM terminal_inbox_watermarks WHERE machine_id=? AND session_id=? AND outbox_epoch=? FOR UPDATE`, e.MachineID, e.SessionID, e.OutboxEpoch))
	return w, true, err
}

func terminalWatermarkACK(typ, status, reason string) sql.NullBool {
	if strings.HasPrefix(reason, acknowledgedTerminalInboxDeadPrefix) {
		return sql.NullBool{Valid: true}
	}
	if typ == string(wire.TypeSessionStarted) && status != terminalInboxApplied {
		return sql.NullBool{}
	}
	return sql.NullBool{Bool: true, Valid: true}
}

func (r *mysqlTerminalEventInbox) putWatermark(ctx context.Context, e TerminalInboxEvent) (terminalInboxPutResult, error) {
	if !validTerminalOutboxEpoch(e.OutboxEpoch) {
		return terminalInboxConflict, nil
	}
	unlock := terminalWatermarkLock(e.MachineID, e.SessionID)
	defer unlock()
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	w, seeded, err := r.lockWatermark(ctx, tx, e)
	if err != nil {
		return 0, err
	}
	if e.SessionSeq <= w.seq {
		// Only a live same-sequence inbox row needs envelope comparison below W.
		// Retained R1 tombstones must not turn an already-consumed sequence into a conflict.
		var old TerminalInboxEvent
		var typ string
		err = tx.QueryRowContext(ctx, `SELECT machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,payload_sha FROM terminal_event_inbox WHERE machine_id=? AND session_id=? AND outbox_epoch=? AND session_seq=? AND status IN ('barrier','pending','processing')`, e.MachineID, e.SessionID, e.OutboxEpoch, e.SessionSeq).Scan(&old.MachineID, &old.DeliveryID, &old.SessionID, &old.OutboxEpoch, &old.SessionSeq, &typ, &old.PayloadSHA)
		if err == nil {
			old.Type = wire.Type(typ)
			if !sameTerminalInboxEnvelope(old, e) {
				return terminalInboxConflict, nil
			}
			if err = tx.Commit(); err != nil {
				return 0, err
			}
			return terminalInboxDuplicate, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if e.SessionSeq == w.seq && (w.delivery != e.DeliveryID || w.typ != string(e.Type) || w.sha != e.PayloadSHA) {
			return terminalInboxConflict, nil
		}
		if err = tx.Commit(); err != nil {
			return 0, err
		}
		if e.SessionSeq < w.seq {
			inMetrics().below.Inc()
		}
		return terminalInboxDuplicate, nil
	}
	// Delivery ID stays globally unique within a machine. Compare both keys,
	// including completed legacy rows whose identity has not yet been pruned.
	for _, table := range []string{"terminal_event_inbox", "terminal_event_tombstones"} {
		var old TerminalInboxEvent
		var typ string
		err = tx.QueryRowContext(ctx, `SELECT machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,payload_sha FROM `+table+` WHERE machine_id=? AND (delivery_id=? OR (session_id=? AND outbox_epoch=? AND session_seq=?)) LIMIT 1`, e.MachineID, e.DeliveryID, e.SessionID, e.OutboxEpoch, e.SessionSeq).Scan(&old.MachineID, &old.DeliveryID, &old.SessionID, &old.OutboxEpoch, &old.SessionSeq, &typ, &old.PayloadSHA)
		if err == nil {
			old.Type = wire.Type(typ)
			if !sameTerminalInboxEnvelope(old, e) {
				return terminalInboxConflict, nil
			}
			if err = tx.Commit(); err != nil {
				return 0, err
			}
			return terminalInboxDuplicate, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	// Only a new admission is fenced by another active epoch. Durable old
	// replays must reproduce their ACK even while the new epoch is being applied.
	var active int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM terminal_event_inbox WHERE machine_id=? AND session_id=? AND outbox_epoch<>? AND status IN ('barrier','pending','processing') LIMIT 1)`, e.MachineID, e.SessionID, e.OutboxEpoch).Scan(&active)
	if err != nil {
		return 0, err
	}
	if active != 0 {
		return 0, errTerminalInboxClaimBusy
	}
	ack := terminalWatermarkACK(string(e.Type), e.Status, e.LastError)
	reason := sql.NullString{}
	if ack.Valid && !ack.Bool {
		reason = sql.NullString{String: terminalRejectionReason(e.LastError), Valid: true}
	}
	if e.Type != wire.TypeSessionUsage {
		value := any(e.Frame)
		if e.Status == terminalInboxDead {
			value = struct{}{}
		}
		frame, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return 0, marshalErr
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO terminal_event_inbox (machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,frame,payload_sha,status,attempts,available_at,last_error,received_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,0,?,?,?,?)`, e.MachineID, e.DeliveryID, e.SessionID, e.OutboxEpoch, e.SessionSeq, string(e.Type), frame, e.PayloadSHA, e.Status, e.AvailableAt, e.LastError, e.ReceivedAt, e.UpdatedAt)
		if err != nil {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE terminal_inbox_watermarks SET w_seq=?,w_delivery_id=?,w_type=?,w_payload_sha=?,w_ack=?,w_ack_reason=?,updated_at=?,session_done=IF(?='session.started',0,session_done) WHERE machine_id=? AND session_id=? AND outbox_epoch=? AND w_seq=?`, e.SessionSeq, e.DeliveryID, string(e.Type), e.PayloadSHA, ack, reason, time.Now().UTC(), string(e.Type), e.MachineID, e.SessionID, e.OutboxEpoch, w.seq)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != 1 {
		return 0, errors.New("terminal watermark CAS lost")
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	if e.SessionSeq > w.seq+1 && !(seeded && e.OutboxEpoch != "") {
		reason := "anomaly"
		if seeded {
			reason = "seeded"
		}
		inMetrics().gaps.WithLabelValues(reason).Inc()
	}
	return terminalInboxAccepted, nil
}

// LookupEvent is the production lookup: all keys are explicit. The legacy
// LookupDelivery API remains for old test fixtures and consumers.
func (r *mysqlTerminalEventInbox) LookupEvent(ctx context.Context, e TerminalInboxEvent) (*TerminalInboxEvent, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	w, wErr := scanTerminalWatermark(r.pg.db.QueryRowContext(ctx, `SELECT `+terminalWatermarkColumns+` FROM terminal_inbox_watermarks WHERE machine_id=? AND session_id=? AND outbox_epoch=?`, e.MachineID, e.SessionID, e.OutboxEpoch))
	if wErr != nil && !errors.Is(wErr, sql.ErrNoRows) {
		return nil, wErr
	}
	if wErr == nil && e.SessionSeq < w.seq {
		// A retained dead row keeps its rejection below the watermark: only rows
		// already gone (applied, or dead and pruned) read back as applied.
		live, err := scanTerminalInboxEvent(r.pg.db.QueryRowContext(ctx, `SELECT `+terminalInboxSelectColumns+` FROM terminal_event_inbox i WHERE i.machine_id=? AND i.delivery_id=? AND i.status IN ('barrier','pending','processing','dead')`, e.MachineID, e.DeliveryID))
		if err == nil {
			if !sameTerminalInboxEnvelope(*live, e) {
				return nil, errors.New("terminal live replay conflict")
			}
			return live, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		e.Status = terminalInboxApplied
		e.Frame = wire.Frame{}
		return &e, nil
	}
	old, err := r.LookupDelivery(ctx, e.MachineID, e.DeliveryID)
	if err != nil {
		return nil, err
	}
	if old != nil {
		// The old projection does not include the epoch for scrubbed payloads.
		var epoch string
		err = r.pg.db.QueryRowContext(ctx, `SELECT outbox_epoch FROM terminal_event_inbox WHERE machine_id=? AND delivery_id=? UNION ALL SELECT outbox_epoch FROM terminal_event_tombstones WHERE machine_id=? AND delivery_id=? LIMIT 1`, e.MachineID, e.DeliveryID, e.MachineID, e.DeliveryID).Scan(&epoch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			old.OutboxEpoch = epoch
			if sameTerminalInboxEnvelope(*old, e) {
				return old, nil
			}
			return nil, errors.New("terminal replay conflict")
		}
	}
	if errors.Is(wErr, sql.ErrNoRows) {
		return nil, nil
	}
	if e.SessionSeq > w.seq {
		return nil, nil
	}
	e.Frame = wire.Frame{}
	e.Status = terminalInboxApplied
	if e.SessionSeq == w.seq {
		if w.delivery != e.DeliveryID || w.typ != string(e.Type) || w.sha != e.PayloadSHA {
			return nil, errors.New("terminal watermark replay conflict")
		}
		if !w.ack.Valid {
			e.Status = terminalInboxBarrier
		} else if !w.ack.Bool {
			e.Status = terminalInboxDead
			e.LastError = acknowledgedTerminalInboxDeadPrefix + w.reason.String
		}
	}
	return &e, nil
}
func terminalInboxLookupEvent(ctx context.Context, repo TerminalEventInbox, e TerminalInboxEvent) (*TerminalInboxEvent, error) {
	if r, ok := repo.(interface {
		LookupEvent(context.Context, TerminalInboxEvent) (*TerminalInboxEvent, error)
	}); ok {
		return r.LookupEvent(ctx, e)
	}
	return repo.LookupDelivery(ctx, e.MachineID, e.DeliveryID)
}

func (r *mysqlTerminalEventInbox) finishWatermark(ctx context.Context, machine, delivery, worker, reason string, now time.Time) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	// Nonlocking identity discovery precedes the fixed watermark -> inbox -> tombstone lock order.
	var e TerminalInboxEvent
	err := r.pg.db.QueryRowContext(ctx, `SELECT session_id,outbox_epoch,session_seq,type,payload_sha FROM terminal_event_inbox WHERE machine_id=? AND delivery_id=?`, machine, delivery).Scan(&e.SessionID, &e.OutboxEpoch, &e.SessionSeq, &e.Type, &e.PayloadSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return errTerminalInboxLeaseLost
	}
	if err != nil {
		return err
	}
	e.MachineID, e.DeliveryID, e.UpdatedAt = machine, delivery, now
	unlock := terminalWatermarkLock(machine, e.SessionID)
	defer unlock()
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, _, err = r.lockWatermark(ctx, tx, e); err != nil {
		return err
	}
	var status, owner string
	err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(lease_owner,'') FROM terminal_event_inbox WHERE machine_id=? AND delivery_id=? FOR UPDATE`, machine, delivery).Scan(&status, &owner)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status != terminalInboxProcessing || owner != worker) {
		return errTerminalInboxLeaseLost
	}
	if err != nil {
		return err
	}
	ack := terminalWatermarkACK(string(e.Type), terminalInboxApplied, reason)
	if reason != "" {
		e.Status = terminalInboxDead
		ack = terminalWatermarkACK(string(e.Type), terminalInboxDead, reason)
	} else {
		e.Status = terminalInboxApplied
	}
	ackReason := sql.NullString{}
	if ack.Valid && !ack.Bool {
		ackReason = sql.NullString{Valid: true, String: terminalRejectionReason(reason)}
	}
	_, err = tx.ExecContext(ctx, `UPDATE terminal_inbox_watermarks SET w_ack=?,w_ack_reason=?,session_done=GREATEST(session_done,?),updated_at=? WHERE machine_id=? AND session_id=? AND outbox_epoch=? AND w_seq=? AND w_delivery_id=?`, ack, ackReason, e.Type == wire.TypeSessionDone && reason == "", now, machine, e.SessionID, e.OutboxEpoch, e.SessionSeq, delivery)
	if err != nil {
		return err
	}
	if reason == "" {
		if !r.watermarkOnly.Load() {
			if err = r.writeTerminalTombstone(ctx, tx, e, reason, now); err != nil {
				return err
			}
		}
		res, delErr := tx.ExecContext(ctx, `DELETE FROM terminal_event_inbox WHERE machine_id=? AND delivery_id=? AND status='processing' AND lease_owner=?`, machine, delivery, worker)
		if delErr != nil {
			return delErr
		}
		n, delErr := res.RowsAffected()
		if delErr != nil {
			return delErr
		}
		if n != 1 {
			return errTerminalInboxLeaseLost
		}
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE terminal_event_inbox SET status='dead',lease_owner=NULL,lease_until=NULL,last_error=?,frame=JSON_OBJECT(),updated_at=? WHERE machine_id=? AND delivery_id=?`, reason, now, machine, delivery)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (r *mysqlTerminalEventInbox) writeTerminalTombstone(ctx context.Context, tx *sql.Tx, e TerminalInboxEvent, reason string, now time.Time) error {
	var last any
	if strings.HasPrefix(reason, acknowledgedTerminalInboxDeadPrefix) {
		last = reason
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO terminal_event_tombstones (machine_id,delivery_id,session_id,outbox_epoch,session_seq,type,payload_sha,status,last_error,moved_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, e.MachineID, e.DeliveryID, e.SessionID, e.OutboxEpoch, e.SessionSeq, string(e.Type), e.PayloadSHA, e.Status, last, now)
	return err
}

// purgeTerminalInboxMachine is called inside the existing identity/owner transaction.
func purgeTerminalInboxMachine(ctx context.Context, tx *sql.Tx, machine string) error {
	for _, table := range []string{"terminal_inbox_watermarks", "terminal_event_inbox", "terminal_event_tombstones"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE machine_id=?", machine); err != nil {
			return err
		}
	}
	return nil
}

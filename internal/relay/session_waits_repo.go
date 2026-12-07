package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/lumenlanai/kite/wire"
)

// The client cannot supply restored waits: the relay replaces this field with
// the authoritative open questions before forwarding the request.
func (a *App) attachRestoredWaits(req *wire.ConvSnapshotRequest) bool {
	req.RestoredWaits = nil
	req.RestoreID, req.RestorePart, req.RestoreParts = "", 0, 0
	rows, err := a.sessions.repo.LoadSessionWaits(req.SessionID)
	if err != nil {
		return false
	}
	for _, row := range rows {
		if row.State != "open" || row.PayloadKind != "conv_item" || row.Kind != "question" {
			continue
		}
		var item wire.ConvItem
		if json.Unmarshal(row.Payload, &item) != nil {
			return false
		}
		req.RestoredWaits = append(req.RestoredWaits, item)
	}
	return true
}

var errSessionWaitConflict = errors.New("session_wait_conflict")

type sessionWaitRepository interface {
	LoadSessionWaits(string) ([]sessionWait, error)
	LoadOpenSessionWaits() ([]sessionWait, error)
	LoadAnsweredPermissionWaits(int) ([]sessionWait, error)
	LoadSessionWaitPosition(string) (*sessionWaitPosition, error)
	SaveSessionWaits(string, []sessionWaitChange, *sessionWaitPositionChange) error
}

func deleteSessionWaitsTx(ctx context.Context, tx *sql.Tx, sid string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_waits WHERE session_id=?`, sid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM session_wait_positions WHERE session_id=?`, sid)
	return err
}

// payload contains the original wire.TermQuestions or wire.ConvItem.
type sessionWait struct {
	SessionID     string
	WaitID        string
	Kind          string
	Carrier       string
	Epoch         string
	Rev           int64
	ProjectionRev int64
	PayloadKind   string
	Payload       json.RawMessage
	State         string
}

type sessionWaitChange struct {
	Previous *sessionWait // nil means insert; otherwise compare its revision
	Next     sessionWait
}

// Projection position is metadata, not a waiting item. It also records empty
// snapshots, so an old epoch cannot resurrect a card after a relay restart.
type sessionWaitPosition struct {
	SessionID     string
	Epoch         string
	ProjectionRev int64
	Rev           int64
	Retired       []string
	CarryOpen     bool
}
type sessionWaitPositionChange struct {
	Previous *sessionWaitPosition
	Next     sessionWaitPosition
}

func (r *mysqlSessionRepo) LoadSessionWaitPosition(sid string) (*sessionWaitPosition, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	var p sessionWaitPosition
	var raw []byte
	err := r.pg.db.QueryRowContext(ctx, `SELECT session_id,epoch,projection_rev,rev,retired_epochs,carry_open FROM session_wait_positions WHERE session_id=?`, sid).Scan(&p.SessionID, &p.Epoch, &p.ProjectionRev, &p.Rev, &raw, &p.CarryOpen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &p.Retired); err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *mysqlSessionRepo) LoadSessionWaits(sid string) ([]sessionWait, error) {
	return r.loadSessionWaits(sid, false)
}
func (r *mysqlSessionRepo) LoadOpenSessionWaits() ([]sessionWait, error) {
	return r.loadSessionWaits("", true)
}
func (r *mysqlSessionRepo) loadSessionWaits(sid string, openOnly bool) ([]sessionWait, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	q := `SELECT session_id,wait_id,kind,carrier,epoch,rev,projection_rev,payload_kind,payload,state FROM session_waits`
	args := []any{}
	if sid != "" {
		q += ` WHERE session_id=?`
		args = append(args, sid)
	}
	if openOnly {
		q += ` WHERE state='open'`
	}
	rows, err := r.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanSessionWaitRows(rows)
}

func (r *mysqlSessionRepo) LoadAnsweredPermissionWaits(limit int) ([]sessionWait, error) {
	if limit <= 0 {
		limit = 200
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `SELECT session_id,wait_id,kind,carrier,epoch,rev,projection_rev,payload_kind,payload,state FROM session_waits WHERE kind='permission' AND carrier IN ('acp','deepseek-harness') AND state='answered' AND JSON_EXTRACT(payload,'$.permissionDecision') IS NOT NULL ORDER BY answered_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanSessionWaitRows(rows)
}

func scanSessionWaitRows(rows *sql.Rows) ([]sessionWait, error) {
	defer rows.Close()
	var out []sessionWait
	for rows.Next() {
		var w sessionWait
		if err := rows.Scan(&w.SessionID, &w.WaitID, &w.Kind, &w.Carrier, &w.Epoch, &w.Rev, &w.ProjectionRev, &w.PayloadKind, &w.Payload, &w.State); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (r *mysqlSessionRepo) SaveSessionWaits(sid string, changes []sessionWaitChange, position *sessionWaitPositionChange) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if position != nil {
		p := position.Next
		if p.SessionID != sid {
			return errors.New("invalid_wait_session")
		}
		raw, marshalErr := json.Marshal(p.Retired)
		if marshalErr != nil {
			return marshalErr
		}
		if position.Previous == nil {
			if _, err = tx.ExecContext(ctx, `INSERT INTO session_wait_positions(session_id,epoch,projection_rev,rev,retired_epochs,carry_open) VALUES(?,?,?,?,?,?)`, sid, p.Epoch, p.ProjectionRev, p.Rev, raw, p.CarryOpen); err != nil {
				return err
			}
		} else {
			if position.Previous.SessionID != sid || p.Rev <= position.Previous.Rev {
				return errSessionWaitConflict
			}
			result, updateErr := tx.ExecContext(ctx, `UPDATE session_wait_positions SET epoch=?,projection_rev=?,rev=?,retired_epochs=?,carry_open=? WHERE session_id=? AND rev=?`, p.Epoch, p.ProjectionRev, p.Rev, raw, p.CarryOpen, sid, position.Previous.Rev)
			if updateErr != nil {
				return updateErr
			}
			n, countErr := result.RowsAffected()
			if countErr != nil {
				return countErr
			}
			if n != 1 {
				return errSessionWaitConflict
			}
		}
	}
	for _, ch := range changes {
		w := ch.Next
		if w.SessionID != sid {
			return errors.New("invalid_wait_session")
		}
		if ch.Previous != nil && (ch.Previous.WaitID != w.WaitID || ch.Previous.SessionID != sid || w.Rev <= ch.Previous.Rev) {
			return errSessionWaitConflict
		}
		if ch.Previous == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO session_waits(session_id,wait_id,kind,carrier,epoch,rev,projection_rev,payload_kind,payload,state,created_at,updated_at,answered_at) VALUES(?,?,?,?,?,?,?,?,?,?,UTC_TIMESTAMP(6),UTC_TIMESTAMP(6),IF(?='answered',UTC_TIMESTAMP(6),NULL))`, sid, w.WaitID, w.Kind, w.Carrier, w.Epoch, w.Rev, w.ProjectionRev, w.PayloadKind, []byte(w.Payload), w.State, w.State)
			if err != nil {
				return fmt.Errorf("insert wait: %w", err)
			}
			continue
		}
		var result sql.Result
		result, err = tx.ExecContext(ctx, `UPDATE session_waits SET kind=?,carrier=?,epoch=?,rev=?,projection_rev=?,payload_kind=?,payload=?,state=?,updated_at=UTC_TIMESTAMP(6),answered_at=IF(?='answered',COALESCE(answered_at,UTC_TIMESTAMP(6)),NULL) WHERE session_id=? AND wait_id=? AND rev=?`, w.Kind, w.Carrier, w.Epoch, w.Rev, w.ProjectionRev, w.PayloadKind, []byte(w.Payload), w.State, w.State, sid, w.WaitID, ch.Previous.Rev)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errSessionWaitConflict
		}
	}
	return tx.Commit()
}

// The in-memory implementation keeps waits separate from session events.
func (r *memSessionRepo) deleteMemoryWaitsLocked(sid string) {
	delete(r.waits, sid)
	delete(r.waitPositions, sid)
}

func (r *memSessionRepo) LoadSessionWaitPosition(sid string) (*sessionWaitPosition, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.waitPositions[sid]
	if !ok {
		return nil, nil
	}
	p.Retired = append([]string(nil), p.Retired...)
	return &p, nil
}

func (r *memSessionRepo) LoadSessionWaits(sid string) ([]sessionWait, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []sessionWait
	for key, waits := range r.waits {
		if sid != "" && key != sid {
			continue
		}
		for _, w := range waits {
			w.Payload = append(json.RawMessage(nil), w.Payload...)
			out = append(out, w)
		}
	}
	return out, nil
}

func (r *memSessionRepo) LoadOpenSessionWaits() ([]sessionWait, error) {
	rows, err := r.LoadSessionWaits("")
	if err != nil {
		return nil, err
	}
	var out []sessionWait
	for _, row := range rows {
		if row.State == "open" {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *memSessionRepo) LoadAnsweredPermissionWaits(limit int) ([]sessionWait, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := r.LoadSessionWaits("")
	if err != nil {
		return nil, err
	}
	var out []sessionWait
	for _, row := range rows {
		if row.Kind == "permission" && isACPWaitCarrier(row.Carrier) && row.State == "answered" {
			var item wire.ConvItem
			if json.Unmarshal(row.Payload, &item) == nil && item.PermissionDecision.Valid() {
				out = append(out, row)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		var a, b struct {
			EndedAt int64 `json:"endedAt"`
		}
		_ = json.Unmarshal(out[i].Payload, &a)
		_ = json.Unmarshal(out[j].Payload, &b)
		return a.EndedAt > b.EndedAt
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memSessionRepo) SaveSessionWaits(sid string, changes []sessionWaitChange, position *sessionWaitPositionChange) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var nextPosition sessionWaitPosition
	if position != nil {
		p := position.Next
		if p.SessionID != sid {
			return errors.New("invalid_wait_session")
		}
		old, exists := r.waitPositions[sid]
		if position.Previous == nil && exists || position.Previous != nil && !exists {
			return errSessionWaitConflict
		}
		if position.Previous != nil {
			if old.Rev != position.Previous.Rev || p.Rev <= old.Rev {
				return errSessionWaitConflict
			}
		}
		nextPosition = p
		nextPosition.Retired = append([]string(nil), p.Retired...)
	}
	items := make(map[string]sessionWait)
	for id, w := range r.waits[sid] {
		items[id] = w
	}
	for _, ch := range changes {
		if ch.Next.SessionID != sid {
			return errors.New("invalid_wait_session")
		}
		if ch.Previous != nil && (ch.Previous.WaitID != ch.Next.WaitID || ch.Previous.SessionID != sid || ch.Next.Rev <= ch.Previous.Rev) {
			return errSessionWaitConflict
		}
		old, exists := items[ch.Next.WaitID]
		if ch.Previous == nil && exists || ch.Previous != nil && (!exists || old.Rev != ch.Previous.Rev) {
			return errSessionWaitConflict
		}
		next := ch.Next
		next.Payload = append(json.RawMessage(nil), next.Payload...)
		items[ch.Next.WaitID] = next
	}
	if r.waits == nil {
		r.waits = make(map[string]map[string]sessionWait)
	}
	r.waits[sid] = items
	if position != nil {
		if r.waitPositions == nil {
			r.waitPositions = make(map[string]sessionWaitPosition)
		}
		r.waitPositions[sid] = nextPosition
	}
	return nil
}

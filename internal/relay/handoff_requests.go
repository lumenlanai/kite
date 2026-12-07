package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// Production requests live in MySQL. The map is only the no-DSN development backend.
// Claim leases survive a relay restart and make the former main and fallback mutually exclusive.
type handoffRequestStore struct {
	onChange func()
	db       *sql.DB
	mu       sync.Mutex
	mem      map[string]handoffRequest
	wake     chan struct{}
}

func (s *handoffRequestStore) put(ctx context.Context, req handoffRequest) error {
	defer s.signal()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.mem == nil {
			s.mem = make(map[string]handoffRequest)
		}
		s.mem[req.ID] = req
		return nil
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var fallback any
	if !req.FallbackAt.IsZero() {
		fallback = req.FallbackAt
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO action_handoff_requests
 (id,owner,task_id,payload,expires_at,fallback_at,claimed_until) VALUES (?,?,?,?,?,?,NULL)
 ON DUPLICATE KEY UPDATE payload=VALUES(payload),expires_at=VALUES(expires_at),fallback_at=VALUES(fallback_at),claimed_until=NULL`, req.ID, req.Owner, req.Spec.TaskID, payload, req.ExpiresAt, fallback)
	return err
}

func (s *handoffRequestStore) get(ctx context.Context, id, owner string) (handoffRequest, bool, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		req, ok := s.mem[id]
		return req, ok && req.Owner == owner && time.Now().Before(req.ExpiresAt), nil
	}
	var payload []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM action_handoff_requests WHERE id=? AND owner=? AND expires_at>?`, id, owner, time.Now()).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return handoffRequest{}, false, nil
	}
	if err != nil {
		return handoffRequest{}, false, err
	}
	var req handoffRequest
	if err = json.Unmarshal(payload, &req); err != nil {
		return req, false, err
	}
	return req, true, nil
}

func (s *handoffRequestStore) list(ctx context.Context, owner, taskID string) ([]handoffRequest, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []handoffRequest
		for _, req := range s.mem {
			if (owner == "" || req.Owner == owner) && (taskID == "" || req.Spec.TaskID == taskID) {
				out = append(out, req)
			}
		}
		return out, nil
	}
	query := `SELECT payload FROM action_handoff_requests WHERE 1=1`
	var args []any
	if owner != "" {
		query += " AND owner=?"
		args = append(args, owner)
	}
	if taskID != "" {
		query += " AND task_id=?"
		args = append(args, taskID)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []handoffRequest
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var req handoffRequest
		if err = json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

func (s *handoffRequestStore) remove(ctx context.Context, id string) error {
	defer s.signal()
	if s.db == nil {
		s.mu.Lock()
		delete(s.mem, id)
		s.mu.Unlock()
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM action_handoff_requests WHERE id=?`, id)
	return err
}

func (s *handoffRequestStore) drop(ctx context.Context, owner, taskID string) error {
	defer s.signal()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for id, req := range s.mem {
			if req.Owner == owner && req.Spec.TaskID == taskID {
				delete(s.mem, id)
			}
		}
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM action_handoff_requests WHERE owner=? AND task_id=?`, owner, taskID)
	return err
}

func (s *handoffRequestStore) claim(ctx context.Context, id, owner string) (bool, error) {
	now := time.Now()
	until := now.Add(90 * time.Second)
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		req, ok := s.mem[id]
		if !ok || req.Owner != owner || !now.Before(req.ExpiresAt) || now.Before(req.claimedUntil) {
			return false, nil
		}
		req.claimedUntil = until
		s.mem[id] = req
		return true, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE action_handoff_requests SET claimed_until=? WHERE id=? AND owner=? AND expires_at>? AND (claimed_until IS NULL OR claimed_until<=?)`, until, id, owner, now, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *handoffRequestStore) arm(ctx context.Context, id, owner string, at time.Time) error {
	defer s.signal()
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		req, ok := s.mem[id]
		if !ok || req.Owner != owner {
			return errors.New("handoff_request_not_found")
		}
		req.FallbackAt = at
		s.mem[id] = req
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE action_handoff_requests SET fallback_at=?,payload=JSON_SET(payload,'$.FallbackAt',?) WHERE id=? AND owner=?`, at, at.UTC().Format(time.RFC3339Nano), id, owner)
	return err
}

func (s *handoffRequestStore) setPrompt(ctx context.Context, id, owner, prompt string) error {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		req, ok := s.mem[id]
		if !ok || req.Owner != owner {
			return nil
		}
		req.Prompt = prompt
		s.mem[id] = req
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE action_handoff_requests SET payload=JSON_SET(payload,'$.Prompt',?) WHERE id=? AND owner=?`, prompt, id, owner)
	return err
}

func (s *handoffRequestStore) signal() {
	if s.onChange != nil {
		s.onChange()
	}
	s.mu.Lock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	s.mu.Unlock()
}

func handoffRequestDeadline(req handoffRequest, claimed time.Time) time.Time {
	due := req.ExpiresAt
	if !req.FallbackAt.IsZero() && req.Spec.Target != nil {
		fallback := req.FallbackAt
		if claimed.After(fallback) {
			fallback = claimed
		}
		if fallback.Before(due) {
			due = fallback
		}
	}
	return due
}

func (s *handoffRequestStore) nextDeadline(ctx context.Context) (time.Time, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var next time.Time
		for _, req := range s.mem {
			due := handoffRequestDeadline(req, req.claimedUntil)
			if next.IsZero() || due.Before(next) {
				next = due
			}
		}
		return next, nil
	}
	var next sql.NullTime
	// MySQL 8.0.13 在 MIN() 套函数表达式时按字符串返回，驱动无法解析成时间；显式 CAST 让列类型回到 DATETIME(6)。
	err := s.db.QueryRowContext(ctx, `SELECT CAST(MIN(LEAST(expires_at,IFNULL(GREATEST(fallback_at,IFNULL(claimed_until,fallback_at)),expires_at))) AS DATETIME(6)) FROM action_handoff_requests`).Scan(&next)
	return next.Time, err
}

func (a *App) runHandoverFallbacks(ctx context.Context) {
	a.startSAJobs(ctx, "handoff.fallback")
}

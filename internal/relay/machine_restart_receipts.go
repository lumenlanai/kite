package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/ext"
)

// A committed business fact carries its stable audit intent until checked audit confirmation.
// No lease, background keeper, or second receipt channel owns this intent.
type restartReceipt ext.RestartReceipt
type restartAuditCursor struct {
	At  time.Time
	Key string
}

type restartDispatchLocker func(context.Context, *sql.Tx) (AuditEntry, error)
type restartReceiptStore interface {
	Durable() bool
	Put(context.Context, string, wire.DaemonRestartResult, bool, restartDispatchLocker) (*restartReceipt, error)
	MarkAudited(context.Context, string) error
	List(context.Context, string, string, time.Time, int) ([]restartReceipt, error)
	PendingAudit(context.Context, string, restartAuditCursor, time.Time, int) ([]restartReceipt, error)
}

func restartReceiptKey(machine string, v wire.DaemonRestartResult) string {
	raw, _ := json.Marshal([]string{machine, v.RequestID, v.StartedAt, v.Status})
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func makeRestartReceipt(machine string, v wire.DaemonRestartResult, dispatch AuditEntry) restartReceipt {
	key := restartReceiptKey(machine, v)
	at := time.Now().UTC().Truncate(time.Microsecond)
	raw, _ := json.Marshal(v)
	audit := AuditEntry{At: at, Kind: AuditDaemonRestart, MachineID: machine, Actor: dispatch.Actor, Target: "kite:restart:" + key, Result: v.Status, Detail: string(raw)}
	return restartReceipt{Key: key, MachineID: machine, Result: v, Actor: dispatch.Actor, At: at, Audit: &audit, AuditPending: true}
}
func (r restartReceipt) event() AuditEntry {
	raw, _ := json.Marshal(r.Result)
	return AuditEntry{At: r.At, Kind: AuditDaemonRestart, MachineID: r.MachineID, Actor: r.Actor, Target: r.Result.RequestID, Result: r.Result.Status, Detail: string(raw)}
}
func checkRestartDispatch(dispatch AuditEntry, v wire.DaemonRestartResult) error {
	var d restartDispatch
	if dispatch.Actor == "" || dispatch.Result != "dispatched" || json.Unmarshal([]byte(dispatch.Detail), &d) != nil || d.StartedAt != v.StartedAt {
		return errors.New("restart_dispatch_mismatch")
	}
	return nil
}
func sameRestartReceipt(r restartReceipt, v wire.DaemonRestartResult) bool { return r.Result == v }

type memRestartReceipts struct {
	mu   sync.Mutex
	rows map[string]restartReceipt
}

func (*memRestartReceipts) Durable() bool { return false }
func (s *memRestartReceipts) Put(ctx context.Context, machine string, v wire.DaemonRestartResult, synthetic bool, lock restartDispatchLocker) (*restartReceipt, error) {
	dispatch, err := lock(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err = checkRestartDispatch(dispatch, v); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := restartReceiptKey(machine, v)
	if old, ok := s.rows[key]; ok {
		if !sameRestartReceipt(old, v) {
			return nil, errors.New("restart_receipt_conflict")
		}
		return &old, nil
	}
	for _, old := range s.rows {
		if old.MachineID == machine && old.Result.RequestID == v.RequestID && restartPhaseRank(old.Result.Status) >= 4 {
			if synthetic {
				return nil, nil
			}
			if restartPhaseRank(v.Status) >= 4 && old.Result.Status != v.Status {
				return nil, errors.New("restart_terminal_conflict")
			}
		}
	}
	row := makeRestartReceipt(machine, v, dispatch)
	if s.rows == nil {
		s.rows = map[string]restartReceipt{}
	}
	s.rows[key] = row
	return &row, nil
}
func (s *memRestartReceipts) MarkAudited(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[key]
	if !ok {
		return errors.New("restart_receipt_missing")
	}
	r.Audit = nil
	r.AuditPending = false
	s.rows[key] = r
	return nil
}
func (s *memRestartReceipts) List(ctx context.Context, machine, request string, since time.Time, limit int) ([]restartReceipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := []restartReceipt{}
	for _, r := range s.rows {
		if r.MachineID == machine && (request == "" || r.Result.RequestID == request) && !r.At.Before(since) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].At.After(rows[j].At) })
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// Keyset pages visit each intent at most once in this startup, including failures.
func (s *memRestartReceipts) PendingAudit(ctx context.Context, machine string, after restartAuditCursor, before time.Time, limit int) ([]restartReceipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := []restartReceipt{}
	for _, r := range s.rows {
		if r.AuditPending && (machine == "" || r.MachineID == machine) && (before.IsZero() || !r.At.After(before)) && (after.At.IsZero() || r.At.After(after.At) || r.At.Equal(after.At) && r.Key > after.Key) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].At.Equal(rows[j].At) {
			return rows[i].Key < rows[j].Key
		}
		return rows[i].At.Before(rows[j].At)
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

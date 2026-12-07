package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	terminalFinalizationPending    = "pending"
	terminalFinalizationProcessing = "processing"
	terminalFinalizationApplied    = "applied"
)

var (
	terminalFinalizationLease    = 30 * time.Second
	errTerminalFinalizationLease = errors.New("terminal session finalization lease lost")
)

type terminalTrafficFinalization struct {
	Row        TrafficUsageRow `json:"row"`
	Day        string          `json:"day"`
	RecordedAt time.Time       `json:"recordedAt,omitempty"`
}

type terminalShellAudit struct {
	Actor  string    `json:"actor"`
	At     time.Time `json:"at"`
	Detail string    `json:"detail"`
}

// terminalSessionNotification freezes every user-visible field at the same durable
// session lifecycle boundary as the finalization key.  The worker must never consult
// the mutable sessions table: a delete or a later lifecycle reusing the same session ID
// cannot suppress, redirect, or rewrite this notification/push.
type terminalSessionNotification struct {
	Recipient string          `json:"recipient"`
	Type      string          `json:"type"`
	Category  string          `json:"category"`
	Title     string          `json:"title"`
	Body      string          `json:"body"`
	Payload   json.RawMessage `json:"payload"`
	Push      pushEvent       `json:"push"`
}

type terminalFinalizationIntent struct {
	Key              string
	SessionID        string
	MachineID        string
	Code             string
	Ops              opsEvent
	Traffic          *terminalTrafficFinalization
	ShellAudit       *terminalShellAudit
	Notification     *terminalSessionNotification
	PayloadSHA       string
	Status           string
	Attempts         int
	AvailableAt      time.Time
	LeaseOwner       string
	LeaseUntil       time.Time
	LastError        string
	TrafficAppliedAt *time.Time
	OpsAppliedAt     *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
	AppliedAt        *time.Time
}

// terminalFinalizationPutResult distinguishes three materially different duplicate
// outcomes.  A caller may discard a detached traffic tail only when this INSERT won or
// the durable row is byte-for-byte the same intent.  A row for the same lifecycle with a
// different payload (for example another relay's synthetic traffic=nil finalization)
// does not own the caller's tail and must send it back through the addendum/flush path.
type terminalFinalizationPutResult struct {
	Inserted      bool
	ExistingExact bool
}

func (r terminalFinalizationPutResult) ownsExactIntent() bool {
	return r.Inserted || r.ExistingExact
}

func terminalSessionFinalizationKey(sessionID string, endedAt time.Time) string {
	// sessions.ended_at is DATETIME(6).  Canonicalize before deriving the durable key so
	// hot nanoseconds and post-restart hydrated microseconds identify one lifecycle.
	endedAt = endedAt.UTC().Truncate(time.Microsecond)
	sum := sha256.Sum256([]byte(sessionID + "\x00" + endedAt.Format(time.RFC3339Nano)))
	return "kite:finalize:" + hex.EncodeToString(sum[:])
}

func newTerminalFinalizationIntent(sess Session, code string, traffic *terminalTrafficFinalization,
	shellAudit *terminalShellAudit, notification *terminalSessionNotification, now time.Time,
) (terminalFinalizationIntent, error) {
	if sess.ID == "" || sess.MachineID == "" || sess.EndedAt == nil {
		return terminalFinalizationIntent{}, errors.New("ended session identity required for finalization")
	}
	endedAt := sess.EndedAt.UTC().Truncate(time.Microsecond)
	key := terminalSessionFinalizationKey(sess.ID, endedAt)
	ops := opsEvent{
		Event: opsEventSessionEnd, EventTime: endedAt, Channel: "relay",
		ReportID: "kite-session-end-" + key[len("kite:finalize:"):],
		Props:    map[string]any{"session_id": sess.ID, "machine_id": sess.MachineID, "code": code},
	}
	payload, err := json.Marshal(struct {
		SessionID    string                       `json:"sessionId"`
		MachineID    string                       `json:"machineId"`
		Code         string                       `json:"code"`
		Ops          opsEvent                     `json:"ops"`
		Traffic      *terminalTrafficFinalization `json:"traffic,omitempty"`
		ShellAudit   *terminalShellAudit          `json:"shellAudit,omitempty"`
		Notification *terminalSessionNotification `json:"notification,omitempty"`
	}{sess.ID, sess.MachineID, code, ops, traffic, shellAudit, notification})
	if err != nil {
		return terminalFinalizationIntent{}, err
	}
	sum := sha256.Sum256(payload)
	return terminalFinalizationIntent{
		Key: key, SessionID: sess.ID, MachineID: sess.MachineID, Code: code,
		Ops: ops, Traffic: traffic, ShellAudit: shellAudit, Notification: notification,
		PayloadSHA: hex.EncodeToString(sum[:]),
		Status:     terminalFinalizationPending, AvailableAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil
}

type terminalFinalizationOutbox interface {
	ActivationTime(context.Context) (time.Time, error)
	// HasSession is the permanent receiver-side lifecycle tombstone used to reject a
	// late/queued session.started after the user deleted an ended session.  Explicit
	// resume is separately authorized by resumeInflight.
	HasSession(context.Context, string) (bool, error)
	Put(context.Context, terminalFinalizationIntent) (terminalFinalizationPutResult, error)
	Claim(context.Context, string, time.Time, time.Duration) (*terminalFinalizationIntent, error)
	Renew(context.Context, string, string, time.Time, time.Duration) error
	// ApplyTraffic must atomically settle the stored monthly/daily deltas and persist
	// traffic_applied_at in production.  This prevents a crash from double-incrementing.
	ApplyTraffic(context.Context, string, string, time.Time) error
	MarkOpsApplied(context.Context, string, string, time.Time) error
	MarkApplied(context.Context, string, string, time.Time) error
	Release(context.Context, string, string, string, time.Time) error
	PruneApplied(context.Context, time.Time, int) (int64, error)
}

type memTerminalFinalizationOutbox struct {
	mu          sync.Mutex
	intents     map[string]*terminalFinalizationIntent
	traffic     TrafficRepo
	ledger      TrafficLedger
	activatedAt time.Time
}

func newMemTerminalFinalizationOutbox(traffic TrafficRepo, ledger TrafficLedger) *memTerminalFinalizationOutbox {
	return &memTerminalFinalizationOutbox{
		intents: make(map[string]*terminalFinalizationIntent), traffic: traffic, ledger: ledger,
		activatedAt: time.Now(),
	}
}

func (m *memTerminalFinalizationOutbox) ActivationTime(context.Context) (time.Time, error) {
	return m.activatedAt, nil
}

func (m *memTerminalFinalizationOutbox) HasSession(_ context.Context, sessionID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, intent := range m.intents {
		if intent.SessionID == sessionID {
			return true, nil
		}
	}
	return false, nil
}

func cloneTerminalFinalizationIntent(in *terminalFinalizationIntent) *terminalFinalizationIntent {
	if in == nil {
		return nil
	}
	out := *in
	if in.Traffic != nil {
		traffic := *in.Traffic
		out.Traffic = &traffic
	}
	if in.ShellAudit != nil {
		audit := *in.ShellAudit
		out.ShellAudit = &audit
	}
	if in.Notification != nil {
		notification := *in.Notification
		notification.Payload = append(json.RawMessage(nil), in.Notification.Payload...)
		out.Notification = &notification
	}
	return &out
}

func (m *memTerminalFinalizationOutbox) Put(_ context.Context, intent terminalFinalizationIntent) (terminalFinalizationPutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.intents[intent.Key]; existing != nil {
		if existing.SessionID != intent.SessionID {
			return terminalFinalizationPutResult{}, errors.New("terminal finalization key identity conflict")
		}
		// 机器合并会把已结束的会话改挂到新机器上（sessions.machine_id 被改写），同一生命周期的收尾意图
		// 仍记着旧机器。这不是另一次收尾：先落的那一条照旧生效，不再每轮对账报一次冲突。
		if existing.MachineID != intent.MachineID {
			return terminalFinalizationPutResult{}, nil
		}
		// A daemon's exact done may refine a synthetic daemon_restart/machine_offline
		// without changing EndedAt.  That is the same lifecycle, not a second usage
		// event: the first durable intent wins even if its diagnostic code differs.  Tell
		// the caller whether the existing row actually owns this exact detached tail.
		return terminalFinalizationPutResult{ExistingExact: existing.PayloadSHA == intent.PayloadSHA}, nil
	}
	m.intents[intent.Key] = cloneTerminalFinalizationIntent(&intent)
	return terminalFinalizationPutResult{Inserted: true}, nil
}

func (m *memTerminalFinalizationOutbox) Claim(_ context.Context, worker string, now time.Time, lease time.Duration) (*terminalFinalizationIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *terminalFinalizationIntent
	for _, intent := range m.intents {
		claimable := intent.Status == terminalFinalizationPending && !intent.AvailableAt.After(now)
		claimable = claimable || (intent.Status == terminalFinalizationProcessing && !intent.LeaseUntil.After(now))
		if !claimable {
			continue
		}
		if best == nil || intent.CreatedAt.Before(best.CreatedAt) ||
			(intent.CreatedAt.Equal(best.CreatedAt) && intent.Key < best.Key) {
			best = intent
		}
	}
	if best == nil {
		return nil, nil
	}
	best.Status = terminalFinalizationProcessing
	best.Attempts++
	best.LeaseOwner = worker
	best.LeaseUntil = now.Add(lease)
	best.UpdatedAt = now
	return cloneTerminalFinalizationIntent(best), nil
}

func (m *memTerminalFinalizationOutbox) withLease(key, worker string) (*terminalFinalizationIntent, error) {
	intent := m.intents[key]
	if intent == nil || intent.Status != terminalFinalizationProcessing || intent.LeaseOwner != worker {
		return nil, errTerminalFinalizationLease
	}
	return intent, nil
}

func (m *memTerminalFinalizationOutbox) Renew(_ context.Context, key, worker string, now time.Time, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent, err := m.withLease(key, worker)
	if err != nil {
		return err
	}
	intent.LeaseUntil = now.Add(lease)
	intent.UpdatedAt = now
	return nil
}

func (m *memTerminalFinalizationOutbox) ApplyTraffic(ctx context.Context, key, worker string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent, err := m.withLease(key, worker)
	if err != nil {
		return err
	}
	if intent.TrafficAppliedAt != nil {
		return nil
	}
	if intent.Traffic != nil {
		row := intent.Traffic.Row
		if m.traffic != nil && (row.Down > 0 || row.Up > 0) {
			if err := m.traffic.UpsertDelta(ctx, []TrafficUsageRow{row}); err != nil {
				return err
			}
		}
		if m.ledger != nil && row.AccountID != "" && row.Down+row.Up > 0 {
			var err error
			if timed, ok := m.ledger.(interface {
				recordAt(context.Context, string, int64, time.Time) error
			}); ok && !intent.Traffic.RecordedAt.IsZero() {
				err = timed.recordAt(ctx, row.AccountID, row.Down+row.Up, intent.Traffic.RecordedAt)
			} else {
				err = m.ledger.RecordDaily(ctx, row.AccountID, row.Down+row.Up)
			}
			if err != nil {
				return err
			}
		}
	}
	intent.TrafficAppliedAt = &now
	intent.UpdatedAt = now
	return nil
}

func (m *memTerminalFinalizationOutbox) MarkOpsApplied(_ context.Context, key, worker string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent, err := m.withLease(key, worker)
	if err != nil {
		return err
	}
	intent.OpsAppliedAt = &now
	intent.UpdatedAt = now
	return nil
}

func (m *memTerminalFinalizationOutbox) MarkApplied(_ context.Context, key, worker string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent, err := m.withLease(key, worker)
	if err != nil {
		return err
	}
	if intent.TrafficAppliedAt == nil || intent.OpsAppliedAt == nil {
		return fmt.Errorf("terminal finalization effects incomplete")
	}
	intent.Status = terminalFinalizationApplied
	intent.LeaseOwner = ""
	intent.LeaseUntil = time.Time{}
	intent.LastError = ""
	intent.UpdatedAt = now
	intent.AppliedAt = &now
	// Keep only the permanent lifecycle identity/hash and application markers.  The
	// user-visible/audit/traffic payload has reached its idempotent sink and must not
	// inherit tombstone retention.
	intent.Code = ""
	intent.Ops = opsEvent{}
	intent.Traffic = nil
	intent.ShellAudit = nil
	intent.Notification = nil
	return nil
}

func (m *memTerminalFinalizationOutbox) Release(_ context.Context, key, worker, reason string, retryAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent, err := m.withLease(key, worker)
	if err != nil {
		return err
	}
	intent.Status = terminalFinalizationPending
	intent.LeaseOwner = ""
	intent.LeaseUntil = time.Time{}
	intent.LastError = reason
	intent.AvailableAt = retryAt
	intent.UpdatedAt = time.Now()
	return nil
}

func (m *memTerminalFinalizationOutbox) PruneApplied(_ context.Context, before time.Time, limit int) (int64, error) {
	// Applied rows are permanent lifecycle-key tombstones.  Reconciliation scans ended
	// sessions and would recreate a deleted row, replaying ops/push after their shorter
	// outboxes expire.  Keep them until a compact applied-key ledger exists.
	return 0, nil
}

package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	terminalPushPending    = "pending"
	terminalPushProcessing = "processing"
	terminalPushApplied    = "applied"
)

var (
	terminalPushLease    = 30 * time.Second
	errTerminalPushLease = errors.New("terminal push outbox lease lost")
)

// terminalPushIntent is a durable hand-off to the external push gateway.  DedupeKey
// is both the local primary key and the gateway idempotency key.  The lifecycle inbox
// may be marked applied as soon as Put succeeds; HTTP delivery is intentionally owned
// by the independent worker below.
type terminalPushIntent struct {
	DedupeKey   string
	Event       pushEvent
	PayloadSHA  string
	Status      string
	Attempts    int
	AvailableAt time.Time
	LeaseOwner  string
	LeaseUntil  time.Time
	LastError   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	AppliedAt   *time.Time
}

func newTerminalPushIntent(event pushEvent, now time.Time) (terminalPushIntent, error) {
	raw, err := json.Marshal(event)
	if err != nil {
		return terminalPushIntent{}, err
	}
	sum := sha256.Sum256(raw)
	return terminalPushIntent{
		DedupeKey: event.DedupeKey, Event: event, PayloadSHA: hex.EncodeToString(sum[:]),
		Status: terminalPushPending, AvailableAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil
}

type terminalPushOutbox interface {
	Put(context.Context, terminalPushIntent) error
	Claim(context.Context, string, time.Time, time.Duration) (*terminalPushIntent, error)
	Renew(context.Context, string, string, time.Time, time.Duration) error
	MarkApplied(context.Context, string, string, time.Time) error
	Release(context.Context, string, string, string, time.Time) error
	PruneApplied(context.Context, time.Time, int) (int64, error)
	PendingCount(context.Context) (int64, error)
}

type memTerminalPushOutbox struct {
	mu      sync.Mutex
	intents map[string]*terminalPushIntent
}

func newMemTerminalPushOutbox() *memTerminalPushOutbox {
	return &memTerminalPushOutbox{intents: make(map[string]*terminalPushIntent)}
}

func cloneTerminalPushIntent(in *terminalPushIntent) *terminalPushIntent {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func (m *memTerminalPushOutbox) Put(_ context.Context, intent terminalPushIntent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.intents[intent.DedupeKey]; existing != nil {
		if existing.PayloadSHA != intent.PayloadSHA {
			return errors.New("terminal push dedupe key payload conflict")
		}
		return nil
	}
	m.intents[intent.DedupeKey] = cloneTerminalPushIntent(&intent)
	return nil
}

func (m *memTerminalPushOutbox) Claim(_ context.Context, worker string, now time.Time, lease time.Duration) (*terminalPushIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *terminalPushIntent
	for _, intent := range m.intents {
		claimable := intent.Status == terminalPushPending && !intent.AvailableAt.After(now)
		claimable = claimable || (intent.Status == terminalPushProcessing && !intent.LeaseUntil.After(now))
		if !claimable {
			continue
		}
		if best == nil || intent.CreatedAt.Before(best.CreatedAt) ||
			(intent.CreatedAt.Equal(best.CreatedAt) && intent.DedupeKey < best.DedupeKey) {
			best = intent
		}
	}
	if best == nil {
		return nil, nil
	}
	best.Status = terminalPushProcessing
	best.Attempts++
	best.LeaseOwner = worker
	best.LeaseUntil = now.Add(lease)
	best.UpdatedAt = now
	return cloneTerminalPushIntent(best), nil
}

func (m *memTerminalPushOutbox) Renew(_ context.Context, key, worker string, now time.Time, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent := m.intents[key]
	if intent == nil || intent.Status != terminalPushProcessing || intent.LeaseOwner != worker {
		return errTerminalPushLease
	}
	intent.LeaseUntil = now.Add(lease)
	intent.UpdatedAt = now
	return nil
}

func (m *memTerminalPushOutbox) MarkApplied(_ context.Context, key, worker string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent := m.intents[key]
	if intent == nil || intent.Status != terminalPushProcessing || intent.LeaseOwner != worker {
		return errTerminalPushLease
	}
	intent.Status = terminalPushApplied
	intent.LeaseOwner = ""
	intent.LeaseUntil = time.Time{}
	intent.LastError = ""
	intent.UpdatedAt = now
	intent.AppliedAt = &now
	// The hash + dedupe key are the lifetime replay tombstone.  Scrub the user-facing
	// payload once delivered so permanent idempotency does not extend message retention.
	intent.Event = pushEvent{}
	return nil
}

func (m *memTerminalPushOutbox) Release(_ context.Context, key, worker, reason string, retryAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	intent := m.intents[key]
	if intent == nil || intent.Status != terminalPushProcessing || intent.LeaseOwner != worker {
		return errTerminalPushLease
	}
	intent.Status = terminalPushPending
	intent.LeaseOwner = ""
	intent.LeaseUntil = time.Time{}
	intent.LastError = reason
	intent.AvailableAt = retryAt
	intent.UpdatedAt = time.Now()
	return nil
}

func (m *memTerminalPushOutbox) PruneApplied(_ context.Context, before time.Time, limit int) (int64, error) {
	// A pending 0044 finalization may retry notification handoff after any finite
	// interval.  Keep compact applied push tombstones for the same lifetime so that
	// retry cannot recreate and resend an already delivered push.
	return 0, nil
}

func (m *memTerminalPushOutbox) PendingCount(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var count int64
	for _, intent := range m.intents {
		if intent.Status == terminalPushPending || intent.Status == terminalPushProcessing {
			count++
		}
	}
	return count, nil
}

package journey

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

var ErrConflict = errors.New("journey event identity conflict")

var ErrFull = errors.New("journey outbox full")

type queueState struct {
	Sequence        uint64  `json:"sequence"`
	Dropped         uint64  `json:"dropped"`
	NotifiedDropped uint64  `json:"notifiedDropped"`
	Events          []Event `json:"events"`
}

// Outbox acknowledges only after the receiver confirms a durable write. Its file
// contains only validated content-free facts and is private to the daemon user.
type Outbox struct {
	mu                  sync.Mutex
	path                string
	maxEvents, maxBytes int
	state               queueState
	fatal               error
}

func OpenOutbox(path string, maxEvents, maxBytes int) (*Outbox, error) {
	if path == "" || maxEvents < 1 || maxBytes < 1024 {
		return nil, ErrInvalid
	}
	q := &Outbox{path: path, maxEvents: maxEvents, maxBytes: maxBytes, state: queueState{Events: []Event{}}}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err = q.save(q.state); err != nil {
			return nil, err
		}
		return q, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > int64(maxBytes+4096) {
		return nil, ErrInvalid
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(maxBytes+4097)))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes+4096 {
		return nil, fmt.Errorf("journey queue exceeds configured bound")
	}
	if err = json.Unmarshal(data, &q.state); err != nil {
		return nil, fmt.Errorf("journey queue corrupt: %w", err)
	}
	for _, e := range q.state.Events {
		if err = e.Validate(); err != nil {
			return nil, fmt.Errorf("journey queue contains invalid event")
		}
	}
	return q, nil
}
func (q *Outbox) save(next queueState) error {
	if q.fatal != nil {
		return q.fatal
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(q.path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(q.path), ".journey-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer func() { _ = os.Remove(name) }()
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = replaceQueueFile(name, q.path); err != nil {
		return err
	}
	q.state = next
	if err = syncQueueDirectory(filepath.Dir(q.path)); err != nil {
		q.fatal = fmt.Errorf("queue commit uncertain: %w", err)
		return q.fatal
	}
	return nil
}
func (q *Outbox) Append(e Event) error {
	if err := e.Validate(); err != nil {
		return err
	}
	// Defensive copy also ensures the caller cannot race the queue through Scan slices.
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &e); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, pending := range q.state.Events {
		if pending.ID == e.ID {
			e.Sequence, e.Dropped = pending.Sequence, pending.Dropped
			existing, _ := json.Marshal(pending)
			incoming, _ := json.Marshal(e)
			if !bytes.Equal(existing, incoming) {
				return ErrConflict
			}
			return nil
		}
	}
	next := q.state
	next.Sequence++
	e.Sequence = next.Sequence
	e.Dropped = next.Dropped
	next.Events = append(append([]Event(nil), next.Events...), e)
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(next.Events) > q.maxEvents || len(encoded) > q.maxBytes {
		next.Events = q.state.Events
		next.Dropped++
		if err = q.save(next); err != nil {
			return err
		}
		return ErrFull
	}
	return q.save(next)
}
func (q *Outbox) Batch(limit int) ([]Event, uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if limit < 0 {
		limit = 0
	}
	if limit > len(q.state.Events) {
		limit = len(q.state.Events)
	}
	data, _ := json.Marshal(q.state.Events[:limit])
	var events []Event
	_ = json.Unmarshal(data, &events)
	return events, q.state.Dropped
}
func (q *Outbox) Acknowledge(ids []string) error { return q.Settle(ids, nil) }

// Settle records terminal rejections as losses, never as successful delivery.
func (q *Outbox) Settle(ids, rejected []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	accepted := map[string]bool{}
	for _, id := range ids {
		accepted[id] = true
	}
	lost := map[string]bool{}
	for _, id := range rejected {
		lost[id] = true
	}
	next := q.state
	next.Events = make([]Event, 0, len(q.state.Events))
	for _, e := range q.state.Events {
		if lost[e.ID] && !accepted[e.ID] {
			next.Dropped++
		}
		if !accepted[e.ID] && !lost[e.ID] {
			next.Events = append(next.Events, e)
		}
	}
	return q.save(next)
}

// EnsureDeliveryGap retains a stable notification even when no new business event
// follows an overflow/rejection. A full queue postpones this derived notification.
func (q *Outbox) EnsureDeliveryGap(e Event) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.state.Dropped <= q.state.NotifiedDropped || len(q.state.Events) >= q.maxEvents {
		return nil
	}
	e.Kind, e.Reason, e.Status = "delivery_gap", "unavailable", "unknown"
	if err := e.Validate(); err != nil {
		return err
	}
	next := q.state
	next.Sequence++
	e.Sequence = next.Sequence
	e.Dropped = next.Dropped
	next.NotifiedDropped = next.Dropped
	next.Events = append(append([]Event(nil), next.Events...), e)
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(raw) > q.maxBytes {
		return nil
	}
	return q.save(next)
}

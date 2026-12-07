package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type modelBreaker struct {
	wire.ModelStopBreaker
	Hits []time.Time
}
type modelSignal struct {
	At     string `json:"at"`
	Signal string `json:"signal"`
}
type modelStopRecord struct {
	wire.ModelStopView
	NativeTurn         string        `json:"nativeTurn,omitempty"`
	Excerpt            string        `json:"excerpt,omitempty"`
	Recent             []modelSignal `json:"recent,omitempty"`
	QueueHeld          string        `json:"queueHeld,omitempty"`
	Owner              string        `json:"-"`
	SessionID          string        `json:"-"`
	MachineID          string        `json:"-"`
	Generation         string        `json:"-"`
	Model              string        `json:"-"`
	DeliveryID         string        `json:"-"`
	ContinueGeneration string        `json:"-"`
	// InputAt is snapshotted at the error boundary, never inferred from an ACK.
	InputAt time.Time `json:"-"`
}

// The stored envelope includes private scheduling fields without exposing them in MCP.
type modelStopEnvelope struct {
	View               modelStopRecord `json:"view"`
	MachineID          string          `json:"machineId"`
	Generation         string          `json:"generation"`
	Model              string          `json:"model"`
	DeliveryID         string          `json:"deliveryId"`
	ContinueGeneration string          `json:"continueGeneration"`
	InputAt            time.Time       `json:"inputAt"`
}

func encodeModelStop(r modelStopRecord) ([]byte, error) {
	return json.Marshal(modelStopEnvelope{r, r.MachineID, r.Generation, r.Model, r.DeliveryID, r.ContinueGeneration, r.InputAt})
}
func decodeModelStop(raw []byte, owner, sid string) (modelStopRecord, error) {
	var e modelStopEnvelope
	err := json.Unmarshal(raw, &e)
	r := e.View
	r.Owner, r.SessionID, r.MachineID, r.Generation, r.Model, r.DeliveryID, r.InputAt = owner, sid, e.MachineID, e.Generation, e.Model, e.DeliveryID, e.InputAt
	r.ContinueGeneration = e.ContinueGeneration
	return r, err
}

type modelBreakerEnvelope struct {
	Until *time.Time  `json:"until,omitempty"`
	Hits  []time.Time `json:"hits"`
}

// modelStopStore is the single writer of CAP facts. In-memory maps implement only
// the test/non-DB repository, never a second database cache. Scheduler holds due
// identities separately, so an empty timer does not query or open transactions.
type modelStopStore struct {
	db           *sql.DB
	mu           sync.Mutex
	records      map[string][]byte
	observations map[string][]byte
	breakers     map[string][]byte
}

func newModelStopStore(db *sql.DB) *modelStopStore {
	return &modelStopStore{db: db, records: map[string][]byte{}, observations: map[string][]byte{}, breakers: map[string][]byte{}}
}
func (s *modelStopStore) get(ctx context.Context, owner, sid string) (modelStopRecord, bool, error) {
	var raw []byte
	if s.db == nil {
		s.mu.Lock()
		raw = append([]byte(nil), s.records[deliveryScope(owner, sid)]...)
		s.mu.Unlock()
	} else {
		err := s.db.QueryRowContext(ctx, `SELECT body FROM session_model_stops WHERE owner=? AND session_id=?`, owner, sid).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return modelStopRecord{}, false, nil
		}
		if err != nil {
			return modelStopRecord{}, false, err
		}
	}
	if len(raw) == 0 {
		return modelStopRecord{}, false, nil
	}
	r, err := decodeModelStop(raw, owner, sid)
	return r, true, err
}
func (s *modelStopStore) observation(ctx context.Context, owner, sid, key string) (modelStopRecord, bool, error) {
	var raw []byte
	if s.db == nil {
		s.mu.Lock()
		raw = append([]byte(nil), s.observations[deliveryKey(owner, sid, key)]...)
		s.mu.Unlock()
	} else {
		err := s.db.QueryRowContext(ctx, `SELECT body FROM model_stop_observations WHERE owner=? AND session_id=? AND event_key=?`, owner, sid, key).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return modelStopRecord{}, false, nil
		}
		if err != nil {
			return modelStopRecord{}, false, err
		}
	}
	if len(raw) == 0 {
		return modelStopRecord{}, false, nil
	}
	r, err := decodeModelStop(raw, owner, sid)
	return r, true, err
}
func (s *modelStopStore) breaker(ctx context.Context, owner, machine, vendor string, now time.Time) (modelBreaker, error) {
	var raw []byte
	if s.db == nil {
		s.mu.Lock()
		raw = append([]byte(nil), s.breakers[deliveryKey(owner, machine, vendor)]...)
		s.mu.Unlock()
	} else {
		err := s.db.QueryRowContext(ctx, `SELECT body FROM model_stop_breakers WHERE owner=? AND machine_id=? AND vendor=?`, owner, machine, vendor).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return modelBreaker{}, err
		}
	}
	var e modelBreakerEnvelope
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &e); err != nil {
			return modelBreaker{}, err
		}
	}
	b := modelBreaker{ModelStopBreaker: wire.ModelStopBreaker{Until: e.Until}, Hits: e.Hits}
	if b.Until != nil {
		if now.Before(*b.Until) {
			b.Open = true
		} else {
			b.Until = nil
			b.Hits = nil
		}
	}
	return b, nil
}
func (s *modelStopStore) save(ctx context.Context, r modelStopRecord) error {
	raw, err := encodeModelStop(r)
	if err != nil {
		return err
	}
	if s.db == nil {
		s.mu.Lock()
		s.records[deliveryScope(r.Owner, r.SessionID)] = raw
		s.mu.Unlock()
		return nil
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO session_model_stops (owner,session_id,state,body) VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE state=VALUES(state),body=VALUES(body)`, r.Owner, r.SessionID, r.AutoContinue.State, raw)
	return err
}

// commitObservation persists dedupe, the stop chain, and the shared breaker in one
// transaction. A retry reads the immutable observation and cannot count twice.
func (s *modelStopStore) commitObservation(ctx context.Context, key string, r modelStopRecord, b modelBreaker) error {
	raw, err := encodeModelStop(r)
	if err != nil {
		return err
	}
	br, err := json.Marshal(modelBreakerEnvelope{b.Until, b.Hits})
	if err != nil {
		return err
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := deliveryKey(r.Owner, r.SessionID, key)
		if _, ok := s.observations[k]; ok {
			return errors.New("model_stop_duplicate")
		}
		s.observations[k] = raw
		s.records[deliveryScope(r.Owner, r.SessionID)] = raw
		s.breakers[deliveryKey(r.Owner, r.MachineID, r.Vendor)] = br
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `INSERT INTO model_stop_observations (owner,session_id,event_key,body) VALUES (?,?,?,?)`, r.Owner, r.SessionID, key, raw); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_model_stops (owner,session_id,state,body) VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE state=VALUES(state),body=VALUES(body)`, r.Owner, r.SessionID, r.AutoContinue.State, raw); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO model_stop_breakers (owner,machine_id,vendor,body) VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE body=VALUES(body)`, r.Owner, r.MachineID, r.Vendor, br); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *modelStopStore) active(ctx context.Context) ([]modelStopRecord, error) {
	out := []modelStopRecord{}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for k, raw := range s.records {
			_ = k
			var e modelStopEnvelope
			if err := json.Unmarshal(raw, &e); err != nil {
				return nil, err
			}
			if e.View.AutoContinue.State == "scheduled" || e.View.AutoContinue.State == "continuing" { // identities come from the map key
				parts := strings.SplitN(k, "\x00", 2)
				r, err := decodeModelStop(raw, parts[0], parts[1])
				if err != nil {
					return nil, err
				}
				out = append(out, r)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT owner,session_id,body FROM session_model_stops WHERE state IN ('scheduled','continuing')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, sid string
		var raw []byte
		if err = rows.Scan(&owner, &sid, &raw); err != nil {
			return nil, err
		}
		r, e := decodeModelStop(raw, owner, sid)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *modelStopStore) drop(ctx context.Context, owner, sid string) error {
	if s.db == nil {
		s.mu.Lock()
		delete(s.records, deliveryScope(owner, sid))
		s.mu.Unlock()
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM session_model_stops WHERE owner=? AND session_id=?`, owner, sid)
	return err
}

func (s *modelStopStore) stopped(ctx context.Context) ([]modelStopRecord, error) {
	var stopped []modelStopRecord
	collect := func(raw []byte, owner, sid string) error {
		r, err := decodeModelStop(raw, owner, sid)
		if err == nil && r.Class != "" {
			stopped = append(stopped, r)
		}
		return err
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for key, raw := range s.records {
			owner, sid, _ := strings.Cut(key, "\x00")
			if err := collect(raw, owner, sid); err != nil {
				return nil, err
			}
		}
		return stopped, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT owner,session_id,body FROM session_model_stops`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, sid string
		var raw []byte
		if err := rows.Scan(&owner, &sid, &raw); err != nil {
			return nil, err
		}
		if err := collect(raw, owner, sid); err != nil {
			return nil, err
		}
	}
	return stopped, rows.Err()
}

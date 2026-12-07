package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/journey"
)

type JourneyPerson struct {
	UserID          string              `json:"userId"`
	FirstUsedAt     time.Time           `json:"firstUsedAt"`
	LastActiveAt    time.Time           `json:"lastActiveAt"`
	Attribution     journey.Attribution `json:"attribution"`
	FirstUseQuality string              `json:"firstUseQuality"`
}
type JourneyQuery = ext.JourneyQuery
type JourneyPage struct {
	Events            []journey.Event `json:"events"`
	HasMore           bool            `json:"hasMore"`
	CoverageStartedAt time.Time       `json:"coverageStartedAt"`
}
type JourneyRepository struct {
	vocabulary journey.Vocabulary
	db         *sql.DB
	journey.Codec
	mu       sync.Mutex
	events   map[string]journey.Event
	hashes   map[string]string
	deleted  map[string]bool
	people   map[string]JourneyPerson
	coverage time.Time
}

func newJourneyRepository(db *sql.DB, box *SecretBox) *JourneyRepository {
	return &JourneyRepository{db: db, Codec: journey.NewCodec(box), events: map[string]journey.Event{}, hashes: map[string]string{}, deleted: map[string]bool{}, people: map[string]JourneyPerson{}, coverage: time.Now().UTC()}
}
func (r *JourneyRepository) lockAccount(ctx context.Context, tx *sql.Tx, userID string, now time.Time) error {
	if userID == "" {
		return nil
	}
	key := journey.Hash([]byte(userID))
	if _, err := tx.ExecContext(ctx, `INSERT INTO journey_account_fences(user_hash,deleted,updated_at) VALUES(?,FALSE,?) ON DUPLICATE KEY UPDATE user_hash=user_hash`, key, now); err != nil {
		return err
	}
	var deleted bool
	if err := tx.QueryRowContext(ctx, `SELECT deleted FROM journey_account_fences WHERE user_hash=? FOR UPDATE`, key).Scan(&deleted); err != nil {
		return err
	}
	if deleted {
		return journey.ErrAccountDeleted
	}
	return nil
}

// Record confirms durable storage before callers ACK. It never depends on a
// current machines row; authentication/ownership is checked by the caller.
func (r *JourneyRepository) Record(ctx context.Context, e journey.Event) error {
	if err := e.ValidateWith(r.vocabulary); err != nil {
		return err
	}
	e.ScanSummary = nil
	if e.Scan != nil {
		e.ScanSummary = &journey.ScanSummary{Targets: len(e.Scan.Checks)}
		for _, check := range e.Scan.Checks {
			if check.Found {
				e.ScanSummary.Found++
			}
			if check.VersionStatus == "ok" {
				e.ScanSummary.VersionOK++
			}
		}
	}
	e.ReceivedAt = time.Time{}
	e.ClockSkew = false
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(raw) > 32768 {
		return journey.ErrInvalid
	}
	hash := journey.Hash(raw)
	e.ReceivedAt = time.Now().UTC().Truncate(time.Microsecond)
	e.ClockSkew = e.OccurredAt.After(e.ReceivedAt.Add(2 * time.Minute))
	if e.OccurredAt.Before(e.ReceivedAt.Add(-journey.EventRetention)) {
		return journey.ErrInvalid
	}
	at := e.OccurredAt
	if e.ClockSkew {
		at = e.ReceivedAt
	}
	attribution := journey.Attribution{Source: "unknown"}
	if e.Attribution != nil {
		attribution = *e.Attribution
	}
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.deleted[journey.Hash([]byte(e.UserID))] && e.UserID != "" {
			return journey.ErrAccountDeleted
		}
		if previous, ok := r.hashes[e.ID]; ok {
			if previous != hash {
				return journey.ErrConflict
			}
			return nil
		}
		// Prevent a caller from mutating retained facts through a pointer/slice.
		copyBytes, _ := json.Marshal(e)
		var snapshot journey.Event
		_ = json.Unmarshal(copyBytes, &snapshot)
		r.events[e.ID] = snapshot
		r.hashes[e.ID] = hash
		if e.Kind == "product_use" && e.UserID != "" {
			person, ok := r.people[e.UserID]
			if !ok || at.Before(person.FirstUsedAt) {
				person = JourneyPerson{UserID: e.UserID, FirstUsedAt: at, Attribution: attribution, FirstUseQuality: "observed"}
			}
			if at.After(person.LastActiveAt) {
				person.LastActiveAt = at
			}
			r.people[e.UserID] = person
		} else if e.Kind == "active" || e.Kind == "interaction" {
			person, ok := r.people[e.UserID]
			if ok && at.After(person.LastActiveAt) {
				person.LastActiveAt = at
				r.people[e.UserID] = person
			}
		}
		return nil
	}
	payload, err := r.Seal(e)
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = r.lockAccount(ctx, tx, e.UserID, e.ReceivedAt); err != nil {
		return err
	}
	var scanExpires any
	if e.Scan != nil {
		scanExpires = e.ReceivedAt.Add(journey.DiagnosticRetention)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO journey_events(id,user_id,visit_id,machine_id,session_id,kind,occurred_at,received_at,payload,payload_hash,diagnostic_expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE id=id`, e.ID, e.UserID, e.VisitID, e.MachineID, e.SessionID, e.Kind, e.OccurredAt, e.ReceivedAt, payload, hash, scanExpires)
	if err != nil {
		return err
	}
	var previous string
	if err = tx.QueryRowContext(ctx, `SELECT payload_hash FROM journey_events WHERE id=?`, e.ID).Scan(&previous); err != nil {
		return err
	}
	if previous != hash {
		return journey.ErrConflict
	}
	if e.Kind == "product_use" && e.UserID != "" {
		source, sealErr := r.Seal(attribution)
		if sealErr != nil {
			return sealErr
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO journey_people(user_id,first_used_at,last_active_at,first_source,first_use_quality) VALUES(?,?,?,?,'observed') ON DUPLICATE KEY UPDATE first_source=IF(VALUES(first_used_at)<first_used_at,VALUES(first_source),first_source),first_used_at=LEAST(first_used_at,VALUES(first_used_at)),last_active_at=GREATEST(last_active_at,VALUES(last_active_at))`, e.UserID, at, at, source)
	} else if e.Kind == "active" || e.Kind == "interaction" {
		_, err = tx.ExecContext(ctx, `UPDATE journey_people SET last_active_at=GREATEST(last_active_at,?) WHERE user_id=?`, at, e.UserID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (r *JourneyRepository) Query(ctx context.Context, q JourneyQuery) (JourneyPage, error) {
	out := JourneyPage{Events: []journey.Event{}, CoverageStartedAt: r.coverage}
	if q.Limit < 1 || q.Limit > 1000 || !q.To.After(q.From) || q.To.Sub(q.From) > 91*24*time.Hour {
		return out, journey.ErrInvalid
	}
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, e := range r.events {
			if !e.ReceivedAt.Before(q.From) && e.ReceivedAt.Before(q.To) && (q.UserID == "" || q.UserID == e.UserID) && (q.AfterTime.IsZero() || e.ReceivedAt.After(q.AfterTime) || (e.ReceivedAt.Equal(q.AfterTime) && e.ID > q.AfterID)) {
				out.Events = append(out.Events, e)
			}
		}
		sort.Slice(out.Events, func(i, j int) bool {
			a, b := out.Events[i], out.Events[j]
			if a.ReceivedAt.Equal(b.ReceivedAt) {
				return a.ID < b.ID
			}
			return a.ReceivedAt.Before(b.ReceivedAt)
		})
	} else {
		if err := r.db.QueryRowContext(ctx, `SELECT value_at FROM journey_metadata WHERE name='coverage_started_at'`).Scan(&out.CoverageStartedAt); err != nil {
			return out, err
		}
		query := `SELECT payload FROM journey_events WHERE received_at>=? AND received_at<?`
		args := []any{q.From, q.To}
		if q.UserID != "" {
			query += ` AND user_id=?`
			args = append(args, q.UserID)
		}
		if !q.AfterTime.IsZero() {
			query += ` AND (received_at>? OR (received_at=? AND id>?))`
			args = append(args, q.AfterTime, q.AfterTime, q.AfterID)
		}
		query += ` ORDER BY received_at,id LIMIT ?`
		args = append(args, q.Limit+1)
		rows, err := r.db.QueryContext(ctx, query, args...)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var payload []byte
			if err = rows.Scan(&payload); err != nil {
				return out, err
			}
			var e journey.Event
			if err = r.Open(payload, &e); err != nil {
				return out, fmt.Errorf("decode journey event: %w", err)
			}
			out.Events = append(out.Events, e)
		}
		if err = rows.Err(); err != nil {
			return out, err
		}
	}
	if len(out.Events) > q.Limit {
		out.HasMore = true
		out.Events = out.Events[:q.Limit]
	}
	// Details expire independently of aggregate facts; no raw scan survives its retention window.
	cutoff := time.Now().UTC().Add(-journey.DiagnosticRetention)
	for i := range out.Events {
		if out.Events[i].ReceivedAt.Before(cutoff) {
			out.Events[i].Scan = nil
		}
	}
	return out, nil
}

type JourneyPeoplePage struct {
	People            []JourneyPerson `json:"people"`
	HasMore           bool            `json:"hasMore"`
	NextCursor        string          `json:"nextCursor"`
	CoverageStartedAt time.Time       `json:"coverageStartedAt"`
}

func (r *JourneyRepository) People(ctx context.Context, from, to time.Time, after string, limit int) (JourneyPeoplePage, error) {
	out := JourneyPeoplePage{People: []JourneyPerson{}, CoverageStartedAt: r.coverage}
	if !to.After(from) || to.Sub(from) > 91*24*time.Hour || limit < 1 || limit > 1000 {
		return out, journey.ErrInvalid
	}
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, p := range r.people {
			if !p.FirstUsedAt.Before(from) && p.FirstUsedAt.Before(to) && p.UserID > after {
				out.People = append(out.People, p)
			}
		}
		sort.Slice(out.People, func(i, j int) bool { return out.People[i].UserID < out.People[j].UserID })
	} else {
		if err := r.db.QueryRowContext(ctx, `SELECT value_at FROM journey_metadata WHERE name='coverage_started_at'`).Scan(&out.CoverageStartedAt); err != nil {
			return out, err
		}
		rows, err := r.db.QueryContext(ctx, `SELECT user_id,first_used_at,last_active_at,first_source,first_use_quality FROM journey_people WHERE first_used_at>=? AND first_used_at<? AND user_id>? ORDER BY user_id LIMIT ?`, from, to, after, limit+1)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var p JourneyPerson
			var raw []byte
			if err = rows.Scan(&p.UserID, &p.FirstUsedAt, &p.LastActiveAt, &raw, &p.FirstUseQuality); err != nil {
				return out, err
			}
			if err = r.Open(raw, &p.Attribution); err != nil {
				return out, err
			}
			out.People = append(out.People, p)
		}
		if err = rows.Err(); err != nil {
			return out, err
		}
	}
	if len(out.People) > limit {
		out.People = out.People[:limit]
		out.HasMore = true
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(out.People[len(out.People)-1].UserID))
	}
	return out, nil
}

// JourneyAccountTx is valid only inside WithAccount. SQL is nil while the
// in-memory repository is locked. The same scope protects core and visit writes.
type JourneyAccountTx struct {
	SQL  *sql.Tx
	ctx  context.Context
	repo *JourneyRepository
	user string
}

func (a *JourneyAccountTx) Transaction() *sql.Tx { return a.SQL }

func (r *JourneyRepository) WithAccount(ctx context.Context, user string, deleting bool, fn func(journey.AccountTx) error) error {
	if !journey.ValidID(user) {
		return journey.ErrInvalid
	}
	a := &JourneyAccountTx{ctx: ctx, repo: r, user: user}
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		key := journey.Hash([]byte(user))
		if !deleting && r.deleted[key] {
			return journey.ErrAccountDeleted
		}
		if err := fn(a); err != nil {
			return err
		}
		if deleting {
			r.deleted[key] = true
		}
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	a.SQL = tx
	if deleting {
		_, err = tx.ExecContext(ctx, `INSERT INTO journey_account_fences(user_hash,deleted,updated_at) VALUES(?,TRUE,?) ON DUPLICATE KEY UPDATE deleted=TRUE,updated_at=VALUES(updated_at)`, journey.Hash([]byte(user)), time.Now().UTC())
	} else {
		err = r.lockAccount(ctx, tx, user, time.Now().UTC())
	}
	if err != nil {
		return err
	}
	if err = fn(a); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *JourneyAccountTx) RequirePerson() error {
	if a.SQL == nil {
		if _, ok := a.repo.people[a.user]; !ok {
			return journey.ErrInvalid
		}
		return nil
	}
	var exists bool
	if err := a.SQL.QueryRowContext(a.ctx, `SELECT EXISTS(SELECT 1 FROM journey_people WHERE user_id=?)`, a.user).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return journey.ErrInvalid
	}
	return nil
}

func (a *JourneyAccountTx) Evidence(id string) (journey.Event, error) {
	var event journey.Event
	if a.SQL == nil {
		e, ok := a.repo.events[id]
		if !ok || e.UserID != a.user {
			return event, journey.ErrInvalid
		}
		return e, nil
	}
	var owner string
	var raw []byte
	if err := a.SQL.QueryRowContext(a.ctx, `SELECT user_id,payload FROM journey_events WHERE id=?`, id).Scan(&owner, &raw); err != nil || owner != a.user {
		return event, journey.ErrInvalid
	}
	err := a.repo.Open(raw, &event)
	return event, err
}

func (a *JourneyAccountTx) DeleteVisitEvents(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if a.SQL == nil {
		visits := make(map[string]bool, len(ids))
		for _, id := range ids {
			visits[id] = true
		}
		for id, e := range a.repo.events {
			if visits[e.VisitID] {
				delete(a.repo.events, id)
				delete(a.repo.hashes, id)
			}
		}
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	_, err := a.SQL.ExecContext(a.ctx, `DELETE FROM journey_events WHERE visit_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", args...)
	return err
}
func (a *JourneyAccountTx) DeleteAccount() error {
	if a.SQL == nil {
		delete(a.repo.people, a.user)
		for id, e := range a.repo.events {
			if e.UserID == a.user {
				delete(a.repo.events, id)
				delete(a.repo.hashes, id)
			}
		}
		return nil
	}
	if _, err := a.SQL.ExecContext(a.ctx, `DELETE FROM journey_events WHERE user_id=?`, a.user); err != nil {
		return err
	}
	_, err := a.SQL.ExecContext(a.ctx, `DELETE FROM journey_people WHERE user_id=?`, a.user)
	return err
}

package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

type appRun = ext.AppRun

type appRunKey = ext.AppRunKey

type appRunRecoveryRow struct {
	Key           appRunKey
	Kind, State   string
	CreatedAt     time.Time
	CallbackAckAt *time.Time
	HasCredential bool
}

type appRunStore struct {
	readDetails func(context.Context, string, string) ([]appRun, bool, error)
	locks       keyedLock
	byID        *cache.Entity[appRunKey, appRun]
	recovery    *cache.Entity[string, []appRunRecoveryRow]
	mu          sync.Mutex
	db          *sql.DB
	memory      map[string]map[string]appRun
	entity      *cache.Entity[string, []appRun]
}

func (s *appRunStore) Lock(ctx context.Context, id string) (func(), error) {
	return s.locks.LockCtx(ctx, id)
}

func newAppRunStore(db *sql.DB, registry *cache.Registry) *appRunStore {
	s := &appRunStore{db: db, memory: map[string]map[string]appRun{}}
	s.entity = cache.NewEntity(registry, cache.EntitySpec[string, []appRun]{Name: "creator-app-runs", Table: "app_runs", Owner: func(owner string) string { return owner }, MaxEntries: 4096, TTL: 30 * time.Second, NegativeTTL: time.Second, Load: func(ctx context.Context, owner string) ([]appRun, bool, error) {
		return s.readDetails(ctx, owner, "")
	}})

	s.byID = cache.NewEntity(registry, cache.EntitySpec[appRunKey, appRun]{Name: "creator-app-run", Table: "app_runs", Owner: func(k appRunKey) string { return k.Owner }, MaxEntries: 8192, TTL: 30 * time.Second, NegativeTTL: time.Second, Load: func(ctx context.Context, k appRunKey) (appRun, bool, error) {
		rows, _, e := s.readDetails(ctx, k.Owner, k.ID)
		if e != nil || len(rows) == 0 {
			return appRun{}, false, e
		}
		return rows[0], true, nil
	}})
	s.recovery = cache.NewEntity(registry, cache.EntitySpec[string, []appRunRecoveryRow]{Name: "creator-app-run-recovery", Table: "app_runs", Owner: func(string) string { return "" }, MaxEntries: 1, TTL: 30 * time.Second, NegativeTTL: time.Second, NoStore: true, Load: s.loadRecovery})
	return s
}

func (store *appRunStore) ConfigureDetails(read func(context.Context, *sql.DB, string, string) ([]ext.AppRun, bool, error)) {
	store.readDetails = func(ctx context.Context, owner, id string) ([]appRun, bool, error) {
		if store.db != nil {
			return read(ctx, store.db, owner, id)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		out := []appRun{}
		for _, run := range store.memory[owner] {
			if id == "" || run.RunID == id {
				out = append(out, run.Clone())
			}
		}
		return out, true, nil
	}
}

func (s *appRunStore) loadRecovery(ctx context.Context, _ string) ([]appRunRecoveryRow, bool, error) {
	if s.db == nil {
		return nil, true, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,owner,kind,state,created_at,callback_ack_at,
		COALESCE(OCTET_LENGTH(callback_enc),0)>0 FROM app_runs WHERE state='running' OR callback_enc IS NOT NULL`)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var runs []appRunRecoveryRow
	for rows.Next() {
		var run appRunRecoveryRow
		if err := rows.Scan(&run.Key.ID, &run.Key.Owner, &run.Kind, &run.State, &run.CreatedAt, &run.CallbackAckAt, &run.HasCredential); err != nil {
			return nil, false, err
		}
		runs = append(runs, run)
	}
	return runs, true, rows.Err()
}

func (s *appRunStore) write(ctx context.Context, key appRunKey, change func(context.Context) error) error {
	return s.byID.Write(ctx, key, func(ctx context.Context) error {
		return s.entity.Write(ctx, key.Owner, change)
	})
}

// Startup recovery only runs for persistent stores. The state predicate and revision
// increment also protect against a competing writer using another store instance.
func (s *appRunStore) failRunning(ctx context.Context, key appRunKey, code string) (bool, error) {
	var changed int64
	err := s.write(ctx, key, func(ctx context.Context) error {
		res, err := s.db.ExecContext(ctx, `UPDATE app_runs SET state='failed',step=phase,end_code=?,finished_at=?,
			callback_body=JSON_OBJECT('event','run.state','state','failed','step',phase,'endCode',?),revision=revision+1
			WHERE owner=? AND id=? AND state='running'`, code, time.Now().UTC(), code, key.Owner, key.ID)
		if err != nil {
			return err
		}
		changed, err = res.RowsAffected()
		return err
	})
	return changed == 1, err
}

func (s *appRunStore) clearAcknowledgedCredential(ctx context.Context, key appRunKey, cutoff time.Time) error {
	return s.write(ctx, key, func(ctx context.Context) error {
		if s.db == nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			run := s.memory[key.Owner][key.ID]
			if run.CallbackAckAt != nil && !run.CallbackAckAt.After(cutoff) && len(run.CallbackEnc) > 0 {
				run.CallbackEnc = nil
				run.Revision++
				s.memory[key.Owner][key.ID] = run
			}
			return nil
		}
		_, err := s.db.ExecContext(ctx, `UPDATE app_runs SET callback_enc=NULL,revision=revision+1
			WHERE owner=? AND id=? AND callback_ack_at<=? AND OCTET_LENGTH(callback_enc)>0`, key.Owner, key.ID, cutoff)
		return err
	})
}

func (s *appRunStore) List(ctx context.Context, owner string) ([]ext.AppRun, error) {
	v, _, e := s.entity.Get(ctx, owner)
	return v, e
}
func (s *appRunStore) Get(ctx context.Context, owner, id string) (ext.AppRun, error) {
	v, found, e := s.byID.Get(ctx, ext.AppRunKey{Owner: owner, ID: id})
	if e != nil {
		return ext.AppRun{}, e
	}
	if !found {
		return ext.AppRun{}, sql.ErrNoRows
	}
	return v.Clone(), nil
}

func (s *appRunStore) Recent(ctx context.Context, owner, machine string) (int, error) {
	rows, e := s.List(ctx, owner)
	n := 0
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
	for _, v := range rows {
		if v.MachineID == machine && v.State == "done" && !v.CreatedAt.Before(cutoff) {
			n++
		}
	}
	return n, e
}

func (s *appRunStore) Put(ctx context.Context, v ext.AppRun, expected uint64) error {
	return s.write(ctx, ext.AppRunKey{Owner: v.Owner, ID: v.RunID}, func(ctx context.Context) error {
		if s.db == nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.memory[v.Owner] == nil {
				s.memory[v.Owner] = map[string]ext.AppRun{}
			}
			if s.memory[v.Owner][v.RunID].Revision != expected {
				return errors.New("app_run_conflict")
			}
			v.Revision = expected + 1
			s.memory[v.Owner][v.RunID] = v.Clone()
			return nil
		}
		steps, err := json.Marshal(v.Steps)
		if err != nil {
			return err
		}
		var res sql.Result
		if expected == 0 {
			imageKeys, _ := json.Marshal(append([]string{}, v.ImageKeys...))
			_, err = s.db.ExecContext(ctx, `INSERT INTO app_runs(id,owner,work_id,quote_id,request_hash,machine_id,machine_name,kind,agent,agent_version,state,step,end_code,phase,phase_at,steps,machine_away_since,created_at,finished_at,images,revision,callback_enc,callback_ack_at,ticket_expires_at,site_taken,away_count,callback_body,image_keys) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?,?,?,?,?,?)`, v.RunID, v.Owner, v.WorkID, v.QuoteID, v.RequestHash, v.MachineID, v.MachineName, v.Kind, v.Agent, v.AgentVersion, v.State, v.Step, v.EndCode, v.Phase, v.PhaseAt, steps, v.AwaySince, v.CreatedAt, v.FinishedAt, v.Images, v.CallbackEnc, v.CallbackAckAt, v.TicketExpiresAt, v.SiteTaken, v.AwayCount, v.CallbackBody, imageKeys)
			return err
		}
		res, err = s.db.ExecContext(ctx, `UPDATE app_runs SET state=?,step=?,end_code=?,phase=?,phase_at=?,steps=?,machine_away_since=?,finished_at=?,images=?,callback_enc=?,callback_ack_at=?,site_taken=?,away_count=?,callback_body=?,agent_version=?,revision=revision+1 WHERE owner=? AND id=? AND revision=?`, v.State, v.Step, v.EndCode, v.Phase, v.PhaseAt, steps, v.AwaySince, v.FinishedAt, v.Images, v.CallbackEnc, v.CallbackAckAt, v.SiteTaken, v.AwayCount, v.CallbackBody, v.AgentVersion, v.Owner, v.RunID, expected)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("app_run_conflict")
		}
		return nil
	})
}

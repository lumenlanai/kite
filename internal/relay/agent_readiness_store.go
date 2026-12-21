package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

func init() {
	dbpolicy.Register(dbpolicy.Table{Name: "agent_readiness", Class: dbpolicy.Direct, Home: "cl", Note: "每台电脑每个入口保留最近一次检查", Retention: "随电脑和账号删除", Reason: dbpolicy.Rare, CrossCut: []dbpolicy.CrossRef{{File: "owner_purge_sql.go", Kind: dbpolicy.CrossPurge, Note: "账号注销时删除电脑的检查结果"}, {File: "model_keys_cli.go", Kind: dbpolicy.CrossMigration, Note: "Read the readiness catalog to map canonical model keys back to native values during the downgrade subcommand."}}})
}

func (s *memoryReadinessStore) Delete(_ context.Context, machine, agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := agentRunOptionsKey(machine, agent)
	delete(s.values, key)
	delete(s.invalid, key)
	return nil
}

func (s *memoryReadinessStore) Invalidate(_ context.Context, machine, agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalid[agentRunOptionsKey(machine, agent)] = true
	return nil
}

type memoryReadinessStore struct {
	mu      sync.RWMutex
	values  map[string][]byte
	invalid map[string]bool
}

func newMemoryReadinessStore() *memoryReadinessStore {
	return &memoryReadinessStore{values: make(map[string][]byte), invalid: make(map[string]bool)}
}

func (s *memoryReadinessStore) Put(_ context.Context, result wire.AgentReadiness) error {
	if result.MachineID == "" || result.Agent == "" || result.CheckID == "" {
		return errors.New("invalid readiness result")
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := agentRunOptionsKey(result.MachineID, result.Agent)
	if prior, ok := s.values[key]; ok {
		var previous wire.AgentReadiness
		if json.Unmarshal(prior, &previous) == nil && previous.CheckedAt > result.CheckedAt {
			return nil
		}
	}
	s.values[key] = raw
	delete(s.invalid, key)
	return nil
}

func (s *memoryReadinessStore) Get(_ context.Context, machine, agent string) (wire.AgentReadiness, bool, error) {
	s.mu.RLock()
	key := agentRunOptionsKey(machine, agent)
	raw, ok := s.values[key]
	ok = ok && !s.invalid[key]
	s.mu.RUnlock()
	if !ok {
		return wire.AgentReadiness{}, false, nil
	}
	var result wire.AgentReadiness
	err := json.Unmarshal(raw, &result)
	return result, err == nil, err
}

type mysqlReadinessStore struct{ db *sql.DB }

func (s mysqlReadinessStore) Delete(ctx context.Context, machine, agent string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agent_readiness WHERE machine_id=? AND agent=?`, machine, agent)
	return err
}

func (s mysqlReadinessStore) Invalidate(ctx context.Context, machine, agent string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agent_readiness SET invalidated=TRUE WHERE machine_id=? AND agent=?`, machine, agent)
	return err
}

func (s mysqlReadinessStore) Put(ctx context.Context, result wire.AgentReadiness) error {
	if result.MachineID == "" || result.Agent == "" || result.CheckID == "" {
		return errors.New("invalid readiness result")
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO agent_readiness (machine_id, agent, checked_at, result_json)
		VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE
		result_json=IF(VALUES(checked_at) >= checked_at, VALUES(result_json), result_json),
		invalidated=IF(VALUES(checked_at) >= checked_at, FALSE, invalidated),
		checked_at=GREATEST(checked_at, VALUES(checked_at))`,
		result.MachineID, result.Agent, result.CheckedAt, string(raw))
	return err
}

func (s mysqlReadinessStore) Get(ctx context.Context, machine, agent string) (wire.AgentReadiness, bool, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT result_json FROM agent_readiness WHERE machine_id=? AND agent=? AND invalidated=FALSE`, machine, agent).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return wire.AgentReadiness{}, false, nil
	}
	if err != nil {
		return wire.AgentReadiness{}, false, err
	}
	var result wire.AgentReadiness
	err = json.Unmarshal(raw, &result)
	return result, err == nil, err
}

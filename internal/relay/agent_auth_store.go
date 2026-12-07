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

// agentCredential 是 ext.AgentCaller 的本地定义类型：字段同一份，JSON 编解码方法留在这里。
type agentCredential ext.AgentCaller

const machineModeExhausted = ext.MachineModeExhausted

// exhaustedMachineScope 是已耗尽凭据的机器列表里唯一的元素：它不是任何真实编号，
// 所以所有「列表非空才算受限」的旧判断自然 fail-close，不需要逐处改写。
const exhaustedMachineScope = "\x00exhausted"

// UnmarshalJSON 是凭据范围的唯一解码入口：零值、未知模式、损坏值和被清空的列表一律读成已耗尽。
func (c *agentCredential) UnmarshalJSON(raw []byte) error {
	type plain agentCredential
	p := plain(*c)
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	scope := decodeCredentialMachines(raw)
	if !scope.Unrestricted() && scope.Exhausted() {
		p.MachineMode = machineModeExhausted
		p.Machines = []string{exhaustedMachineScope}
	}
	*c = agentCredential(p)
	return nil
}

// MarshalJSON 不把内部的哨兵编号写进库或回给网页。
func (c agentCredential) MarshalJSON() ([]byte, error) {
	type plain agentCredential
	p := plain(c)
	if p.MachineMode == machineModeExhausted {
		p.Machines = []string{}
	}
	return json.Marshal(p)
}

type agentDevice = ext.AgentDevice
type agentAuthStore struct {
	listed      *cache.Entity[string, []agentCredential]
	entity      *cache.Entity[ca1CredentialKey, agentCredential]
	used        *cache.Runtime[ca1OwnerID, time.Time]
	mu          sync.Mutex
	db          *sql.DB
	previews    map[string]agentStartPreview
	devices     map[string]agentDevice
	credentials map[string]agentCredential
	now         func() time.Time
}

func newAgentAuthStore(pg *MySQLStore) *agentAuthStore {
	s := &agentAuthStore{previews: map[string]agentStartPreview{}, devices: map[string]agentDevice{}, credentials: map[string]agentCredential{}, now: time.Now}
	if pg != nil {
		s.db = pg.db
	}
	s.bindCA1(cache.NewRegistry(cache.NoopBus(), nil))
	return s
}

func (s *agentAuthStore) createCredentialRawCA1(ctx context.Context, c agentCredential) error {
	if s.db != nil {
		raw, e := json.Marshal(c)
		if e != nil {
			return e
		}
		_, e = s.db.ExecContext(ctx, `INSERT INTO agent_credentials(id,owner,token_hash,payload) VALUES(?,?,?,?)`, c.ID, c.Owner, c.Hash, raw)
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credentials[c.ID] = c
	return nil
}
func (s *agentAuthStore) listCredentialsRawCA1(ctx context.Context, owner string) ([]agentCredential, error) {
	out := []agentCredential{}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, c := range s.credentials {
			if c.Owner == owner {
				out = append(out, c)
			}
		}
		return out, nil
	}
	rows, e := s.db.QueryContext(ctx, `SELECT owner,token_hash,payload,last_used_at FROM agent_credentials WHERE owner=? ORDER BY id`, owner)
	if e != nil {
		return nil, e
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw []byte
		var c agentCredential
		var used sql.NullInt64
		if e = rows.Scan(&c.Owner, &c.Hash, &raw, &used); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(raw, &c); e != nil {
			return nil, e
		}
		if used.Valid {
			at := time.UnixMilli(used.Int64).UTC()
			c.LastUsedAt = &at
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (s *agentAuthStore) changeCredentialRawCA1(ctx context.Context, key, owner string, byHash bool, fn func(*agentCredential) error) (agentCredential, error) {
	var c agentCredential
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		var ok bool
		c, ok = s.credentials[key]
		if byHash {
			ok = false
			for _, v := range s.credentials {
				if v.Hash == key {
					c, ok = v, true
					break
				}
			}
		}
		if !ok || (!byHash && c.Owner != owner) {
			return c, errors.New("not_found")
		}
		if e := fn(&c); e != nil {
			return c, e
		}
		s.credentials[c.ID] = c
		return c, nil
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return c, e
	}
	defer func() { _ = tx.Rollback() }()
	col := "id"
	if byHash {
		col = "token_hash"
	}
	var raw []byte
	var used sql.NullInt64
	e = tx.QueryRowContext(ctx, `SELECT owner,token_hash,payload,last_used_at FROM agent_credentials WHERE `+col+`=? FOR UPDATE`, key).Scan(&c.Owner, &c.Hash, &raw, &used)
	if errors.Is(e, sql.ErrNoRows) {
		return c, errors.New("not_found")
	}
	if e != nil {
		return c, e
	}
	if !byHash && c.Owner != owner {
		return c, errors.New("not_found")
	}
	if e = json.Unmarshal(raw, &c); e != nil {
		return c, e
	}
	if used.Valid {
		at := time.UnixMilli(used.Int64).UTC()
		c.LastUsedAt = &at
	}
	if e = fn(&c); e != nil {
		return c, e
	}
	raw, e = json.Marshal(c)
	if e != nil {
		return c, e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE agent_credentials SET payload=? WHERE id=?`, raw, c.ID); e != nil {
		return c, e
	}
	return c, tx.Commit()
}

func (s *agentAuthStore) createDevice(ctx context.Context, d ext.AgentDevice) error {
	if s.db != nil {
		// Retain expired requests for a day so clients receive expired_token.
		if _, e := s.db.ExecContext(ctx, `DELETE FROM agent_auth_devices WHERE expires_at < ? LIMIT 100`, s.now().Add(-24*time.Hour)); e != nil {
			return e
		}
		raw, e := json.Marshal(d)
		if e != nil {
			return e
		}
		_, e = s.db.ExecContext(ctx, `INSERT INTO agent_auth_devices(device_hash,user_hash,payload,expires_at) VALUES(?,?,?,?)`, d.Hash, d.UserHash, raw, d.ExpiresAt)
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, old := range s.devices {
		if old.ExpiresAt.Before(s.now().Add(-24 * time.Hour)) {
			delete(s.devices, key)
		}
	}
	if len(s.devices) >= 10000 {
		return errors.New("agent_auth_full")
	}
	for _, old := range s.devices {
		if old.UserHash == d.UserHash {
			return errors.New("agent_code_collision")
		}
	}
	s.devices[d.Hash] = d
	return nil
}

// deviceChange serializes claim/decision/poll across relay instances. Business errors
// commit poll timing; infrastructure errors roll back credential mint and consumption together.
func (s *agentAuthStore) deviceChangeRawCA1(ctx context.Context, key string, byUser bool, fn func(*ext.AgentDevice, func(agentCredential) error) (any, error)) (any, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		d, ok := s.devices[key]
		if byUser {
			ok = false
			for _, v := range s.devices {
				if v.UserHash == key {
					d, ok = v, true
					break
				}
			}
		}
		if !ok {
			return nil, errors.New("invalid_grant")
		}
		var pending *agentCredential
		out, e := fn(&d, func(c agentCredential) error { pending = &c; return nil })
		if pending != nil && e == nil {
			s.credentials[pending.ID] = *pending
		}
		s.devices[d.Hash] = d
		return out, e
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer func() { _ = tx.Rollback() }()
	col := "device_hash"
	if byUser {
		col = "user_hash"
	}
	var raw []byte
	e = tx.QueryRowContext(ctx, `SELECT payload FROM agent_auth_devices WHERE `+col+`=? FOR UPDATE`, key).Scan(&raw)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, errors.New("invalid_grant")
	}
	if e != nil {
		return nil, e
	}
	var d ext.AgentDevice
	if e = json.Unmarshal(raw, &d); e != nil {
		return nil, e
	}
	var insertErr error
	out, business := fn(&d, func(c agentCredential) error {
		payload, err := json.Marshal(c)
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO agent_credentials(id,owner,token_hash,payload) VALUES(?,?,?,?)`, c.ID, c.Owner, c.Hash, payload)
		}
		insertErr = err
		return err
	})
	if insertErr != nil {
		return nil, insertErr
	}
	raw, e = json.Marshal(d)
	if e != nil {
		return nil, e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE agent_auth_devices SET payload=? WHERE device_hash=?`, raw, d.Hash); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return out, business
}

func (s *agentAuthStore) deviceChange(ctx context.Context, key string, byUser bool, fn func(*ext.AgentDevice, func(agentCredential) error) (any, error)) (out any, err error) {
	err = s.entity.Write(ctx, ca1CredentialKey{ID: key}, func(ctx context.Context) error { out, err = s.deviceChangeRawCA1(ctx, key, byUser, fn); return err })
	return out, err
}

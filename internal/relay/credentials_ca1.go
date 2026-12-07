package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

type ca1OwnerID = ext.Ca1OwnerID
type ca1CredentialKey ext.Ca1CredentialKey

func cloneCA1Credential(v agentCredential) agentCredential {
	v.Scopes = append([]string(nil), v.Scopes...)
	v.Machines = append([]string(nil), v.Machines...)
	if v.LastUsedAt != nil {
		at := *v.LastUsedAt
		v.LastUsedAt = &at
	}
	return v
}
func (s *agentAuthStore) bindCA1(r *cache.Registry) {
	s.entity = cache.NewEntity(r, cache.EntitySpec[ca1CredentialKey, agentCredential]{Name: "ca1.credentials", Table: "agent_credentials", Owner: func(ca1CredentialKey) string { return "" }, MaxEntries: 4096, NegativeTTL: time.Second, Load: s.loadCredentialCA1, OnInvalidate: func(ca1CredentialKey) { s.entity.InvalidateOwner(""); s.listed.InvalidateOwner("") }})
	s.listed = cache.NewEntity(r, cache.EntitySpec[string, []agentCredential]{Name: "ca1.credentials.list", Table: "agent_credentials", Owner: func(string) string { return "" }, MaxEntries: 1024, NegativeTTL: time.Second, Load: func(ctx context.Context, owner string) ([]agentCredential, bool, error) {
		v, err := s.listCredentialsRawCA1(ctx, owner)
		return v, err == nil, err
	}})

}
func (s *agentAuthStore) loadCredentialCA1(ctx context.Context, k ca1CredentialKey) (c agentCredential, found bool, err error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, found = s.credentials[k.ID]
		if k.Hash {
			found = false
			for _, v := range s.credentials {
				if v.Hash == k.ID {
					c, found = v, true
					break
				}
			}
		}
		if !k.Hash && c.Owner != k.Owner {
			found = false
		}
		return cloneCA1Credential(c), found, nil
	}
	col := "id"
	if k.Hash {
		col = "token_hash"
	}
	var raw []byte
	var used sql.NullInt64
	err = s.db.QueryRowContext(ctx, "SELECT owner,token_hash,payload,last_used_at FROM agent_credentials WHERE "+col+"=?", k.ID).Scan(&c.Owner, &c.Hash, &raw, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	if !k.Hash && c.Owner != k.Owner {
		return agentCredential{}, false, nil
	}
	if err = json.Unmarshal(raw, &c); err != nil {
		return c, false, err
	}
	if used.Valid {
		at := time.UnixMilli(used.Int64).UTC()
		c.LastUsedAt = &at
	}
	return c, true, nil
}
func (s *agentAuthStore) getCredentialCA1(ctx context.Context, k ca1CredentialKey) (agentCredential, error) {
	c, ok, err := s.entity.Get(ctx, k)
	if err == nil && !ok {
		err = errors.New("not_found")
	}
	c = cloneCA1Credential(c)
	if err != nil {
		return c, err
	}
	if s.used != nil {
		if at, ok := s.used.Get(ca1OwnerID{Owner: c.Owner, ID: c.ID}); ok {
			c.LastUsedAt = &at
		}
	}
	return c, err
}
func (s *agentAuthStore) changeCredential(ctx context.Context, key, owner string, byHash bool, fn func(*agentCredential) error) (out agentCredential, err error) {
	k := ca1CredentialKey{key, owner, byHash}
	before, err := s.getCredentialCA1(ctx, k)
	if err != nil {
		return before, err
	}
	out = cloneCA1Credential(before)
	if err = fn(&out); err != nil {
		return out, err
	}
	if reflect.DeepEqual(before, out) {
		return out, nil
	}
	err = s.entity.Write(ctx, k, func(ctx context.Context) error {
		out, err = s.changeCredentialRawCA1(ctx, key, owner, byHash, fn)
		return err
	})
	return out, err
}
func (s *agentAuthStore) authenticateCA1(ctx context.Context, hash string) (agentCredential, error) {
	c, err := s.getCredentialCA1(ctx, ca1CredentialKey{ID: hash, Hash: true})
	if err != nil {
		return c, err
	}
	now := s.now().UTC()
	if c.Revoked || !now.Before(c.ExpiresAt) {
		return c, errors.New("invalid_grant")
	}
	if s.used != nil {
		s.used.Set(ca1OwnerID{Owner: c.Owner, ID: c.ID}, now)
	}
	return c, nil
}
func (s *agentAuthStore) createCredential(ctx context.Context, c agentCredential) error {
	return s.entity.Write(ctx, ca1CredentialKey{c.ID, c.Owner, false}, func(ctx context.Context) error { return s.createCredentialRawCA1(ctx, c) })
}

func (s *agentAuthStore) listCredentials(ctx context.Context, owner string) ([]agentCredential, error) {
	v, _, err := s.listed.Get(ctx, owner)
	out := make([]agentCredential, len(v))
	for i, c := range v {
		out[i] = cloneCA1Credential(c)
		if s.used != nil {
			if at, ok := s.used.Get(ca1OwnerID{Owner: c.Owner, ID: c.ID}); ok {
				out[i].LastUsedAt = &at
			}
		}
	}
	return out, err
}

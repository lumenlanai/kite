package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

const derivedKeyWindow = 10 * time.Minute

type derivedKeyScope struct{ OwnerHash, Caller, Tool, ContentHash string }
type derivedKeyRecord struct {
	Key       string
	CreatedAt time.Time
}
type derivedKeyRegistry struct {
	mu      sync.Mutex
	records map[derivedKeyScope]derivedKeyRecord
	pg      *MySQLStore
	clock   func() time.Time
}

func (r *derivedKeyRegistry) now() time.Time {
	if r.clock != nil {
		return r.clock().UTC().Truncate(time.Millisecond)
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}
func (r *derivedKeyRegistry) resolve(ctx context.Context, owner, caller, tool, hash string) (argcheck.Idempotency, error) {
	if owner == "" || caller == "" {
		return argcheck.Idempotency{}, errors.New("caller_identity_required")
	}
	scope := derivedKeyScope{ownerHash(owner), caller, tool, hash}
	now := r.now()
	fresh := "auto-" + uuid.NewString()
	if r.pg != nil {
		// Each statement autocommits. INSERT IGNORE briefly holds duplicate-row
		// shared locks; keeping those locks into a subsequent FOR UPDATE would
		// deadlock concurrent claimants during lock upgrade. A normal read after
		// the committed insert sees the single winner without upgrading any lock.
		args := []any{scope.OwnerHash, caller, tool, hash}
		if _, err := r.pg.db.ExecContext(ctx, "DELETE FROM mcp_derived_keys WHERE owner_hash=? AND caller=? AND tool=? AND content_hash=? AND created_at<=?", append(args, now.Add(-derivedKeyWindow))...); err != nil {
			return argcheck.Idempotency{}, err
		}
		if _, err := r.pg.db.ExecContext(ctx, "INSERT IGNORE INTO mcp_derived_keys (owner_hash,caller,tool,content_hash,`key`,created_at) VALUES (?,?,?,?,?,?)", append(args, fresh, now)...); err != nil {
			return argcheck.Idempotency{}, err
		}
		var key string
		if err := r.pg.db.QueryRowContext(ctx, "SELECT `key` FROM mcp_derived_keys WHERE owner_hash=? AND caller=? AND tool=? AND content_hash=?", args...).Scan(&key); err != nil {
			return argcheck.Idempotency{}, err
		}
		return argcheck.Idempotency{Key: key, Derived: true}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.records == nil {
		r.records = map[derivedKeyScope]derivedKeyRecord{}
	}
	for scope, record := range r.records {
		if !record.CreatedAt.After(now.Add(-derivedKeyWindow)) {
			delete(r.records, scope)
		}
	}
	if old, ok := r.records[scope]; ok {
		return argcheck.Idempotency{Key: old.Key, Derived: true}, nil
	}
	if len(r.records) >= 10000 {
		return argcheck.Idempotency{}, errors.New("derived_key_registry_full")
	}
	r.records[scope] = derivedKeyRecord{fresh, now}
	return argcheck.Idempotency{Key: fresh, Derived: true}, nil
}
func (r *derivedKeyRegistry) prune(ctx context.Context) error {
	cutoff := r.now().Add(-derivedKeyWindow)
	if r.pg != nil {
		_, err := r.pg.db.ExecContext(ctx, "DELETE FROM mcp_derived_keys WHERE created_at<=? LIMIT 1000", cutoff)
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for scope, record := range r.records {
		if !record.CreatedAt.After(cutoff) {
			delete(r.records, scope)
		}
	}
	return nil
}

func ownerHash(raw string) string { return sessiontools.OwnerHash(raw) }

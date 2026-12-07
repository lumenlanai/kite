package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/sqlx"
)

var ErrReleaseInvalid = errors.New("release: invalid input")

type memoryReleaseProfiles struct {
	mu       sync.Mutex
	profiles map[string]ext.ReleaseProfile
}

func newMemoryReleaseProfiles() *memoryReleaseProfiles {
	return &memoryReleaseProfiles{profiles: make(map[string]ext.ReleaseProfile)}
}

type mysqlReleaseProfiles struct{ pg *MySQLStore }

func (r *mysqlReleaseProfiles) SqlDB() *sql.DB { return r.pg.db }

func (r *memoryReleaseProfiles) DeleteReleaseProfiles(owner string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, profile := range r.profiles {
		if profile.Owner == owner {
			delete(r.profiles, key)
		}
	}
}

func (r *memoryReleaseProfiles) StoreReleaseProfile(_ context.Context, p ext.ReleaseProfile) error {
	if p.Owner == "" || p.Product == "" {
		return ErrReleaseInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.profiles[ext.ReleaseProfileKey(p.Owner, p.Product)] = p
	return nil
}

func (r *memoryReleaseProfiles) LoadReleaseProfile(_ context.Context, owner, product string) (ext.ReleaseProfile, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.profiles[ext.ReleaseProfileKey(owner, product)]
	return p, ok, nil
}

func (r *memoryReleaseProfiles) LoadReleaseProfiles(_ context.Context, owner string) ([]ext.ReleaseProfile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ext.ReleaseProfile
	for _, p := range r.profiles {
		if owner == "" || p.Owner == owner {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Owner != out[j].Owner {
			return out[i].Owner < out[j].Owner
		}
		return out[i].Product < out[j].Product
	})
	return out, nil
}

func (r *mysqlReleaseProfiles) StoreReleaseProfile(ctx context.Context, p ext.ReleaseProfile) error {
	if p.Owner == "" || p.Product == "" {
		return ErrReleaseInvalid
	}
	raw, err := json.Marshal(ext.ReleaseOwnedRecord[ext.ReleaseProfile]{Value: p, Owner: p.Owner})
	if err != nil {
		return err
	}
	_, err = r.pg.db.ExecContext(ctx, `INSERT INTO release_profiles (owner, product, profile_json, updated_at)
		VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE profile_json=VALUES(profile_json), updated_at=VALUES(updated_at)`,
		p.Owner, p.Product, raw, sqlx.CanonicalTime(time.Now()))
	return err
}

func decodeReleaseProfile(raw []byte) (ext.ReleaseProfile, error) {
	var rec ext.ReleaseOwnedRecord[ext.ReleaseProfile]
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ext.ReleaseProfile{}, err
	}
	rec.Value.Owner = rec.Owner
	return rec.Value, nil
}

func (r *mysqlReleaseProfiles) LoadReleaseProfile(ctx context.Context, owner, product string) (ext.ReleaseProfile, bool, error) {
	var raw []byte
	err := r.pg.db.QueryRowContext(ctx, `SELECT profile_json FROM release_profiles WHERE owner=? AND product=?`, owner, product).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ext.ReleaseProfile{}, false, nil
	}
	if err != nil {
		return ext.ReleaseProfile{}, false, err
	}
	p, err := decodeReleaseProfile(raw)
	return p, err == nil, err
}

func (r *mysqlReleaseProfiles) LoadReleaseProfiles(ctx context.Context, owner string) ([]ext.ReleaseProfile, error) {
	query, args := `SELECT profile_json FROM release_profiles ORDER BY owner, product`, []any{}
	if owner != "" {
		query, args = `SELECT profile_json FROM release_profiles WHERE owner=? ORDER BY product`, []any{owner}
	}
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ext.ReleaseProfile
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		p, err := decodeReleaseProfile(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

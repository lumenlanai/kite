package relay

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

type soloAdmin struct {
	actor, hash string
	version     uint64
}

type soloSession struct {
	version uint64
	expires int64
}

// Without MySQL an explicit development instance keeps its state until restart.
type soloStore struct {
	db       *sql.DB
	mu       sync.Mutex
	admin    soloAdmin
	sessions map[string]soloSession
}

func newSoloStore(ctx context.Context, db *sql.DB) (*soloStore, error) {
	actor := "solo_" + ids.RandomHex(16)
	s := &soloStore{db: db, admin: soloAdmin{actor: actor}, sessions: make(map[string]soloSession)}
	if db != nil {
		_, err := db.ExecContext(ctx, "INSERT INTO solo_admin(singleton,actor) VALUES(1,?) ON DUPLICATE KEY UPDATE singleton=1", actor)
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *soloStore) read(ctx context.Context) (soloAdmin, error) {
	if s.db != nil {
		var a soloAdmin
		err := s.db.QueryRowContext(ctx, "SELECT actor,password_hash,credential_version FROM solo_admin WHERE singleton=1").Scan(&a.actor, &a.hash, &a.version)
		return a, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admin, nil
}

var errSoloChanged = errors.New("administrator credential changed")

// A successful version change invalidates all existing and concurrently issued sessions.
func (s *soloStore) replacePassword(ctx context.Context, prior soloAdmin, hash string) error {
	if s.db != nil {
		return updateSoloPassword(ctx, s.db, prior, hash)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admin.version != prior.version {
		return errSoloChanged
	}
	s.admin.hash = hash
	s.admin.version++
	clear(s.sessions)
	return nil
}

func updateSoloPassword(ctx context.Context, db sqlExecer, prior soloAdmin, hash string) error {
	result, err := db.ExecContext(ctx, "UPDATE solo_admin SET password_hash=?, credential_version=credential_version+1 WHERE singleton=1 AND actor=? AND credential_version=?", hash, prior.actor, prior.version)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errSoloChanged
	}
	return nil
}

func (s *soloStore) initialize(ctx context.Context, admin soloAdmin, hash, id string, session soloSession, audit ext.Audit, entry ext.AuditEntry) error {
	if s.db != nil {
		return audit.WithTransaction(ctx, entry, func(tx *sql.Tx) error {
			if err := updateSoloPassword(ctx, tx, admin, hash); err != nil {
				return err
			}
			return insertSoloSession(ctx, tx, id, session)
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admin.hash != "" || s.admin.version != admin.version {
		return errSoloChanged
	}
	if err := audit.LogChecked(entry); err != nil {
		return err
	}
	s.admin.hash, s.admin.version = hash, session.version
	s.sessions[id] = session
	return nil
}

func (s *soloStore) issue(ctx context.Context, id string, v soloSession) error {
	now := time.Now().Unix()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, "DELETE FROM solo_sessions WHERE expires_at <= ? LIMIT 128", now); err != nil {
			return err
		}
		return insertSoloSession(ctx, s.db, id, v)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admin.version != v.version {
		return errSoloChanged
	}
	for key, session := range s.sessions {
		if session.expires <= now {
			delete(s.sessions, key)
		}
	}
	s.sessions[id] = v
	return nil
}

func insertSoloSession(ctx context.Context, db sqlExecer, id string, v soloSession) error {
	result, err := db.ExecContext(ctx, "INSERT INTO solo_sessions(session_hash,credential_version,expires_at) SELECT ?,credential_version,? FROM solo_admin WHERE singleton=1 AND credential_version=?", id, v.expires, v.version)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errSoloChanged
	}
	return nil
}

func (s *soloStore) session(ctx context.Context, id string) (string, time.Time, error) {
	var actor string
	var expires int64
	if s.db != nil {
		err := s.db.QueryRowContext(ctx, "SELECT a.actor,s.expires_at FROM solo_sessions s JOIN solo_admin a ON a.singleton=1 AND s.credential_version=a.credential_version WHERE s.session_hash=?", id).Scan(&actor, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return "", time.Time{}, ext.ErrWebTokenInvalid
		}
		if err != nil {
			return "", time.Time{}, err
		}
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
		v, ok := s.sessions[id]
		if !ok || v.version != s.admin.version {
			return "", time.Time{}, ext.ErrWebTokenInvalid
		}
		actor, expires = s.admin.actor, v.expires
	}
	until := time.Unix(expires, 0)
	if !time.Now().Before(until) {
		return "", time.Time{}, ext.ErrWebTokenExpired
	}
	return actor, until, nil
}

func (s *soloStore) revoke(ctx context.Context, id string) error {
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, "DELETE FROM solo_sessions WHERE session_hash=?", id)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, id)
	return nil
}

package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

type sshServerRecord struct {
	wire.SSHServerView
	ScopeID      string
	CreatedBy    string
	CredentialID string
	CreatedAt    int64
}

type sshServerSQLReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const sshServerColumns = `
s.id, s.scope_kind, s.scope_id, s.name, s.host, s.port, s.username, s.auth_method,
COALESCE(s.credential_id,''), s.host_key_state, COALESCE(s.host_key_alg,''), COALESCE(s.host_key_fp,''),
COALESCE(s.host_key_pending_alg,''), COALESCE(s.host_key_pending_fp,''), s.state, s.created_by,
s.created_at_ms, s.updated_at_ms, s.version, c.method, c.rev, c.created_at_ms`

const sshServerTable = ` FROM ssh_servers s LEFT JOIN ssh_credentials c ON c.id=s.credential_id AND c.server_id=s.id`

type sshServerRow interface {
	Scan(...any) error
}

func scanSSHServer(row sshServerRow) (sshServerRecord, error) {
	var s sshServerRecord
	var method sql.NullString
	var rev, created sql.NullInt64
	err := row.Scan(
		&s.ServerID, &s.Scope.Kind, &s.ScopeID, &s.Name, &s.Host, &s.Port, &s.Username, &s.AuthMethod,
		&s.CredentialID, &s.HostKey.State, &s.HostKey.Algorithm, &s.HostKey.Fingerprint,
		&s.HostKey.PendingAlgorithm, &s.HostKey.PendingFingerprint, &s.State, &s.CreatedBy,
		&s.CreatedAt, &s.UpdatedAt, &s.Version, &method, &rev, &created,
	)
	if method.Valid {
		s.Credential = &wire.SSHCredentialView{Method: method.String, Rev: uint64(rev.Int64), UpdatedAt: created.Int64}
	}
	switch s.Scope.Kind {
	case "personal":
		s.Scope.Label = agenttext.T(agenttext.ZH, "sshsrv.scope.personal", nil)
	case "org":
		s.Scope.Label = agenttext.T(agenttext.ZH, "sshsrv.scope.all_teams", nil)
	case "team":
		s.Scope.TeamID, s.Scope.Label = s.ScopeID, s.ScopeID
	}
	return s, err
}

func findSSHServer(ctx context.Context, db sshServerSQLReader, id string, forUpdate bool) (sshServerRecord, error) {
	query := "SELECT " + sshServerColumns + sshServerTable + " WHERE s.id=?"
	if forUpdate {
		query += " FOR UPDATE"
	}
	s, err := scanSSHServer(db.QueryRowContext(ctx, query, id))
	if errors.Is(err, sql.ErrNoRows) || err == nil && s.State == "deleted" {
		return sshServerRecord{}, errSSHServerNotFound
	}
	return s, err
}

func (a *App) sshList(ctx context.Context, actor, cursor string, limit int) (wire.SSHServerList, error) {
	page := wire.SSHServerList{Servers: []wire.SSHServerView{}}
	if a.sshDB == nil {
		return page, errSSHUnavailable
	}
	ids := []string{}
	if p, ok := installedOperation[ext.SSHServerPolicy](a.plugins); ok {
		var err error
		ids, err = p.VisibleServerIDs(ctx, actor)
		if err != nil {
			return page, err
		}
	}
	visible, err := json.Marshal(append([]string{}, ids...))
	if err != nil {
		return page, err
	}
	for len(page.Servers) <= limit {
		rows, err := a.sshDB.QueryContext(ctx, "SELECT "+sshServerColumns+sshServerTable+`
			WHERE s.id > ? AND s.state <> 'deleted'
			AND ((s.scope_kind='personal' AND s.scope_id=?) OR
				s.id IN (SELECT j.id FROM JSON_TABLE(?, '$[*]' COLUMNS(id VARCHAR(64) PATH '$')) j))
			ORDER BY s.id LIMIT ?`, cursor, actor, string(visible), limit+1)
		if err != nil {
			return page, err
		}
		var batch []sshServerRecord
		for rows.Next() {
			s, scanErr := scanSSHServer(rows)
			if scanErr != nil {
				_ = rows.Close()
				return page, scanErr
			}
			batch = append(batch, s)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return page, err
		}
		for _, s := range batch {
			cursor = s.ServerID
			access, err := a.sshAccessFor(ctx, actor, s)
			if err != nil {
				return page, err
			}
			if access.Manage || access.Terminal || access.Delegate {
				s.Access = access
				page.Servers = append(page.Servers, s.SSHServerView)
				if len(page.Servers) > limit {
					page.Servers = page.Servers[:limit]
					page.Next = page.Servers[limit-1].ServerID
					return page, nil
				}
			}
		}
		if len(batch) < limit+1 {
			return page, nil
		}
	}
	return page, nil
}

func applySSHServerUpdate(ctx context.Context, tx *sql.Tx, s sshServerRecord, now int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE ssh_servers SET name=?,host=?,port=?,username=?,
		auth_method=?,credential_id=?,host_key_state=?,host_key_alg=?,host_key_fp=?,
		host_key_pending_alg=?,host_key_pending_fp=?,state=?,version=version+1,updated_at_ms=? WHERE id=?`,
		s.Name, s.Host, s.Port, s.Username, s.AuthMethod, nullableString(s.CredentialID),
		s.HostKey.State, nullableString(s.HostKey.Algorithm), nullableString(s.HostKey.Fingerprint),
		nullableString(s.HostKey.PendingAlgorithm), nullableString(s.HostKey.PendingFingerprint),
		s.State, now, s.ServerID,
	)
	return err
}

func retireSSHCredential(ctx context.Context, tx *sql.Tx, s *sshServerRecord, now int64) error {
	if s.CredentialID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE ssh_credentials SET sealed=NULL,retired_at_ms=?
		WHERE id=? AND server_id=? AND retired_at_ms=0`, now, s.CredentialID, s.ServerID)
	if err == nil {
		s.Credential, s.CredentialID = nil, ""
	}
	return err
}

func (a *App) sshUpdate(ctx context.Context, actor, id string, version uint64,
	update func(*sql.Tx, *sshServerRecord, int64) error,
) (sshServerRecord, error) {
	if a.sshDB == nil {
		return sshServerRecord{}, errSSHUnavailable
	}
	tx, err := a.sshDB.BeginTx(ctx, nil)
	if err != nil {
		return sshServerRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	s, err := findSSHServer(ctx, tx, id, true)
	if err != nil {
		return s, err
	}
	access, err := a.sshAccessFor(ctx, actor, s)
	if err != nil {
		return s, err
	}
	if !access.Manage {
		if !access.Terminal && !access.Delegate {
			return s, errSSHServerNotFound
		}
		return s, errSSHManage
	}
	if version == 0 || s.Version != version {
		return s, errSSHVersion
	}
	now := time.Now().UnixMilli()
	if err := update(tx, &s, now); err != nil {
		return s, err
	}
	if err := applySSHServerUpdate(ctx, tx, s, now); err != nil {
		return s, err
	}
	if err := tx.Commit(); err != nil {
		return s, err
	}
	s.Version++
	s.UpdatedAt = now
	s.Access = access
	return s, nil
}

func (a *App) purgeOwnerSSH(ctx context.Context, actor string) error {
	for _, h := range a.hostedSessions(actor, "") {
		h.closeWith("access_revoked")
	}
	if a.sshDB == nil {
		return nil
	}
	tx, err := a.sshDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	// Acquire the server rows before clearing credentials, in the same lock
	// order as updates and rotations for an individual connection.
	_, err = tx.ExecContext(ctx, `UPDATE ssh_servers
		SET state='deleted',credential_id=NULL,version=version+1,updated_at_ms=?
		WHERE scope_kind='personal' AND scope_id=? AND state <> 'deleted'`, now, actor)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ssh_credentials c JOIN ssh_servers s ON s.id=c.server_id
		SET c.sealed=NULL,c.retired_at_ms=?
		WHERE s.scope_kind='personal' AND s.scope_id=? AND c.sealed IS NOT NULL`, now, actor)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (a *App) insertSSHServer(ctx context.Context, actor, scopeID string, req wire.SSHServerCreateRequest) (sshServerRecord, string, error) {
	now := time.Now().UnixMilli()
	serverID := "ssh_" + ids.RandomHex(16)
	_, err := a.sshDB.ExecContext(ctx, `INSERT INTO ssh_servers
		(id,scope_kind,scope_id,name,host,port,username,auth_method,host_key_state,host_key_fp,
		state,created_by,create_idem_key,created_at_ms,updated_at_ms,version)
		VALUES (?,?,?,?,?,?,?,?,'unverified',?,'active',?,?,?,?,1) ON DUPLICATE KEY UPDATE id=id`,
		serverID, req.Scope.Kind, scopeID, req.Name, req.Host, req.Port, req.Username,
		req.AuthMethod, nullableString(req.HostKeyFingerprint), actor, req.IdempotencyKey, now, now)
	if err != nil {
		return sshServerRecord{}, "", err
	}
	s, err := scanSSHServer(a.sshDB.QueryRowContext(ctx, "SELECT "+sshServerColumns+sshServerTable+
		" WHERE s.created_by=? AND s.create_idem_key=?", actor, req.IdempotencyKey))
	return s, serverID, err
}

func (a *App) saveSSHCredential(ctx context.Context, actor, id string, req wire.SSHServerCredentialRequest) (sshServerRecord, error) {
	return a.sshUpdate(ctx, actor, id, req.ExpectedVersion, func(tx *sql.Tx, s *sshServerRecord, now int64) error {
		body, err := prepareSSHCredential(req)
		if err != nil {
			return err
		}
		defer clear(body)
		var latest uint64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(rev),0) FROM ssh_credentials WHERE server_id=?", s.ServerID).Scan(&latest); err != nil {
			return err
		}
		credentialID, rev := "sshc_"+ids.RandomHex(16), latest+1
		sealed, err := a.box.SealBoundBytes(sshCredentialAAD(credentialID, s.ServerID, rev), body)
		if err != nil {
			return err
		}
		if err := retireSSHCredential(ctx, tx, s, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO ssh_credentials (id,server_id,rev,method,sealed,created_by,created_at_ms)
			VALUES(?,?,?,?,?,?,?)`, credentialID, s.ServerID, rev, req.AuthMethod, sealed, actor, now)
		if err != nil {
			return err
		}
		s.AuthMethod, s.CredentialID = req.AuthMethod, credentialID
		s.Credential = &wire.SSHCredentialView{Method: req.AuthMethod, Rev: rev, UpdatedAt: now}
		return nil
	})
}

func (a *App) recordSSHHostIdentity(ctx context.Context, s sshServerRecord, algorithm, fp string, bind bool) error {
	query := `UPDATE ssh_servers SET host_key_pending_alg=?,host_key_pending_fp=?
		WHERE id=? AND version=? AND state='active'`
	if bind {
		query = `UPDATE ssh_servers SET host_key_alg=?,host_key_fp=?,host_key_state='trusted',
			host_key_pending_alg=NULL,host_key_pending_fp=NULL
			WHERE id=? AND version=? AND state='active'`
	}
	res, err := a.sshDB.ExecContext(ctx, query, algorithm, fp, s.ServerID, s.Version)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		// MySQL may report zero changed rows for a repeat of the same observation.
		current, loadErr := findSSHServer(ctx, a.sshDB, s.ServerID, false)
		if loadErr != nil || current.Version != s.Version || current.State != "active" {
			return errSSHVersion
		}
	}
	return err
}

func (a *App) readSSHCredentialSeal(ctx context.Context, s sshServerRecord) ([]byte, error) {
	var sealed []byte
	if err := a.sshDB.QueryRowContext(ctx, `SELECT c.sealed FROM ssh_credentials c JOIN ssh_servers s
		ON s.id=c.server_id AND s.credential_id=c.id
		WHERE c.id=? AND c.server_id=? AND c.rev=? AND c.sealed IS NOT NULL
		AND s.version=? AND s.state='active'`, s.CredentialID, s.ServerID, s.Credential.Rev, s.Version).Scan(&sealed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errSSHVersion
		}
		return nil, err
	}
	return sealed, nil
}

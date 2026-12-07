package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
)

func (r *mysqlShareRepo) saveGrantRawSB(ctx context.Context, g ShareGrant) error {
	scopeJSON, err := json.Marshal(g.Scope)
	if err != nil {
		return err
	}
	sharerPlain, sharerHMAC, sharerEnc := r.sealPhone(g.SharerPhone)
	granteePlain, granteeHMAC, granteeEnc := r.sealPhone(g.GranteePhone)
	const q = `INSERT INTO machine_shares
		(id, machine_id, sharer_account, sharer_phone, grantee_phone, grantee_account, scope, status,
		 expires_at, created_at, accepted_at, revoked,
		 sharer_phone_hmac, sharer_phone_enc, grantee_phone_hmac, grantee_phone_enc)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
		 sharer_phone=VALUES(sharer_phone), grantee_phone=VALUES(grantee_phone),
		 grantee_account=VALUES(grantee_account),
		 scope=VALUES(scope), status=VALUES(status), expires_at=VALUES(expires_at),
		 accepted_at=VALUES(accepted_at), revoked=VALUES(revoked),
		 sharer_phone_hmac=VALUES(sharer_phone_hmac), sharer_phone_enc=VALUES(sharer_phone_enc),
		 grantee_phone_hmac=VALUES(grantee_phone_hmac), grantee_phone_enc=VALUES(grantee_phone_enc)`
	created := g.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	revoked := 0
	if g.Revoked {
		revoked = 1
	}
	_, err = r.pg.db.ExecContext(ctx, q,
		g.ID, g.MachineID, g.SharerAccount, sharerPlain, granteePlain, g.GranteeAccount, string(scopeJSON), string(g.Status),
		sqlx.TimeOrNull(g.ExpiresAt), created, sqlx.TimeOrNull(g.AcceptedAt), revoked,
		sharerHMAC, sharerEnc, granteeHMAC, granteeEnc)
	return err
}

func (r *mysqlShareRepo) claimGrantRawSB(ctx context.Context, id, claimer string, now time.Time) (bool, error) {
	result, err := r.pg.db.ExecContext(ctx, `UPDATE machine_shares SET grantee_account=?, status='active', accepted_at=?
 WHERE id=? AND status='pending' AND grantee_account='' AND revoked=0 AND (expires_at IS NULL OR expires_at>?)`, claimer, now, id, now)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *mysqlShareRepo) listLiveGrantsSB(ctx context.Context) ([]ShareGrant, error) {
	const q = `SELECT id, machine_id, sharer_account, sharer_phone, grantee_phone, grantee_account, scope, status,
		expires_at, created_at, accepted_at, revoked, sharer_phone_enc, grantee_phone_enc
		FROM machine_shares
		WHERE revoked=0 AND status IN ('pending','active','suspended')`
	rows, err := r.pg.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ShareGrant
	for rows.Next() {
		g, err := r.scanGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (a *App) backfillPhonesSB(ctx context.Context, pg *MySQLStore) (int, error) {
	total := 0
	// machine_shares：sharer_phone / grantee_phone 任一明文未迁（hmac='' 且 plaintext 非空）。
	n, err := a.backfillTwoPhones(pg,
		`SELECT id, sharer_phone, grantee_phone FROM machine_shares
		 WHERE (sharer_phone_hmac='' AND sharer_phone<>'') OR (grantee_phone_hmac='' AND grantee_phone<>'') LIMIT ?`,
		func(id, sharer, grantee string) (string, []any) {
			sealedSharerPlain, sharerHMAC, sharerEnc := sealPhoneForBackfill(a.box, sharer)
			sealedGranteePlain, granteeHMAC, granteeEnc := sealPhoneForBackfill(a.box, grantee)
			return `UPDATE machine_shares SET sharer_phone=?, sharer_phone_hmac=?, sharer_phone_enc=?,
				grantee_phone=?, grantee_phone_hmac=?, grantee_phone_enc=? WHERE id=?`,
				[]any{sealedSharerPlain, sharerHMAC, sharerEnc, sealedGranteePlain, granteeHMAC, granteeEnc, id}
		})
	total += n
	if err != nil {
		return total, err
	}
	// machine_share_invites：grantee_phone 明文未迁。
	n, err = a.backfillInvitePhones(pg)
	total += n
	return total, err
}

func historicalShareVisibleSB(ctx context.Context, db *sql.DB, owner, machine string) (bool, error) {
	return historicalMachineVisibleCA1(ctx, db, "SELECT "+machineTokenOwnerExistsCA1()+` OR EXISTS(SELECT 1 FROM machine_shares WHERE machine_id=? AND grantee_account=?)`, owner, machine)
}

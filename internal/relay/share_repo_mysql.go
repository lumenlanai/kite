package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
	"github.com/lumenlanai/kite/relay/cache"
)

// mysqlShareRepo 是 machine_shares（0023）+ machine_share_invites（0024）的持久层。
// scope 以 JSON 应用层写值（GTID-safe，无表达式 DEFAULT）；DB 只存 invite token 的 sha256 hash。
type mysqlShareRepo struct {
	residentSB *cache.Resident
	pg         *MySQLStore
	// box —— 手机号加密。非 nil 时：明文手机号不落库（plaintext 列写 ''），真值落 *_phone_enc
	// （AES-256-GCM）、查找走 *_phone_hmac（确定性 HMAC）。读时解 enc 还原明文供内存索引匹配 / 脱敏展示。
	// nil（dev 未配密钥）→ 明文兜底（旧 plaintext 列）。main.go 在构造后注入。
	box *SecretBox
}

// NewMysqlShareRepo 构建 MySQL 分享持久层。
func NewMysqlShareRepo(pg *MySQLStore) *mysqlShareRepo {
	r := &mysqlShareRepo{pg: pg}
	r.bindResidentSB(nil, nil)
	return r
}

// sealPhone 据 box 算手机号的落库三元组：box!=nil → 明文列写 ”、hmac+enc 落值；
// box==nil（dev）或空号 → 明文列原样、hmac 空、enc nil。
func (r *mysqlShareRepo) sealPhone(plain string) (plaintextCol, hmacCol string, encCol []byte) {
	plain = strings.TrimSpace(plain)
	if r.box == nil || plain == "" {
		return plain, "", nil
	}
	enc, err := r.box.Seal([]byte(plain))
	if err != nil {
		// Seal 实际不会失败（AEAD 已建 + CSPRNG）；万一失败诚实记日志并回落明文列，不静默丢手机号。
		r.pg.log.Warn("kite-relay: 加密手机号失败，回落明文列")
		return plain, "", nil
	}
	return "", r.box.Lookup(plain), enc
}

// openPhone 读时还原明文手机号：box!=nil 且 enc 非空 → 解密（用后 Zero）；否则用明文列（dev / 未迁旧行）。
func (r *mysqlShareRepo) openPhone(plaintext string, enc []byte) string {
	if r.box != nil && len(enc) > 0 {
		if p, err := r.box.Open(enc); err == nil {
			defer Zero(p)
			return string(p)
		}
	}
	return plaintext
}

// ListLiveGrants 取所有非终态 grant（pending/active/suspended），供 shareStore.Hydrate 回填内存索引。
func (r *mysqlShareRepo) ListLiveGrants(ctx context.Context) ([]ShareGrant, error) {
	return r.listLiveGrantsSB(ctx)
}

// SaveGrant upsert 一行 grant（INSERT ... ON DUPLICATE KEY UPDATE）。scope JSON 应用层 Marshal。
func (r *mysqlShareRepo) SaveGrant(ctx context.Context, g ShareGrant) error {
	return r.residentSB.Write(ctx, func(writeCtx context.Context) error { return r.saveGrantRawSB(writeCtx, g) })
}

// SaveInvite upsert 一行 invite（by token_hash）。
func (r *mysqlShareRepo) SaveInvite(ctx context.Context, in ShareInvite) error {
	granteePlain, granteeHMAC, granteeEnc := r.sealPhone(in.GranteePhone)
	const q = `INSERT INTO machine_share_invites
		(token_hash, share_id, sharer_account, grantee_phone, expires_at, max_uses, used_count,
		 claimed_by, claimed_at, revoked, created_at, grantee_phone_hmac, grantee_phone_enc)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
		 used_count=VALUES(used_count), claimed_by=VALUES(claimed_by),
		 claimed_at=VALUES(claimed_at), revoked=VALUES(revoked)`
	created := in.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	maxUses := in.MaxUses
	if maxUses <= 0 {
		maxUses = 1
	}
	revoked := 0
	if in.Revoked {
		revoked = 1
	}
	_, err := r.pg.db.ExecContext(ctx, q,
		in.TokenHash, in.ShareID, in.SharerAccount, granteePlain, in.ExpiresAt, maxUses, in.UsedCount,
		in.ClaimedBy, sqlx.TimeOrNull(in.ClaimedAt), revoked, created, granteeHMAC, granteeEnc)
	return err
}

// GetInviteByHash 按 token_hash 取 invite；无行返回 (nil, false, nil)。
func (r *mysqlShareRepo) GetInviteByHash(ctx context.Context, hash string) (*ShareInvite, bool, error) {
	const q = `SELECT token_hash, share_id, sharer_account, grantee_phone, expires_at, max_uses, used_count,
		claimed_by, claimed_at, revoked, created_at, grantee_phone_enc
		FROM machine_share_invites WHERE token_hash=?`
	in, err := r.scanInvite(r.pg.db.QueryRowContext(ctx, q, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &in, true, nil
}

// InvitesForShare 取某 share 的全部 invite（撤回邀请 / 列链接用）。
func (r *mysqlShareRepo) InvitesForShare(ctx context.Context, shareID string) ([]ShareInvite, error) {
	const q = `SELECT token_hash, share_id, sharer_account, grantee_phone, expires_at, max_uses, used_count,
		claimed_by, claimed_at, revoked, created_at, grantee_phone_enc
		FROM machine_share_invites WHERE share_id=?`
	rows, err := r.pg.db.QueryContext(ctx, q, shareID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ShareInvite
	for rows.Next() {
		in, err := r.scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// TryClaimInvite 原子占用一枚邀请（[ should-fix，0024「承接是事务」）：条件 UPDATE 当且仅当未撤销 /
// 未用满 / 未过期，受影响行数 == 1 才算抢占成功（并发同号承接靠 DB 行级锁串行化，仅一个 +1 过 used_count<max_uses）。
func (r *mysqlShareRepo) TryClaimInvite(ctx context.Context, hash, claimer string, now time.Time) (bool, error) {
	const q = `UPDATE machine_share_invites
		SET used_count = used_count + 1, claimed_by = ?, claimed_at = ?
		WHERE token_hash = ? AND revoked = 0 AND used_count < max_uses AND expires_at > ?`
	res, err := r.pg.db.ExecContext(ctx, q, claimer, now, hash, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// rowScanner 抽象 *sql.Row / *sql.Rows 的 Scan（共用 scan 逻辑）。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanGrant 扫一行 grant；末两列是 *_phone_enc，box!=nil 时解密还原明文手机号供内存索引匹配 / 脱敏。
func (r *mysqlShareRepo) scanGrant(sc rowScanner) (ShareGrant, error) {
	var (
		g          ShareGrant
		status     string
		scopeJSON  []byte
		expires    sql.NullTime
		accepted   sql.NullTime
		revoked    int
		sharerEnc  []byte
		granteeEnc []byte
	)
	if err := sc.Scan(&g.ID, &g.MachineID, &g.SharerAccount, &g.SharerPhone, &g.GranteePhone, &g.GranteeAccount,
		&scopeJSON, &status, &expires, &g.CreatedAt, &accepted, &revoked, &sharerEnc, &granteeEnc); err != nil {
		return ShareGrant{}, err
	}
	g.Status = ShareStatus(status)
	_ = json.Unmarshal(scopeJSON, &g.Scope)
	g.ExpiresAt = sqlx.NullTimePtr(expires)
	g.AcceptedAt = sqlx.NullTimePtr(accepted)
	g.Revoked = revoked != 0
	g.SharerPhone = r.openPhone(g.SharerPhone, sharerEnc)
	g.GranteePhone = r.openPhone(g.GranteePhone, granteeEnc)
	return g, nil
}

// scanInvite 扫一行 invite；末列是 grantee_phone_enc，box!=nil 时解密还原明文。
func (r *mysqlShareRepo) scanInvite(sc rowScanner) (ShareInvite, error) {
	var (
		in         ShareInvite
		claimed    sql.NullTime
		revoked    int
		granteeEnc []byte
	)
	if err := sc.Scan(&in.TokenHash, &in.ShareID, &in.SharerAccount, &in.GranteePhone, &in.ExpiresAt,
		&in.MaxUses, &in.UsedCount, &in.ClaimedBy, &claimed, &revoked, &in.CreatedAt, &granteeEnc); err != nil {
		return ShareInvite{}, err
	}
	in.ClaimedAt = sqlx.NullTimePtr(claimed)
	in.Revoked = revoked != 0
	in.GranteePhone = r.openPhone(in.GranteePhone, granteeEnc)
	return in, nil
}

// ClaimGrant uses the database as the authority for first-claim account binding.
func (r *mysqlShareRepo) ClaimGrant(ctx context.Context, id, claimer string, now time.Time) (bool, error) {
	var claimed bool
	err := r.residentSB.Write(ctx, func(writeCtx context.Context) error {
		var e error
		claimed, e = r.claimGrantRawSB(writeCtx, id, claimer, now)
		return e
	})
	return claimed, err
}

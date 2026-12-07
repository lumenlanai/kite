package relay

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/cache"
)

// mysqlAuthn 是 Authn 的 MySQL 实现：per-machine token / owner / scope 落
// machine_tokens 表，relay 重启后原 token 仍 Verify 通过、owner 不丢——根治 WS-A「重启后机器
// 无主→可见性兜底恒公开→跨租读泄露」（owner 随 token 持久化，重启 OwnerOf 仍解得出）。
//
// 语义与 memAuthn 1:1：BindOwner 不转移所有权（防夺取）、Revoke 按机器、List 仅未吊销视图由
// 调用方按 Revoked 字段判断（与 mem 保持一致：List 返回全部含已吊销）。所有 SQL 走短上下文。
type mysqlAuthn struct {
	entity        *cache.Entity[ca1AuthKey, ca1AuthValue]
	afterCA1Write func()
	pg            *MySQLStore
	now           func() time.Time
	newTok        func() string
	// box —— 敏感数据加密。非 nil 时：明文 token 不落库，PK token 列存非机密派生值 'h_'+hmac、
	// 真值落 token_enc（AES-256-GCM）、查找走 token_hmac（确定性 HMAC）。nil（dev 未配密钥）→ 明文兜底路径
	// （旧 WHERE token=? PK），prod 由 LoadConfig 强制要求密钥。main.go 在构造后注入（NewMysqlAuthn 之后 backfill
	// 把旧明文行迁成密文，故构造期不需要 box）。
	box *SecretBox
}

// derivedTokenPK 返回加密落库时 PK token 列要写的非机密派生值（'h_'+tokenHMAC），保唯一非空、不含机密。
func derivedTokenPK(tokenHMAC string) string { return "h_" + tokenHMAC }

// NewMysqlAuthn 构建 MySQL token 库；seed 非空时幂等预置一枚 bootstrap token（便于本地拉起
// daemon，重启不重复插入）。
func NewMysqlAuthn(pg *MySQLStore, seedToken, seedMachine string, seedScope MachineScope) *mysqlAuthn {
	return newMysqlAuthn(pg, seedToken, seedMachine, seedScope, nil)
}

// NewMysqlAuthnWithBox installs the encryption box before seeding the optional
// bootstrap credential. An encrypted seed uses a derived primary key, so a
// legacy plaintext insert on every restart would create a duplicate logical
// credential and make the subsequent backfill collide.
func NewMysqlAuthnWithBox(pg *MySQLStore, seedToken, seedMachine string, seedScope MachineScope, box *SecretBox) *mysqlAuthn {
	return newMysqlAuthn(pg, seedToken, seedMachine, seedScope, box)
}

func newMysqlAuthn(pg *MySQLStore, seedToken, seedMachine string, seedScope MachineScope, box *SecretBox) *mysqlAuthn {
	a := &mysqlAuthn{pg: pg, now: time.Now, newTok: newRandomToken, box: box}
	a.bindCA1(cache.NewRegistry(cache.NoopBus(), nil))
	if strings.TrimSpace(seedToken) != "" && strings.TrimSpace(seedMachine) != "" {
		scopeJSON, _ := json.Marshal(seedScope)
		ctx, cancel := a.queryCtx()
		defer cancel()
		// bootstrap token 无 owner（与 mem seed 一致：bootstrap 机器无主、人人可碰）。
		if err := a.entity.Write(ctx, ca1AuthKey{Kind: "write", ID: seedMachine}, func(ctx context.Context) error { return a.seedBootstrap(ctx, seedToken, seedMachine, scopeJSON) }); err != nil {
			a.pg.log.Warn("kite-relay: 预置 bootstrap token 失败", zap.Error(err))
		}
	}
	return a
}

func (a *mysqlAuthn) seedBootstrap(ctx context.Context, seedToken, seedMachine string, scopeJSON []byte) error {
	if a.box == nil {
		_, err := a.pg.db.ExecContext(ctx, `
			INSERT IGNORE INTO machine_tokens (token, machine_id, owner, scope, issued_at, revoked)
			VALUES (?,?,'',?,?,FALSE)
		`, seedToken, seedMachine, scopeJSON, a.now())
		return err
	}
	tokenHMAC := a.box.Lookup(seedToken)
	tokenEnc, err := a.box.Seal([]byte(seedToken))
	if err != nil {
		return err
	}
	// Recognize both an upgrade-era plaintext seed and an already encrypted
	// seed. INSERT IGNORE closes the remaining concurrent-start race on the
	// derived primary key without ever persisting a new plaintext row.
	_, err = a.pg.db.ExecContext(ctx, `
		INSERT IGNORE INTO machine_tokens
			(token, machine_id, owner, scope, issued_at, revoked, token_hmac, token_enc)
		SELECT ?,?,'',?,?,FALSE,?,?
		WHERE NOT EXISTS (
			SELECT 1 FROM machine_tokens WHERE token=? OR token_hmac=? LIMIT 1
		)
	`, derivedTokenPK(tokenHMAC), seedMachine, scopeJSON, a.now(), tokenHMAC, tokenEnc, seedToken, tokenHMAC)
	return err
}

func (a *mysqlAuthn) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(a.pg.ctx, 10*time.Second)
}

func (a *mysqlAuthn) Issue(machineID string, scope MachineScope) MachineToken {
	mt, _ := a.IssueOwnedChecked(machineID, "", scope)
	return mt
}

func (a *mysqlAuthn) loadCA1IssueOwnedChecked(ctx context.Context, machineID, owner string, scope MachineScope) (MachineToken, error) {
	tok := a.newTok()
	mt := MachineToken{
		Token:     tok,
		MachineID: machineID,
		Owner:     strings.TrimSpace(owner),
		Scope:     scope,
		IssuedAt:  a.now(),
	}
	scopeJSON, err := json.Marshal(scope)
	if err != nil {
		return MachineToken{}, errors.Join(ErrAuthUnavailable, err)
	}
	// 加密落库：明文 token 不入库，PK 存非机密派生值 'h_'+hmac、真值落 token_enc。
	if a.box != nil {
		tokenHMAC := a.box.Lookup(tok)
		tokenEnc, err := a.box.Seal([]byte(tok))
		if err != nil {
			a.pg.log.Warn("kite-relay: 加密 token 失败，未落库", zap.Error(err), zap.String("machine", machineID))
			return MachineToken{}, errors.Join(ErrAuthUnavailable, err)
		}
		if _, err := a.pg.db.ExecContext(ctx, `
			INSERT INTO machine_tokens (token, machine_id, owner, scope, issued_at, revoked, token_hmac, token_enc)
			VALUES (?,?,?,?,?,FALSE,?,?)
		`, derivedTokenPK(tokenHMAC), mt.MachineID, mt.Owner, scopeJSON, mt.IssuedAt, tokenHMAC, tokenEnc); err != nil {
			a.pg.log.Warn("kite-relay: 签发 token 落库失败(加密)", zap.Error(err), zap.String("machine", machineID))
			return MachineToken{}, errors.Join(ErrAuthUnavailable, err)
		}
		return mt, nil
	}
	// dev 兜底（box==nil，本地无密钥）：明文 PK（旧路径）。
	if _, err := a.pg.db.ExecContext(ctx, `
		INSERT INTO machine_tokens (token, machine_id, owner, scope, issued_at, revoked)
		VALUES (?,?,?,?,?,FALSE)
	`, mt.Token, mt.MachineID, mt.Owner, scopeJSON, mt.IssuedAt); err != nil {
		a.pg.log.Warn("kite-relay: 签发 token 落库失败", zap.Error(err), zap.String("machine", machineID))
		return MachineToken{}, errors.Join(ErrAuthUnavailable, err)
	}
	return mt, nil
}

func (a *mysqlAuthn) loadCA1Verify(ctx context.Context, token string) (MachineToken, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return MachineToken{}, ErrTokenInvalid
	}
	if a.box != nil {
		return a.verifyEncrypted(ctx, token)
	}
	// dev 兜底（box==nil）：明文 PK 路径（旧逻辑）。
	var mt MachineToken
	var revoked bool
	var scopeJSON []byte
	err := a.pg.db.QueryRowContext(ctx, `
		SELECT token, machine_id, owner, scope, issued_at, revoked
		FROM machine_tokens WHERE token=?
	`, token).Scan(&mt.Token, &mt.MachineID, &mt.Owner, &scopeJSON, &mt.IssuedAt, &revoked)
	if err != nil {
		// 查不到 = 确定性否定（不泄露存在性，语义不变）；查询失败 = 后端故障、**答不出**有没有效
		// → ErrAuthUnavailable，调用方回 503 让 daemon 退避重试，绝不误判 401 让它烧掉凭证。
		if errors.Is(err, sql.ErrNoRows) {
			return MachineToken{}, ErrTokenInvalid
		}
		a.pg.log.Warn("kite-relay: 接入校验查询失败（回 503 可重试，不判 token 无效）", zap.Error(err))
		return MachineToken{}, ErrAuthUnavailable
	}
	if revoked {
		return MachineToken{}, ErrTokenInvalid
	}
	// 常量时间比较防 timing 旁路（与 mem 实现同口径）。
	if subtle.ConstantTimeCompare([]byte(mt.Token), []byte(token)) != 1 {
		return MachineToken{}, ErrTokenInvalid
	}
	_ = json.Unmarshal(scopeJSON, &mt.Scope)
	return mt, nil
}

// verifyEncrypted 走加密路径：按确定性 token_hmac 查找（不读明文 PK），取回 token_enc 解密后
// 常量时间比对，比完即 Zero 清零解密缓冲（E9）。绝不 WHERE token=? 读明文。
func (a *mysqlAuthn) verifyEncrypted(ctx context.Context, token string) (MachineToken, error) {
	var mt MachineToken
	var revoked bool
	var scopeJSON []byte
	var tokenEnc []byte
	err := a.pg.db.QueryRowContext(ctx, `
		SELECT machine_id, owner, scope, issued_at, revoked, token_enc
		FROM machine_tokens WHERE token_hmac=?
	`, a.box.Lookup(token)).Scan(&mt.MachineID, &mt.Owner, &scopeJSON, &mt.IssuedAt, &revoked, &tokenEnc)
	if err != nil {
		// 同上：查不到才是「无效」；查询失败是后端故障，不许冒充确定性否定（2026-07-17 事故根因，
		// 生产走的正是本加密路径）。
		if errors.Is(err, sql.ErrNoRows) {
			return MachineToken{}, ErrTokenInvalid
		}
		a.pg.log.Warn("kite-relay: 接入校验查询失败（加密路径；回 503 可重试，不判 token 无效）", zap.Error(err))
		return MachineToken{}, ErrAuthUnavailable
	}
	if revoked || len(tokenEnc) == 0 {
		return MachineToken{}, ErrTokenInvalid
	}
	plain, err := a.box.Open(tokenEnc)
	if err != nil {
		// hmac 命中却解不开 = 我们这侧的密钥/密文出了问题，**不是**用户 token 不对：同样不许判 401
		// 让 daemon 烧凭证（否则一次密钥配错 = 全 fleet 被迫重新人工授权）。告警 + 503 可重试。
		a.pg.log.Warn("kite-relay: token 密文解密失败（密钥/密文异常；回 503 可重试，不判 token 无效）",
			zap.Error(err), zap.String("machine", mt.MachineID))
		return MachineToken{}, ErrAuthUnavailable
	}
	defer Zero(plain) // E9：解密缓冲用后清零。
	if subtle.ConstantTimeCompare(plain, []byte(token)) != 1 {
		return MachineToken{}, ErrTokenInvalid
	}
	_ = json.Unmarshal(scopeJSON, &mt.Scope)
	mt.Token = token // 内存返回本次出示的明文（调用方需要时用）；不再持久化。
	return mt, nil
}

func (a *mysqlAuthn) BindOwner(machineID, owner string) {
	_, _ = a.BindOwnerChecked(machineID, owner)
}

func (a *mysqlAuthn) loadCA1BindOwnerChecked(ctx context.Context, machineID, owner string) (bool, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return false, nil
	}
	// 不转移所有权：只在未绑定（owner='') 或本人时写 owner，已属他人不被改绑（防夺取，与 mem 一致）。
	res, err := a.pg.db.ExecContext(ctx, `
		UPDATE machine_tokens SET owner=?
		WHERE machine_id=? AND revoked=FALSE AND (owner='' OR owner=?)
	`, owner, machineID, owner)
	if err != nil {
		a.pg.log.Warn("kite-relay: 绑定 owner 失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return true, nil
	} else if err != nil {
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	// Idempotent bind can report changedRows=0; confirm the requested owner rather
	// than treating it as failure. A different existing owner remains confirmed false.
	var cnt int
	if err := readRowCA1(ctx, "machine_tokens", func(ctx context.Context) error {
		return a.pg.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM machine_tokens
		WHERE machine_id=? AND revoked=FALSE AND owner=?
	`, machineID, owner).Scan(&cnt)
	}); err != nil {
		a.pg.log.Warn("kite-relay: 绑定 owner 后确认失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	return cnt > 0, nil
}

func (a *mysqlAuthn) OwnerOf(machineID string) (string, bool) {
	owner, owned, _ := a.OwnerOfChecked(machineID)
	return owner, owned
}

func (a *mysqlAuthn) loadCA1OwnerOfChecked(ctx context.Context, machineID string) (string, bool, error) {
	var owner string
	err := a.pg.db.QueryRowContext(ctx, `
		SELECT owner FROM machine_tokens
		WHERE machine_id=? AND owner<>''
		ORDER BY issued_at DESC LIMIT 1
	`, machineID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner == "") {
		return "", false, nil
	}
	if err != nil {
		a.pg.log.Warn("kite-relay: 查询机器 owner 失败（授权 fail-close）",
			zap.String("machine", machineID), zap.Error(err))
		return "", false, ErrAuthUnavailable
	}
	return owner, true, nil
}

func (a *mysqlAuthn) ScopeOf(machineID string) (MachineScope, bool) {
	scope, found, _ := a.ScopeOfChecked(machineID)
	return scope, found
}

func (a *mysqlAuthn) loadCA1ScopeOfChecked(ctx context.Context, machineID string) (MachineScope, bool, error) {
	var scopeJSON []byte
	err := a.pg.db.QueryRowContext(ctx, `
		SELECT scope FROM machine_tokens
		WHERE machine_id=? AND revoked=FALSE
		ORDER BY issued_at DESC LIMIT 1
	`, machineID).Scan(&scopeJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineScope{}, false, nil
	}
	if err != nil {
		a.pg.log.Warn("kite-relay: 查询机器 scope 失败（授权 fail-close）",
			zap.String("machine", machineID), zap.Error(err))
		return MachineScope{}, false, ErrAuthUnavailable
	}
	var scope MachineScope
	if err := json.Unmarshal(scopeJSON, &scope); err != nil {
		a.pg.log.Warn("kite-relay: 解析机器 scope 失败（授权 fail-close）",
			zap.String("machine", machineID), zap.Error(err))
		return MachineScope{}, false, ErrAuthUnavailable
	}
	return scope, true, nil
}

func (a *mysqlAuthn) UpdateScope(machineID string, scope MachineScope) bool {
	updated, _ := a.UpdateScopeChecked(machineID, scope)
	return updated
}

func (a *mysqlAuthn) loadCA1UpdateScopeChecked(ctx context.Context, machineID string, scope MachineScope) (bool, error) {
	scopeJSON, err := json.Marshal(scope)
	if err != nil {
		a.pg.log.Warn("kite-relay: 序列化 scope 失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	// 改该机所有未吊销 token 的 scope（通常一枚）；原 token 不变，daemon 无需重 enroll。
	res, err := a.pg.db.ExecContext(ctx, `
		UPDATE machine_tokens SET scope=?
		WHERE machine_id=? AND revoked=FALSE
	`, scopeJSON, machineID)
	if err != nil {
		a.pg.log.Warn("kite-relay: 改 scope 落库失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return true, nil
	} else if err != nil {
		a.pg.log.Warn("kite-relay: 改 scope 读取影响行数失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	// RowsAffected==0 二义：可能「无匹配的未吊销 token」，也可能「匹配到但 scope 值未变」
	// ——MySQL 的 RowsAffected 只计**实际改变**的行数（DSN 未带 clientFoundRows），故幂等保存
	// （二次保存与库里完全相同的 scope）会得 0，被误判成「无有效凭证」→ 上层 404（api.go:744）。
	// 成功判据应是「存在匹配的未吊销 token」而非「有行的值被改变」→ 显式查存在性区分二义。
	// 只在这一处按存在性判定（不给全局 DSN 加 clientFoundRows，避免波及 Revoke/Remove/迁移语义）。
	var cnt int
	if err := readRowCA1(ctx, "machine_tokens", func(ctx context.Context) error {
		return a.pg.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM machine_tokens
		WHERE machine_id=? AND revoked=FALSE
	`, machineID).Scan(&cnt)
	}); err != nil {
		a.pg.log.Warn("kite-relay: 改 scope 查存在性失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	return cnt > 0, nil
}

func (a *mysqlAuthn) Revoke(machineID string) bool {
	revoked, _ := a.RevokeChecked(machineID)
	return revoked
}

func (a *mysqlAuthn) loadCA1RevokeChecked(ctx context.Context, machineID string) (bool, error) {
	res, err := a.pg.db.ExecContext(ctx, `
		UPDATE machine_tokens SET revoked=TRUE
		WHERE machine_id=? AND revoked=FALSE
	`, machineID)
	if err != nil {
		// Exec may have committed before the driver lost its acknowledgement.  A fresh
		// readback distinguishes that durable idempotent success from an unknown/failed
		// write; only the former lets postRevoke close the already-authenticated WS.
		confirmed, confirmErr := a.confirmMachineRevoked(ctx, machineID)
		if confirmErr == nil && confirmed {
			return true, nil
		}
		a.pg.log.Warn("kite-relay: 吊销 token 失败且未能确认终态", zap.Error(err),
			zap.Error(confirmErr), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err, confirmErr)
	}
	n, err := res.RowsAffected()
	if err != nil {
		confirmed, confirmErr := a.confirmMachineRevoked(ctx, machineID)
		if confirmErr == nil && confirmed {
			return true, nil
		}
		a.pg.log.Warn("kite-relay: 吊销 token 取 RowsAffected 失败且未能确认终态", zap.Error(err),
			zap.Error(confirmErr), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err, confirmErr)
	}
	if n > 0 {
		return true, nil
	}
	// Retry after an ambiguous commit commonly observes changedRows=0.  Confirm all
	// rows are already revoked and report idempotent success so the caller still kicks
	// any authenticated daemon connection left alive by the first 503 response.
	return a.confirmMachineRevoked(ctx, machineID)
}

func (a *mysqlAuthn) confirmMachineRevoked(_ context.Context, machineID string) (bool, error) {
	ctx, cancel := a.queryCtx()
	defer cancel()
	counts, err := readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) ([2]int, error) {
		var v [2]int
		err := a.pg.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN revoked=FALSE THEN 1 ELSE 0 END),0) FROM machine_tokens WHERE machine_id=?`, machineID).Scan(&v[0], &v[1])
		return v, err
	})
	if err != nil {
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	total, active := counts[0], counts[1]
	return total > 0 && active == 0, nil
}

// Remove 永久移除某机：吊销其全部 token **并**打 removed 标记。
// 与 Revoke 正交——removed=1 让 daemon 重连被 401 时收到 reason=removed 停服不复活。
// 这里不加 revoked=FALSE 过滤（覆盖「先 revoke 再 remove」：已吊销 token 也补打 removed）。
func (a *mysqlAuthn) Remove(machineID string) bool {
	removed, _ := a.RemoveChecked(machineID)
	return removed
}

func (a *mysqlAuthn) loadCA1RemoveChecked(ctx context.Context, machineID string) (bool, error) {
	res, err := a.pg.db.ExecContext(ctx, `
		UPDATE machine_tokens SET revoked=TRUE, removed=TRUE
		WHERE machine_id=?
	`, machineID)
	if err != nil {
		a.pg.log.Warn("kite-relay: 永久移除机器失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		a.pg.log.Warn("kite-relay: 永久移除取 RowsAffected 失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	if n > 0 {
		return true, nil
	}
	// Idempotent Remove may report changedRows=0 when every matching row is already
	// revoked+removed. Confirm that durable terminal state before allowing callers to
	// delete the registry/session projection.
	var cnt int
	if err := readRowCA1(ctx, "machine_tokens", func(ctx context.Context) error {
		return a.pg.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM machine_tokens
		WHERE machine_id=? AND revoked=TRUE AND removed=TRUE
	`, machineID).Scan(&cnt)
	}); err != nil {
		a.pg.log.Warn("kite-relay: 永久移除后确认 token 终态失败", zap.Error(err), zap.String("machine", machineID))
		return false, errors.Join(ErrAuthUnavailable, err)
	}
	return cnt > 0, nil
}

// IsRemovedToken 凭（可能已吊销的）token 反查机器是否被永久移除。
func (a *mysqlAuthn) loadCA1IsRemovedToken(ctx context.Context, token string) (bool, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return false, nil
	}
	var removed bool
	// 加密路径走 token_hmac 反查（不读明文 PK）；dev 兜底走明文 token。
	col, val := "token", token
	if a.box != nil {
		col, val = "token_hmac", a.box.Lookup(token)
	}
	err := a.pg.db.QueryRowContext(ctx, "SELECT removed FROM machine_tokens WHERE "+col+"=?", val).Scan(&removed)
	if err != nil {
		return false, err
	}
	return removed, nil
}

// identityRejectReason reads the durable terminal state without exposing token data.
func (a *mysqlAuthn) loadCA1identityRejectReason(ctx context.Context, token string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "rotate", nil
	}
	col, val := "t.token", token
	if a.box != nil {
		col, val = "t.token_hmac", a.box.Lookup(token)
	}
	var removed, retired bool
	err := a.pg.db.QueryRowContext(ctx, "SELECT t.removed, COALESCE(m.retired_at IS NOT NULL, FALSE) FROM machine_tokens t LEFT JOIN machines m ON m.id=t.machine_id WHERE "+col+"=?", val).Scan(&removed, &retired)
	if errors.Is(err, sql.ErrNoRows) {
		return "rotate", nil
	}
	if err != nil {
		return "", ErrAuthUnavailable
	}
	if retired {
		return "retired", nil
	}
	if removed {
		return "removed", nil
	}
	return "rotate", nil
}

func (a *mysqlAuthn) List() []MachineToken {
	list, _ := a.ListChecked()
	return list
}

func (a *mysqlAuthn) loadCA1ListChecked(ctx context.Context) ([]MachineToken, error) {
	rows, err := a.pg.db.QueryContext(ctx, `
		SELECT token, machine_id, owner, scope, issued_at, revoked, removed FROM machine_tokens
	`)
	if err != nil {
		a.pg.log.Warn("kite-relay: 列举 token 失败", zap.Error(err))
		return nil, errors.Join(ErrAuthUnavailable, err)
	}
	defer rows.Close()
	var out []MachineToken
	for rows.Next() {
		var mt MachineToken
		var scopeJSON []byte
		if err := rows.Scan(&mt.Token, &mt.MachineID, &mt.Owner, &scopeJSON, &mt.IssuedAt, &mt.Revoked, &mt.Removed); err != nil {
			a.pg.log.Warn("kite-relay: 扫描 token 失败", zap.Error(err))
			return nil, errors.Join(ErrAuthUnavailable, err)
		}
		if err := json.Unmarshal(scopeJSON, &mt.Scope); err != nil {
			a.pg.log.Warn("kite-relay: 解析 token scope 失败", zap.Error(err), zap.String("machine", mt.MachineID))
			return nil, errors.Join(ErrAuthUnavailable, err)
		}
		out = append(out, mt)
	}
	if err := rows.Err(); err != nil {
		a.pg.log.Warn("kite-relay: 迭代 token 列表失败", zap.Error(err))
		return nil, errors.Join(ErrAuthUnavailable, err)
	}
	return out, nil
}

func (a *mysqlAuthn) loadCA1MachineIDsForOwnerChecked(ctx context.Context, owner string) ([]string, error) {
	rows, err := a.pg.db.QueryContext(ctx, `SELECT DISTINCT machine_id FROM machine_tokens WHERE owner IN (?, '')`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

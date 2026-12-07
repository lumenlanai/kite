package relay

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"go.uber.org/zap"
)

// backfillSecrets 把旧明文行迁成「加密 + 确定性 hmac 查找键」，然后抹掉明文：
//   - machine_tokens：明文 PK token → token_hmac + token_enc，PK 改存非机密派生值 'h_'+hmac；
//   - machine_shares / machine_share_invites：明文 sharer_phone / grantee_phone → *_phone_hmac + *_phone_enc，明文列写 ”。
//
// 幂等：已迁行（hmac 非空 / PK 已是 'h_…'）天然不再命中扫描条件，重跑不重复。批 LIMIT 防长事务（共享 RDS）。
// 无密钥（box==nil dev）/ 非 mysql 持久层 → 直接 return（明文兜底模式不迁）。落 audit security.backfill（count）供自验。
func (a *App) backfillSecrets(ctx context.Context) error {
	if a.box == nil {
		return nil // dev 明文兜底，不迁。
	}
	pg, ok := a.db.(*MySQLStore)
	if !ok || pg == nil {
		return nil // 内存态无 DB，无可迁行。
	}
	tokens, err := a.backfillTokens(ctx, pg)
	if err != nil {
		a.log.Warn("kite-relay: token 加密回填失败", zap.Error(err))
	}
	phones, err := a.backfillPhones(ctx, pg)
	if err != nil {
		a.log.Warn("kite-relay: 手机号加密回填失败", zap.Error(err))
	}
	if tokens > 0 || phones > 0 {
		a.log.Info("kite-relay: 敏感数据加密回填完成", zap.Int("tokens", tokens), zap.Int("phones", phones))
		a.audit.Log(AuditEntry{
			Kind:   AuditSecurityBackfill,
			Actor:  "system",
			Result: "ok",
			Detail: "encrypted tokens=" + strconv.Itoa(tokens) + " phones=" + strconv.Itoa(phones),
		})
	}
	return nil
}

const backfillBatchLimit = 500

// backfillTokens 把明文 PK token 迁成 token_hmac + token_enc + PK='h_'+hmac。返回累计迁移行数。
func (a *App) backfillTokens(ctx context.Context, pg *MySQLStore) (int, error) {
	return a.backfillTokensCA1(ctx, pg)
}

// removeRedundantPlaintextToken repairs the partial-upgrade shape produced by
// older restarts: the encrypted seed already exists under h_<hmac>, then the
// legacy constructor inserts the same seed again as a plaintext primary key.
// Delete only after the encrypted row authenticates to the exact same token.
func (a *App) removeRedundantPlaintextToken(pg *MySQLStore, token, tokenHMAC string) (bool, error) {
	return a.removeRedundantPlaintextTokenCA1(pg, token, tokenHMAC)
}

// backfillPhones 把 machine_shares（sharer/grantee）与 machine_share_invites（grantee）的明文手机号迁成 hmac+enc。
func (a *App) backfillPhones(ctx context.Context, pg *MySQLStore) (int, error) {
	return a.backfillPhonesSB(ctx, pg)
}

// backfillTwoPhones 通用：扫 (id, phoneA, phoneB) 批，逐行算 UPDATE。
func (a *App) backfillTwoPhones(pg *MySQLStore, selectSQL string, build func(id, a1, a2 string) (string, []any)) (int, error) {
	total := 0
	for {
		qCtx, cancel := context.WithTimeout(pg.ctx, 30*time.Second)
		rows, err := pg.db.QueryContext(qCtx, selectSQL, backfillBatchLimit)
		if err != nil {
			cancel()
			return total, err
		}
		type row struct{ id, a1, a2 string }
		var batch []row
		for rows.Next() {
			var rr row
			var p1, p2 sql.NullString
			if err := rows.Scan(&rr.id, &p1, &p2); err != nil {
				_ = rows.Close()
				cancel()
				return total, err
			}
			rr.a1, rr.a2 = p1.String, p2.String
			batch = append(batch, rr)
		}
		_ = rows.Close()
		cancel()
		if len(batch) == 0 {
			break
		}
		for _, rr := range batch {
			upSQL, args := build(rr.id, rr.a1, rr.a2)
			upCtx, upCancel := context.WithTimeout(pg.ctx, 30*time.Second)
			err := a.execShareBackfillSB(upCtx, pg.db, upSQL, args...)
			upCancel()
			if err != nil {
				return total, err
			}
			total++
		}
		if len(batch) < backfillBatchLimit {
			break
		}
	}
	return total, nil
}

// backfillInvitePhones 迁 machine_share_invites.grantee_phone。
func (a *App) backfillInvitePhones(pg *MySQLStore) (int, error) {
	total := 0
	for {
		qCtx, cancel := context.WithTimeout(pg.ctx, 30*time.Second)
		rows, err := pg.db.QueryContext(qCtx,
			`SELECT token_hash, grantee_phone FROM machine_share_invites
			 WHERE grantee_phone_hmac='' AND grantee_phone<>'' LIMIT ?`, backfillBatchLimit)
		if err != nil {
			cancel()
			return total, err
		}
		type row struct{ hash, phone string }
		var batch []row
		for rows.Next() {
			var rr row
			if err := rows.Scan(&rr.hash, &rr.phone); err != nil {
				_ = rows.Close()
				cancel()
				return total, err
			}
			batch = append(batch, rr)
		}
		_ = rows.Close()
		cancel()
		if len(batch) == 0 {
			break
		}
		for _, rr := range batch {
			plain, hmac, enc := sealPhoneForBackfill(a.box, rr.phone)
			upCtx, upCancel := context.WithTimeout(pg.ctx, 30*time.Second)
			_, err := pg.db.ExecContext(upCtx,
				`UPDATE machine_share_invites SET grantee_phone=?, grantee_phone_hmac=?, grantee_phone_enc=? WHERE token_hash=?`,
				plain, hmac, enc, rr.hash)
			upCancel()
			if err != nil {
				return total, err
			}
			total++
		}
		if len(batch) < backfillBatchLimit {
			break
		}
	}
	return total, nil
}

// sealPhoneForBackfill 是 backfill 用的手机号封装（box 非空已由调用方保证）：明文列写 ”、返回 hmac + enc。
// 空号原样。原为 *SecretBox 方法，SecretBox 迁为 cryptobox 别名后（不能对外部类型定义方法）改为自由函数。
func sealPhoneForBackfill(b *SecretBox, plain string) (plaintextCol, hmacCol string, encCol []byte) {
	if plain == "" {
		return "", "", nil
	}
	enc, err := b.Seal([]byte(plain))
	if err != nil {
		return plain, "", nil
	}
	return "", b.Lookup(plain), enc
}

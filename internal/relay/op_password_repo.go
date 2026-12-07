package relay

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// OpPasswordRecord 是一个 account 的操作密码记录。PinHash 是 argon2id PHC 串
// （自带盐 + 参数，单向不可逆）——**不同于 step-up 的 secret（明文需加密落库）**，故本 repo 直存哈希、无需 SecretBox。
type OpPasswordRecord struct {
	AccountID string
	PinHash   string
}

// OpPasswordRepo 是操作密码哈希的持久层（「接口 + mem 兜底 + mysql 实现」范式，同 Authn/ShareRepo）。
type OpPasswordRepo interface {
	Get(ctx context.Context, accountID string) (OpPasswordRecord, bool, error)
	Save(ctx context.Context, rec OpPasswordRecord) error // upsert（设置 / 改密 / 重置均覆盖 pin_hash）
}

// ─────────────────────────── 内存兜底（dev / 无 DB）───────────────────────────

type memOpPasswordRepo struct {
	mu   sync.RWMutex
	recs map[string]OpPasswordRecord
}

func newMemOpPasswordRepo() *memOpPasswordRepo {
	return &memOpPasswordRepo{recs: map[string]OpPasswordRecord{}}
}

func (m *memOpPasswordRepo) Get(_ context.Context, accountID string) (OpPasswordRecord, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.recs[accountID]
	return r, ok, nil
}

func (m *memOpPasswordRepo) Save(_ context.Context, rec OpPasswordRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs[rec.AccountID] = rec
	return nil
}

// ─────────────────────────── MySQL（哈希直落，无需加密）───────────────────────────

type mysqlOpPasswordRepo struct {
	pg *MySQLStore
}

func newMysqlOpPasswordRepo(pg *MySQLStore) *mysqlOpPasswordRepo {
	return &mysqlOpPasswordRepo{pg: pg}
}

func (r *mysqlOpPasswordRepo) Get(ctx context.Context, accountID string) (OpPasswordRecord, bool, error) {
	qctx, cancel := context.WithTimeout(r.pg.ctx, 10*time.Second)
	defer cancel()
	var hash string
	err := r.pg.db.QueryRowContext(qctx,
		`SELECT pin_hash FROM op_password WHERE account_id=?`, accountID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return OpPasswordRecord{}, false, nil
	}
	if err != nil {
		return OpPasswordRecord{}, false, err
	}
	return OpPasswordRecord{AccountID: accountID, PinHash: hash}, true, nil
}

func (r *mysqlOpPasswordRepo) Save(ctx context.Context, rec OpPasswordRecord) error {
	qctx, cancel := context.WithTimeout(r.pg.ctx, 10*time.Second)
	defer cancel()
	_, err := r.pg.db.ExecContext(qctx, `
		INSERT INTO op_password (account_id, pin_hash, created_at, updated_at)
		VALUES (?,?,NOW(6),NOW(6))
		ON DUPLICATE KEY UPDATE pin_hash=VALUES(pin_hash), updated_at=NOW(6)
	`, rec.AccountID, rec.PinHash)
	return err
}

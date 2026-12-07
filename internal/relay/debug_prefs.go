package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
)

// ── 调试页工具条的个人偏好──
//
// 目前只有快捷键，但存成不透明 JSON：relay 只管收发与体积上限，键的语义归工具条
// （与 onboarding_state.checklist 同范式）。这样以后加一个开关不必再动一次库。
//
// **为什么必须落服务端**：每条调试隧道是一个独立子域，localStorage 彼此隔离——
// 在一条隧道上改的快捷键，换一条调试页就没了。按账号存、开隧道时注入带下来，才叫「记住」。

// debugPrefsMaxBytes 限偏好 JSON 体积（防灌写；它是几个快捷键字符串，1KB 绰绰有余）。
const debugPrefsMaxBytes = 1 << 10

// DebugToolbarPrefs 是一个账号的工具条偏好。
type DebugToolbarPrefs struct {
	AccountID string
	// Prefs 是不透明 JSON 对象（nil = 没设过，工具条用它自己的默认值）。
	Prefs json.RawMessage
}

// DebugPrefsRepo 是工具条偏好持久层。owner 守门在调用方。
type DebugPrefsRepo interface {
	Get(ctx context.Context, accountID string) (json.RawMessage, error)
	Put(ctx context.Context, accountID string, prefs json.RawMessage) error
}

// memDebugPrefsRepo 是无 DB（dev / 单测）时的内存兜底：链路通，重启丢。
type memDebugPrefsRepo struct {
	mu   sync.RWMutex
	rows map[string]json.RawMessage
}

func newMemDebugPrefsRepo() *memDebugPrefsRepo {
	return &memDebugPrefsRepo{rows: map[string]json.RawMessage{}}
}

func (r *memDebugPrefsRepo) Get(_ context.Context, accountID string) (json.RawMessage, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rows[accountID], nil
}

func (r *memDebugPrefsRepo) Put(_ context.Context, accountID string, prefs json.RawMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(prefs) == 0 {
		delete(r.rows, accountID)
		return nil
	}
	cp := make(json.RawMessage, len(prefs))
	copy(cp, prefs)
	r.rows[accountID] = cp
	return nil
}

// mysqlDebugPrefsRepo 是 debug_toolbar_prefs 表（迁移 0108）的持久层。
type mysqlDebugPrefsRepo struct {
	pg *MySQLStore
}

// NewMysqlDebugPrefsRepo 构建工具条偏好持久层。
func NewMysqlDebugPrefsRepo(pg *MySQLStore) *mysqlDebugPrefsRepo {
	return &mysqlDebugPrefsRepo{pg: pg}
}

var _ DebugPrefsRepo = (*mysqlDebugPrefsRepo)(nil)

func (r *mysqlDebugPrefsRepo) Get(ctx context.Context, accountID string) (json.RawMessage, error) {
	const q = `SELECT prefs FROM debug_toolbar_prefs WHERE account_id=?`
	var prefs []byte
	err := r.pg.db.QueryRowContext(ctx, q, accountID).Scan(&prefs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(prefs) == 0 {
		return nil, nil
	}
	return json.RawMessage(prefs), nil
}

func (r *mysqlDebugPrefsRepo) Put(ctx context.Context, accountID string, prefs json.RawMessage) error {
	const q = `INSERT INTO debug_toolbar_prefs (account_id, prefs, updated_at)
		VALUES (?,?,NOW(6))
		ON DUPLICATE KEY UPDATE prefs=VALUES(prefs), updated_at=NOW(6)`
	_, err := r.pg.db.ExecContext(ctx, q, accountID, jsonArg(prefs))
	return err
}

// validDebugPrefs 校验一份偏好：必须是 JSON 对象且不超上限。
// 键的语义不看——那是工具条的事；但「是不是一个对象」要看，否则存进去的东西下次注入会毒到页面。
func validDebugPrefs(raw []byte) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, true // 空 = 清除偏好
	}
	if len(raw) > debugPrefsMaxBytes {
		return nil, false
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return nil, false
	}
	return json.RawMessage(raw), true
}

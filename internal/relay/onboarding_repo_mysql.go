package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// mysqlOnboardingRepo 是 onboarding_state 表（迁移 0025）的持久层。
// 与 mysqlNotifyStore 同范式：持 *MySQLStore，短上下文逐查；owner 守门在 handler。
type mysqlOnboardingRepo struct {
	pg *MySQLStore
}

// NewMysqlOnboardingRepo 构建 MySQL 首登引导状态持久层。
func NewMysqlOnboardingRepo(pg *MySQLStore) *mysqlOnboardingRepo {
	return &mysqlOnboardingRepo{pg: pg}
}

var _ OnboardingRepo = (*mysqlOnboardingRepo)(nil)

// Get 按 account_id 取状态行；无行返回 (nil, false, nil)。
func (r *mysqlOnboardingRepo) Get(ctx context.Context, accountID string) (*OnboardingState, bool, error) {
	const q = `SELECT account_id, completed, dismissed, tour_seen, checklist FROM onboarding_state WHERE account_id=?`
	var (
		st        OnboardingState
		completed int
		dismissed int
		tourSeen  int
		checklist []byte
	)
	err := r.pg.db.QueryRowContext(ctx, q, accountID).Scan(&st.AccountID, &completed, &dismissed, &tourSeen, &checklist)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	st.Completed = completed != 0
	st.Dismissed = dismissed != 0
	st.TourSeen = tourSeen != 0
	if len(checklist) > 0 {
		st.Checklist = json.RawMessage(checklist)
	}
	return &st, true, nil
}

// Upsert 写状态行（INSERT ... ON DUPLICATE KEY UPDATE）。checklist JSON 应用层写值（建表无 JSON 默认）；
// updated_at 应用层写 NOW(6)（表无 ON UPDATE，GTID-safe）。
func (r *mysqlOnboardingRepo) Upsert(ctx context.Context, st *OnboardingState) error {
	const q = `INSERT INTO onboarding_state
		(account_id, completed, dismissed, tour_seen, checklist, updated_at)
		VALUES (?,?,?,?,?,NOW(6))
		ON DUPLICATE KEY UPDATE
		 completed=VALUES(completed), dismissed=VALUES(dismissed),
		 tour_seen=VALUES(tour_seen), checklist=VALUES(checklist), updated_at=NOW(6)`
	_, err := r.pg.db.ExecContext(ctx, q,
		st.AccountID, boolToInt(st.Completed), boolToInt(st.Dismissed), boolToInt(st.TourSeen),
		jsonArg(st.Checklist))
	return err
}

// boolToInt 把 bool 转 TINYINT(1) 写入值（与通知仓使用的 0/1 一致）。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

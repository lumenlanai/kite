package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

type mysqlAgentSayHiRepo struct {
	pg *MySQLStore
}

func NewMysqlAgentSayHiRepo(pg *MySQLStore) *mysqlAgentSayHiRepo {
	return &mysqlAgentSayHiRepo{pg: pg}
}

var _ AgentSayHiRepo = (*mysqlAgentSayHiRepo)(nil)

func (r *mysqlAgentSayHiRepo) GetConfig(ctx context.Context, accountID string) (AgentSayHiConfig, error) {
	cfg := emptyAgentSayHiConfig(accountID)
	err := r.pg.db.QueryRowContext(ctx,
		`SELECT local_time, timezone FROM agent_say_hi_schedule WHERE account_id=?`, accountID,
	).Scan(&cfg.Schedule.Time, &cfg.Schedule.Timezone)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AgentSayHiConfig{}, err
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT machine_id, agent, enabled FROM agent_say_hi_policy WHERE account_id=? ORDER BY machine_id, agent`, accountID)
	if err != nil {
		return AgentSayHiConfig{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var p AgentSayHiPolicy
		var enabled int
		if err := rows.Scan(&p.MachineID, &p.Agent, &enabled); err != nil {
			return AgentSayHiConfig{}, err
		}
		p.Enabled = enabled != 0
		cfg.Policies = append(cfg.Policies, p)
	}
	if err := rows.Err(); err != nil {
		return AgentSayHiConfig{}, err
	}
	windowRows, err := r.pg.db.QueryContext(ctx,
		`SELECT vendor, reset_at, window_minutes, observed_at FROM agent_say_hi_window WHERE account_id=? ORDER BY vendor`, accountID)
	if err != nil {
		return AgentSayHiConfig{}, err
	}
	defer windowRows.Close()
	for windowRows.Next() {
		var window AgentSayHiWindow
		if err := windowRows.Scan(&window.Vendor, &window.ResetAt, &window.WindowMinutes, &window.ObservedAt); err != nil {
			return AgentSayHiConfig{}, err
		}
		cfg.Windows = append(cfg.Windows, window)
	}
	return cfg, windowRows.Err()
}

// ReplaceConfig 以事务整体替换一个 owner 的 schedule + machine×agent 策略，避免半写和撤销项残留。
func (r *mysqlAgentSayHiRepo) ReplaceConfig(ctx context.Context, cfg *AgentSayHiConfig) error {
	if cfg == nil || cfg.AccountID == "" {
		return errors.New("agent say-hi config: account_id is required")
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if cfg.Schedule.Time == "" && cfg.Schedule.Timezone == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_say_hi_schedule WHERE account_id=?`, cfg.AccountID); err != nil {
			return err
		}
	} else {
		const upsertSchedule = `INSERT INTO agent_say_hi_schedule (account_id, local_time, timezone, updated_at)
			VALUES (?,?,?,NOW(6))
			ON DUPLICATE KEY UPDATE local_time=VALUES(local_time), timezone=VALUES(timezone), updated_at=NOW(6)`
		if _, err := tx.ExecContext(ctx, upsertSchedule, cfg.AccountID, cfg.Schedule.Time, cfg.Schedule.Timezone); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_say_hi_policy WHERE account_id=?`, cfg.AccountID); err != nil {
		return err
	}
	const insertPolicy = `INSERT INTO agent_say_hi_policy (account_id, machine_id, agent, enabled, updated_at)
		VALUES (?,?,?,?,NOW(6))`
	for _, p := range cfg.Policies {
		if _, err := tx.ExecContext(ctx, insertPolicy, cfg.AccountID, p.MachineID, p.Agent, boolToInt(p.Enabled)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *mysqlAgentSayHiRepo) DeleteMachine(ctx context.Context, accountID, machineID string) error {
	accountID = strings.TrimSpace(accountID)
	machineID = strings.TrimSpace(machineID)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) || !validMachineID(machineID) {
		return errInvalidAgentSayHiRun
	}
	_, err := r.pg.db.ExecContext(ctx,
		`DELETE FROM agent_say_hi_policy WHERE account_id=? AND machine_id=?`, accountID, machineID)
	return err
}

func (r *mysqlAgentSayHiRepo) DeleteAccount(ctx context.Context, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) {
		return errInvalidAgentSayHiRun
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// 无 FK 依赖，但仍按明细→配置顺序删；三步同一事务，避免注销后
	// 还留一半自动化状态。审计表不在本 repo，不受影响。
	for _, statement := range []string{
		`DELETE FROM agent_say_hi_run WHERE account_id=?`,
		`DELETE FROM agent_say_hi_window WHERE account_id=?`,
		`DELETE FROM agent_say_hi_policy WHERE account_id=?`,
		`DELETE FROM agent_say_hi_schedule WHERE account_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, accountID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *mysqlAgentSayHiRepo) ListEnabledConfigs(ctx context.Context) ([]AgentSayHiConfig, error) {
	const q = `SELECT p.account_id, p.machine_id, p.agent
		FROM agent_say_hi_policy p WHERE p.enabled=1
		ORDER BY p.account_id, p.machine_id, p.agent`
	rows, err := r.pg.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentSayHiConfig
	for rows.Next() {
		var account string
		var policy AgentSayHiPolicy
		if err := rows.Scan(&account, &policy.MachineID, &policy.Agent); err != nil {
			return nil, err
		}
		policy.Enabled = true
		if len(out) == 0 || out[len(out)-1].AccountID != account {
			out = append(out, AgentSayHiConfig{
				AccountID: account,
				Policies:  []AgentSayHiPolicy{},
			})
		}
		out[len(out)-1].Policies = append(out[len(out)-1].Policies, policy)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	windowRows, err := r.pg.db.QueryContext(ctx,
		`SELECT account_id, vendor, reset_at, window_minutes, observed_at FROM agent_say_hi_window ORDER BY account_id, vendor`)
	if err != nil {
		return nil, err
	}
	defer windowRows.Close()
	byAccount := make(map[string]*AgentSayHiConfig, len(out))
	for i := range out {
		byAccount[out[i].AccountID] = &out[i]
	}
	for windowRows.Next() {
		var account string
		var window AgentSayHiWindow
		if err := windowRows.Scan(&account, &window.Vendor, &window.ResetAt, &window.WindowMinutes, &window.ObservedAt); err != nil {
			return nil, err
		}
		if cfg := byAccount[account]; cfg != nil {
			cfg.Windows = append(cfg.Windows, window)
		}
	}
	return out, windowRows.Err()
}

func (r *mysqlAgentSayHiRepo) ObserveWindow(ctx context.Context, accountID string, window AgentSayHiWindow) error {
	accountID, window, err := normalizeAgentSayHiWindow(accountID, window)
	if err != nil {
		return err
	}
	_, err = r.pg.db.ExecContext(ctx, `INSERT INTO agent_say_hi_window
		(account_id, vendor, reset_at, window_minutes, observed_at, updated_at)
		VALUES (?,?,?,?,?,NOW(6))
		ON DUPLICATE KEY UPDATE
		 reset_at=IF(VALUES(observed_at)>=observed_at,VALUES(reset_at),reset_at),
		 window_minutes=IF(VALUES(observed_at)>=observed_at,VALUES(window_minutes),window_minutes),
		 observed_at=GREATEST(observed_at,VALUES(observed_at)), updated_at=NOW(6)`,
		accountID, window.Vendor, window.ResetAt, window.WindowMinutes, window.ObservedAt)
	return err
}

// ClaimRun 用主键 + request_id 唯一键原子抢占执行槽。这里必须使用普通 INSERT，并且只把
// MySQL 1062 解释为“槽已被占用”：不能用 no-op upsert + RowsAffected 判断是否插入，因为 DSN
// 开启 clientFoundRows 后，重复行的 no-op UPDATE 也可能报告 1，继而让两个 relay 都以为自己
// 赢得同一日槽并重复下发真实 provider 请求。其它 SQL 错误原样返回，不能被 INSERT IGNORE 吞掉。
func (r *mysqlAgentSayHiRepo) ClaimRun(ctx context.Context, in *AgentSayHiRun) (bool, error) {
	run, err := normalizeAgentSayHiRun(in)
	if err != nil {
		return false, err
	}
	const q = `INSERT INTO agent_say_hi_run
		(account_id, vendor, subscription_key, schedule_date, schedule_slot, request_id, machine_id, agent, status,
		 lease_until, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,NOW(6),NOW(6))`
	var lease any
	if !run.LeaseUntil.IsZero() {
		lease = run.LeaseUntil
	}
	_, err = r.pg.db.ExecContext(ctx, q,
		run.AccountID, run.Vendor, run.SubscriptionKey, run.ScheduleDate, run.ScheduledAt, run.RequestID,
		run.MachineID, run.Agent, run.Status, lease)
	if err != nil {
		var mysqlErr *mysqldriver.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *mysqlAgentSayHiRepo) GetRunByRequest(ctx context.Context, requestID string) (*AgentSayHiRun, bool, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || !textx.Bounded(requestID, maxIDLen) {
		return nil, false, errInvalidAgentSayHiRun
	}
	const q = `SELECT account_id, vendor, subscription_key, DATE_FORMAT(schedule_date,'%Y-%m-%d'), schedule_slot,
		request_id, machine_id, agent, status, lease_until, accepted_at, completed_at,
		error_code, created_at, updated_at
		FROM agent_say_hi_run WHERE request_id=?`
	var run AgentSayHiRun
	var lease, accepted, completed sql.NullTime
	err := r.pg.db.QueryRowContext(ctx, q, requestID).Scan(
		&run.AccountID, &run.Vendor, &run.SubscriptionKey, &run.ScheduleDate, &run.ScheduledAt,
		&run.RequestID, &run.MachineID, &run.Agent, &run.Status, &lease, &accepted, &completed,
		&run.ErrorCode, &run.CreatedAt, &run.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if lease.Valid {
		run.LeaseUntil = lease.Time
	}
	if accepted.Valid {
		run.AcceptedAt = accepted.Time
	}
	if completed.Valid {
		run.CompletedAt = completed.Time
	}
	return &run, true, nil
}

func (r *mysqlAgentSayHiRepo) GetLatestRun(ctx context.Context, accountID string) (*AgentSayHiRun, bool, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) {
		return nil, false, errInvalidAgentSayHiRun
	}
	const q = `SELECT account_id, vendor, subscription_key, DATE_FORMAT(schedule_date,'%Y-%m-%d'), schedule_slot,
		request_id, machine_id, agent, status, lease_until, accepted_at, completed_at,
		error_code, created_at, updated_at
		FROM agent_say_hi_run WHERE account_id=?
		ORDER BY created_at DESC, updated_at DESC, request_id DESC LIMIT 1`
	var run AgentSayHiRun
	var lease, accepted, completed sql.NullTime
	err := r.pg.db.QueryRowContext(ctx, q, accountID).Scan(
		&run.AccountID, &run.Vendor, &run.SubscriptionKey, &run.ScheduleDate, &run.ScheduledAt,
		&run.RequestID, &run.MachineID, &run.Agent, &run.Status, &lease, &accepted, &completed,
		&run.ErrorCode, &run.CreatedAt, &run.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if lease.Valid {
		run.LeaseUntil = lease.Time
	}
	if accepted.Valid {
		run.AcceptedAt = accepted.Time
	}
	if completed.Valid {
		run.CompletedAt = completed.Time
	}
	return &run, true, nil
}

func (r *mysqlAgentSayHiRepo) FinalizeRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) (bool, error) {
	requestID, status, errorCode, finishedAt, err := normalizeAgentSayHiResult(requestID, status, errorCode, finishedAt)
	if err != nil {
		return false, err
	}
	res, err := r.pg.db.ExecContext(ctx, `UPDATE agent_say_hi_run
		SET status=?, error_code=?, completed_at=?, updated_at=NOW(6)
		WHERE request_id=? AND status=?`,
		status, errorCode, finishedAt, requestID, SayHiRunClaimed)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	var exists bool
	if err := r.pg.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM agent_say_hi_run WHERE request_id=?)`, requestID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, ErrAgentSayHiRunNotFound
	}
	return false, nil // 已有终态：并发响应、lease 回收或重投不得覆盖首次结果。
}

func (r *mysqlAgentSayHiRepo) UpdateRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) error {
	_, err := r.FinalizeRunResult(ctx, requestID, status, errorCode, finishedAt)
	return err
}

func (r *mysqlAgentSayHiRepo) ExpireClaimedRuns(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		return 0, errInvalidAgentSayHiRun
	}
	res, err := r.pg.db.ExecContext(ctx, `UPDATE agent_say_hi_run
		SET status=?, error_code=?, completed_at=?, updated_at=NOW(6)
		WHERE status=? AND lease_until IS NOT NULL AND lease_until<=?`,
		SayHiRunFailed, string(wire.AgentSayHiErrorDeadlineExceeded), now, SayHiRunClaimed, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

package relay

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// delegation_mysql.go —— 委派任务一等对象的 MySQL 落库 backend。
// owner 边界由所有查询的 WHERE owner=? 保证。UpdateByReqID 据 req_id 更新终态（回投完成 / 超时）。
type mysqlDelegatedTaskStore struct {
	pg *MySQLStore
}

var _ delegatedTaskStore = (*mysqlDelegatedTaskStore)(nil)

func NewMysqlDelegatedTaskStore(pg *MySQLStore) *mysqlDelegatedTaskStore {
	return &mysqlDelegatedTaskStore{pg: pg}
}

func (s *mysqlDelegatedTaskStore) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.pg.ctx, 10*time.Second)
}

const delegatedTaskCols = `id, owner, origin_kind, origin_id, target_machine, target_agent, action, mode, summary, status, result, error, req_id, session_id, created_at, updated_at`

func scanDelegatedTask(row interface{ Scan(...any) error }) (DelegatedTask, error) {
	var t DelegatedTask
	var result sql.NullString
	if err := row.Scan(&t.ID, &t.Owner, &t.OriginKind, &t.OriginID, &t.TargetMachine, &t.TargetAgent,
		&t.Action, &t.Mode, &t.Summary, &t.Status, &result, &t.Error, &t.ReqID, &t.SessionID, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return DelegatedTask{}, err
	}
	t.Result = result.String
	return t, nil
}

func (s *mysqlDelegatedTaskStore) Add(t DelegatedTask) error {
	ctx, cancel := s.queryCtx()
	defer cancel()
	_, err := s.pg.db.ExecContext(ctx,
		`INSERT INTO delegated_task (`+delegatedTaskCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Owner, t.OriginKind, t.OriginID, t.TargetMachine, t.TargetAgent, t.Action, t.Mode,
		t.Summary, t.Status, nullStr(t.Result), t.Error, t.ReqID, t.SessionID, t.CreatedAt, t.UpdatedAt)
	return err
}

// updateDelegatedTask 读-改-写一条任务（按 whereCol=whereVal 定位），持久化 status/result/error/session_id。
func (s *mysqlDelegatedTaskStore) updateWhere(whereCol, whereVal string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	if whereVal == "" {
		return DelegatedTask{}, false, nil
	}
	ctx, cancel := s.queryCtx()
	defer cancel()
	row := s.pg.db.QueryRowContext(ctx,
		`SELECT `+delegatedTaskCols+` FROM delegated_task WHERE `+whereCol+`=? ORDER BY created_at DESC LIMIT 1`, whereVal)
	t, err := scanDelegatedTask(row)
	if err == sql.ErrNoRows {
		return DelegatedTask{}, false, nil
	}
	if err != nil {
		return DelegatedTask{}, false, err
	}
	mut(&t)
	t.UpdatedAt = time.Now()
	if _, err := s.pg.db.ExecContext(ctx,
		`UPDATE delegated_task SET status=?, result=?, error=?, session_id=?, updated_at=? WHERE id=?`,
		t.Status, nullStr(t.Result), t.Error, t.SessionID, t.UpdatedAt, t.ID); err != nil {
		return DelegatedTask{}, false, err
	}
	return t, true, nil
}

func (s *mysqlDelegatedTaskStore) UpdateByID(id string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	return s.updateWhere("id", id, mut)
}

func (s *mysqlDelegatedTaskStore) UpdateBySessionID(sessionID string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	return s.updateWhere("session_id", sessionID, mut)
}

func (s *mysqlDelegatedTaskStore) UpdateByReqID(reqID string, mut func(*DelegatedTask)) (DelegatedTask, bool, error) {
	if reqID == "" {
		return DelegatedTask{}, false, nil
	}
	ctx, cancel := s.queryCtx()
	defer cancel()
	// 取最新一条该 reqId 任务（reqId 由 UUIDv4 生成、实际唯一；ORDER 兜底多条）。
	row := s.pg.db.QueryRowContext(ctx,
		`SELECT `+delegatedTaskCols+` FROM delegated_task WHERE req_id=? ORDER BY created_at DESC LIMIT 1`, reqID)
	t, err := scanDelegatedTask(row)
	if err == sql.ErrNoRows {
		return DelegatedTask{}, false, nil
	}
	if err != nil {
		return DelegatedTask{}, false, err
	}
	mut(&t)
	t.UpdatedAt = time.Now()
	if _, err := s.pg.db.ExecContext(ctx,
		`UPDATE delegated_task SET status=?, result=?, error=?, updated_at=? WHERE id=?`,
		t.Status, nullStr(t.Result), t.Error, t.UpdatedAt, t.ID); err != nil {
		return DelegatedTask{}, false, err
	}
	return t, true, nil
}

func (s *mysqlDelegatedTaskStore) ListByOwner(owner string, limit int) ([]DelegatedTask, error) {
	if limit <= 0 {
		limit = 100
	}
	ctx, cancel := s.queryCtx()
	defer cancel()
	rows, err := s.pg.db.QueryContext(ctx,
		`SELECT `+delegatedTaskCols+` FROM delegated_task WHERE owner=? AND origin_kind<>'app' ORDER BY created_at DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DelegatedTask
	for rows.Next() {
		t, err := scanDelegatedTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *mysqlDelegatedTaskStore) ListRunningByOriginKind(kind string, limit int) ([]DelegatedTask, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	ctx, cancel := s.queryCtx()
	defer cancel()
	rows, err := s.pg.db.QueryContext(ctx,
		`SELECT `+delegatedTaskCols+` FROM delegated_task WHERE origin_kind=? AND status=? ORDER BY created_at DESC LIMIT ?`,
		kind, DelegationRunning, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DelegatedTask
	for rows.Next() {
		t, err := scanDelegatedTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListByOwnerFiltered 分页 + 关键字 + 状态筛（[F 批]）：动态 WHERE，COUNT(*) 取匹配总数供前端算页数，
// LIMIT/OFFSET 取当前页。关键字对 summary/result/target_machine/target_agent 做大小写不敏感 LIKE
// （与 mem 的 matchesDelegationQuery 语义对齐）。owner=? 恒在，租户边界不因过滤而破。
func (s *mysqlDelegatedTaskStore) ListByOwnerFiltered(owner string, q delegationQuery) ([]DelegatedTask, int, error) {
	ctx, cancel := s.queryCtx()
	defer cancel()

	where := "owner=? AND origin_kind<>'app'"
	args := []any{owner}
	if q.Status != "" {
		where += " AND status=?"
		args = append(args, q.Status)
	}
	if text := strings.TrimSpace(q.Text); text != "" {
		// LIKE 通配转义（\ % _），大小写不敏感靠列 collation（utf8mb4_*_ci，默认）；四列任一命中即算匹配。
		like := "%" + escapeLike(text) + "%"
		where += " AND (LOWER(summary) LIKE LOWER(?) ESCAPE '\\\\' OR LOWER(COALESCE(result,'')) LIKE LOWER(?) ESCAPE '\\\\'" +
			" OR LOWER(target_machine) LIKE LOWER(?) ESCAPE '\\\\' OR LOWER(target_agent) LIKE LOWER(?) ESCAPE '\\\\')"
		args = append(args, like, like, like, like)
	}

	var total int
	if err := s.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM delegated_task WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 || q.Offset >= total {
		return nil, total, nil
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	pageArgs := append(append([]any{}, args...), limit, q.Offset)
	rows, err := s.pg.db.QueryContext(ctx,
		`SELECT `+delegatedTaskCols+` FROM delegated_task WHERE `+where+` ORDER BY created_at DESC LIMIT ? OFFSET ?`, pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []DelegatedTask
	for rows.Next() {
		t, err := scanDelegatedTask(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// escapeLike 转义 LIKE 通配元字符（\ % _），使关键字里的这些字符按字面匹配（配合 ESCAPE '\'）。
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (s *mysqlDelegatedTaskStore) Get(owner, id string) (DelegatedTask, bool, error) {
	ctx, cancel := s.queryCtx()
	defer cancel()
	row := s.pg.db.QueryRowContext(ctx,
		`SELECT `+delegatedTaskCols+` FROM delegated_task WHERE owner=? AND id=?`, owner, id)
	t, err := scanDelegatedTask(row)
	if err == sql.ErrNoRows {
		return DelegatedTask{}, false, nil
	}
	if err != nil {
		return DelegatedTask{}, false, err
	}
	return t, true, nil
}

func (s *mysqlDelegatedTaskStore) DeleteTerminal(owner, id string) (bool, bool, error) {
	ctx, cancel := s.queryCtx()
	defer cancel()
	var status string
	err := s.pg.db.QueryRowContext(ctx,
		`SELECT status FROM delegated_task WHERE owner=? AND id=?`, owner, id).Scan(&status)
	if err == sql.ErrNoRows {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !isDelegationTerminal(status) {
		return false, true, nil
	}
	res, err := s.pg.db.ExecContext(ctx,
		`DELETE FROM delegated_task WHERE owner=? AND id=? AND status IN (?,?,?)`,
		owner, id, DelegationDone, DelegationFailed, DelegationCancelled)
	if err != nil {
		return false, true, err
	}
	n, err := res.RowsAffected()
	return n > 0, true, err
}

func (s *mysqlDelegatedTaskStore) DeleteAllTerminal(owner string) (int, error) {
	ctx, cancel := s.queryCtx()
	defer cancel()
	res, err := s.pg.db.ExecContext(ctx,
		`DELETE FROM delegated_task WHERE owner=? AND status IN (?,?,?)`,
		owner, DelegationDone, DelegationFailed, DelegationCancelled)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// nullStr 把空串映射为 NULL（result 列可空）。
func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *mysqlDelegatedTaskStore) ListRunningByOriginKindAfter(ctx context.Context, kind, afterID string, limit int) ([]DelegatedTask, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+delegatedTaskCols+` FROM delegated_task WHERE origin_kind=? AND status=? AND id>? ORDER BY id ASC LIMIT ?`, kind, DelegationRunning, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DelegatedTask
	for rows.Next() {
		task, err := scanDelegatedTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	return out, rows.Err()
}

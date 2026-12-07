package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
)

// mysqlWorkflowRepo 是 workflowRepo 的 MySQL 实现（迁移 0116）。
type mysqlWorkflowRepo struct {
	pg *MySQLStore
}

func NewMysqlWorkflowRepo(pg *MySQLStore) *mysqlWorkflowRepo { return &mysqlWorkflowRepo{pg: pg} }

var _ workflowRepo = (*mysqlWorkflowRepo)(nil)

func (r *mysqlWorkflowRepo) CreateRun(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	canonicalWorkflowRun(&run)
	run.Version = 1
	doc, err := json.Marshal(run)
	if err != nil {
		return WorkflowRun{}, err
	}
	_, err = r.pg.db.ExecContext(ctx,
		`INSERT INTO workflow_runs (run_id, owner, status, doc, version, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
		run.ID, run.Owner, run.Status, string(doc), run.Version, run.CreatedAt.UTC(), run.UpdatedAt.UTC())
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
		return WorkflowRun{}, errWorkflowConflict
	}
	if err != nil {
		return WorkflowRun{}, err
	}
	return run, nil
}

func decodeWorkflowRun(owner string, doc []byte, version uint64) (WorkflowRun, error) {
	var run WorkflowRun
	if err := json.Unmarshal(doc, &run); err != nil {
		return WorkflowRun{}, fmt.Errorf("decode workflow run: %w", err)
	}
	run.Owner, run.Version = owner, version
	return run, nil
}

func (r *mysqlWorkflowRepo) GetRun(ctx context.Context, owner, id string) (WorkflowRun, bool, error) {
	var doc []byte
	var version uint64
	err := r.pg.db.QueryRowContext(ctx,
		`SELECT doc, version FROM workflow_runs WHERE run_id=? AND owner=?`, id, owner,
	).Scan(&doc, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkflowRun{}, false, nil
	}
	if err != nil {
		return WorkflowRun{}, false, err
	}
	run, err := decodeWorkflowRun(owner, doc, version)
	return run, err == nil, err
}

// ListRuns：旧形态 {runs} 的取数，🗑 与旧形态一起删（见 workflowRepo.ListRuns）。
func (r *mysqlWorkflowRepo) ListRuns(ctx context.Context, owner string, limit int) ([]WorkflowRunSummary, error) {
	if limit <= 0 || limit > workflowListLimit {
		limit = workflowListLimit
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT doc, version FROM workflow_runs WHERE owner=? ORDER BY updated_at DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowRunSummary, 0)
	for rows.Next() {
		var doc []byte
		var version uint64
		if err := rows.Scan(&doc, &version); err != nil {
			return nil, err
		}
		run, err := decodeWorkflowRun(owner, doc, version)
		if err != nil {
			return nil, err
		}
		out = append(out, run.summary())
	}
	return out, rows.Err()
}

// 行动列表按页取（S2-2·懒加载 PR5）：
//   - 没到终态的是少数：走 idx_workflow_runs_status 的范围（全站没结束的行动本来就不多，relay 启动续跑也是这么读的），再按更新时间排；
//   - 到了终态的走 idx_workflow_runs_owner (owner, updated_at) 升序索引同向倒扫：ORDER BY updated_at DESC, run_id DESC，
//     游标条件同序。不要为它另建倒序索引（mysql:8.0.13 在倒序索引上读 OR 形式的游标条件会丢并列行，见 cursor-pagination.md）。
//   - 两档都写死 FORCE INDEX：mysql:8.0.13 上 EXPLAIN 实测，带游标的那条会被优化器选成全表扫描 + filesort（type=ALL），
//     数据一多代价随行动总数增长；写死后才是确定的索引读。
const (
	// 停下来等人的：owner + 两个等人状态，走 idx_workflow_runs_status（全站等人的本来就少）。
	workflowRunsWaitingSQL = `SELECT doc, version, updated_at FROM workflow_runs FORCE INDEX (idx_workflow_runs_status)
		WHERE owner=? AND status IN (?,?) ORDER BY updated_at DESC, run_id DESC LIMIT ?`
	workflowRunsOpenSQL = `SELECT doc, version, updated_at FROM workflow_runs FORCE INDEX (idx_workflow_runs_status)
		WHERE owner=? AND status NOT IN (?,?,?) ORDER BY updated_at DESC, run_id DESC LIMIT ?`
	workflowRunsEndedSQL = `SELECT doc, version, updated_at FROM workflow_runs FORCE INDEX (idx_workflow_runs_owner)
		WHERE owner=? AND status IN (?,?,?) ORDER BY updated_at DESC, run_id DESC LIMIT ?`
	workflowRunsEndedAfterSQL = `SELECT doc, version, updated_at FROM workflow_runs FORCE INDEX (idx_workflow_runs_owner)
		WHERE owner=? AND status IN (?,?,?) AND (updated_at < ? OR (updated_at = ? AND run_id < ?))
		ORDER BY updated_at DESC, run_id DESC LIMIT ?`
)

// workflowRunsPageQuery 生成翻页 SQL 与参数（测试对同一份 SQL 做 EXPLAIN）。
func workflowRunsPageQuery(owner string, q WorkflowPageQuery) (string, []any) {
	limit := clampWorkflowPageLimit(q) + 1
	terminal := []any{WorkflowStatusCompleted, WorkflowStatusFailed, WorkflowStatusCancelled}
	args := append([]any{owner}, terminal...)
	switch {
	case !q.Ended:
		return workflowRunsOpenSQL, append(args, limit)
	case q.After == nil:
		return workflowRunsEndedSQL, append(args, limit)
	}
	at := time.UnixMicro(q.After.Key).UTC()
	return workflowRunsEndedAfterSQL, append(args, at, at, q.After.ID, limit)
}

func (r *mysqlWorkflowRepo) ListRunsPage(ctx context.Context, owner string, q WorkflowPageQuery) ([]WorkflowRunSummary, error) {
	query, args := workflowRunsPageQuery(owner, q)
	return r.queryRunSummaries(ctx, owner, query, args...)
}

// ListWaitingRuns 见 workflowRepo.ListWaitingRuns。
func (r *mysqlWorkflowRepo) ListWaitingRuns(ctx context.Context, owner string) ([]WorkflowRunSummary, error) {
	return r.queryRunSummaries(ctx, owner, workflowRunsWaitingSQL, owner, WorkflowStatusAwaitingApproval, WorkflowStatusWaitingUser, workflowWaitingMax)
}

// queryRunSummaries 读 (doc, version, updated_at) 三列并把行动的更新时间换成**列里的值**：游标键必须与 ORDER BY / 游标条件
// 作用的是同一个值。新写入的行文档与列本就一致（写入前已截到微秒），这里兜的是此前写入的存量行——文档里带纳秒、
// 列被四舍五入，用文档的时间当游标会在并列处丢行。
func (r *mysqlWorkflowRepo) queryRunSummaries(ctx context.Context, owner, query string, args ...any) ([]WorkflowRunSummary, error) {
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowRunSummary, 0)
	for rows.Next() {
		var doc []byte
		var version uint64
		var updatedAt time.Time
		if err := rows.Scan(&doc, &version, &updatedAt); err != nil {
			return nil, err
		}
		run, err := decodeWorkflowRun(owner, doc, version)
		if err != nil {
			return nil, err
		}
		summary := run.summary()
		summary.UpdatedAt = updatedAt.UTC()
		out = append(out, summary)
	}
	return out, rows.Err()
}

func (r *mysqlWorkflowRepo) UpdateRun(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	expected := run.Version
	canonicalWorkflowRun(&run)
	run.Version = expected + 1
	doc, err := json.Marshal(run)
	if err != nil {
		return WorkflowRun{}, err
	}
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE workflow_runs SET status=?, doc=?, version=?, updated_at=? WHERE run_id=? AND owner=? AND version=?`,
		run.Status, string(doc), run.Version, run.UpdatedAt.UTC(), run.ID, run.Owner, expected)
	if err != nil {
		return WorkflowRun{}, err
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		var exists int
		if scanErr := r.pg.db.QueryRowContext(ctx,
			`SELECT 1 FROM workflow_runs WHERE run_id=? AND owner=?`, run.ID, run.Owner).Scan(&exists); errors.Is(scanErr, sql.ErrNoRows) {
			return WorkflowRun{}, errWorkflowNotFound
		}
		return WorkflowRun{}, errWorkflowConflict
	}
	return run, nil
}

func (r *mysqlWorkflowRepo) ListUnfinishedRuns(ctx context.Context) ([]WorkflowRun, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT owner, doc, version FROM workflow_runs WHERE status NOT IN (?,?,?)`,
		WorkflowStatusCompleted, WorkflowStatusFailed, WorkflowStatusCancelled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowRun, 0)
	for rows.Next() {
		var owner string
		var doc []byte
		var version uint64
		if err := rows.Scan(&owner, &doc, &version); err != nil {
			return nil, err
		}
		run, err := decodeWorkflowRun(owner, doc, version)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (r *mysqlWorkflowRepo) AppendEvent(ctx context.Context, owner, runID string, event WorkflowEvent) (WorkflowEvent, error) {
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	data := event.Data
	if data == nil {
		data = map[string]string{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return WorkflowEvent{}, err
	}
	// 引擎与接口可能同时追加：序号撞了就重取一次。
	for attempt := 0; attempt < 5; attempt++ {
		var next int64
		if err := r.pg.db.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq),0)+1 FROM workflow_events WHERE run_id=?`, runID).Scan(&next); err != nil {
			return WorkflowEvent{}, err
		}
		_, err = r.pg.db.ExecContext(ctx,
			`INSERT INTO workflow_events (run_id, seq, owner, at, kind, data) VALUES (?,?,?,?,?,?)`,
			runID, next, owner, event.At.UTC(), event.Kind, string(raw))
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			continue
		}
		if err != nil {
			return WorkflowEvent{}, err
		}
		event.Seq = next
		return event, nil
	}
	return WorkflowEvent{}, errWorkflowConflict
}

func (r *mysqlWorkflowRepo) ListEvents(ctx context.Context, owner, runID string, limit int) ([]WorkflowEvent, error) {
	if limit <= 0 || limit > workflowEventsLimit {
		limit = workflowEventsLimit
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT seq, at, kind, data FROM (
		   SELECT seq, at, kind, data FROM workflow_events WHERE run_id=? AND owner=? ORDER BY seq DESC LIMIT ?
		 ) recent ORDER BY seq`, runID, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowEvent, 0)
	for rows.Next() {
		var event WorkflowEvent
		var raw []byte
		if err := rows.Scan(&event.Seq, &event.At, &event.Kind, &raw); err != nil {
			return nil, err
		}
		event.At = event.At.UTC()
		if err := json.Unmarshal(raw, &event.Data); err != nil {
			return nil, err
		}
		if len(event.Data) == 0 {
			event.Data = nil
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func (r *mysqlWorkflowRepo) PutPlan(ctx context.Context, owner, runID string, plan WorkflowPlan) error {
	doc, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	// 同一版重放（续跑）：保留第一次写下的那一份。
	_, err = r.pg.db.ExecContext(ctx,
		`INSERT IGNORE INTO workflow_plans (run_id, revision, owner, doc, created_at) VALUES (?,?,?,?,?)`,
		runID, plan.Revision, owner, string(doc), plan.CreatedAt.UTC())
	return err
}

func (r *mysqlWorkflowRepo) ListPlans(ctx context.Context, owner, runID string) ([]WorkflowPlan, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT doc FROM workflow_plans WHERE run_id=? AND owner=? ORDER BY revision`, runID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowPlan, 0)
	for rows.Next() {
		var doc []byte
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var plan WorkflowPlan
		if err := json.Unmarshal(doc, &plan); err != nil {
			return nil, err
		}
		out = append(out, plan)
	}
	return out, rows.Err()
}

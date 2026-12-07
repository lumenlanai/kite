package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// lane_git_store.go —— 协理路的 GitHub 观测（DK1 C 段，迁移 0250 `agent_lane_git`）。
//
// 观测结果只由 lane.git.poll 写；看板与事件读同一行。CAS 走 rev：轮询器拿到的行没变化
// （别处刚写过）时整轮放弃这一路，下一次再读——观测宁可晚一轮，也不覆盖别人刚写的事实。

const (
	laneGitEventPushed = "pushed"
	laneGitEventCI     = "ci"

	laneGitInBatchYes     = "yes"
	laneGitInBatchNo      = "no"
	laneGitInBatchUnknown = "unknown"
	laneGitInBatchNA      = "na"

	laneGitCIStateNone      = "none"
	laneGitCIStatePending   = "pending"
	laneGitCIStateSuccess   = "success"
	laneGitCIStateFailure   = "failure"
	laneGitCIStateCancelled = "cancelled"

	laneGitPRStateOpen   = "open"
	laneGitPRStateDraft  = "draft"
	laneGitPRStateMerged = "merged"
	laneGitPRStateClosed = "closed"
)

// laneGitRow 是一路在某仓某分支上的最近一次观测。
type laneGitRow struct {
	Owner    string
	TaskID   string
	LaneKey  string
	Repo     string
	Branch   string
	HeadSHA  string
	HeadSeen time.Time
	// HeadCommittedAt 是头提交自己的提交时间（不是观测时间）。
	HeadCommittedAt time.Time
	RevertCheck     bool
	PRNumber        int
	PRState         string
	CISHA           string
	CIState         string
	CIJSON          []byte
	Checks          []wireBatchBoardCheckJSON
	InBatch         string
	BatchHeadSHA    string
	ETagRef         string
	ETagCI          string
	ETagPR          string
	LastPollAt      time.Time
	LastError       string
	PendingPushed   *laneGitPending
	PendingCI       *laneGitPending
	HasPending      bool
	Rev             int64
}

// R1: each slot retains its event identity across crashes and force-push restore.
// The CI slot is reserved when a head changes and sent only after CI concludes.
type laneGitPending struct {
	Head          string    `json:"head"`
	PreviousHead  string    `json:"previousHead"`
	SourceEventID string    `json:"sourceEventId"`
	At            time.Time `json:"at"`
}

func (r laneGitRow) hasPending() bool { return r.PendingPushed != nil || r.PendingCI != nil }
func laneGitPendingJSON(p *laneGitPending) any {
	if p == nil {
		return nil
	}
	b, _ := json.Marshal(p)
	return b
}
func laneGitClearSlot(row *laneGitRow, kind string) {
	if kind == laneGitEventPushed {
		row.PendingPushed = nil
	} else if kind == laneGitEventCI {
		row.PendingCI = nil
	}
	row.HasPending = row.hasPending()
}

// wireBatchBoardCheckJSON 是 ci_json 的存储形态；看板与事件都从它生成。
type wireBatchBoardCheckJSON struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"url,omitempty"`
}

type laneGitStore interface {
	// Upsert 登记（或更新）一路的仓库与分支；仓库或分支变了就把观测结果清零。
	Upsert(ctx context.Context, row laneGitRow) error
	Delete(ctx context.Context, taskID, laneKey string) error
	Get(ctx context.Context, taskID, laneKey string) (laneGitRow, bool, error)
	List(ctx context.Context, limit int) ([]laneGitRow, error)
	ListPending(ctx context.Context, limit int) ([]laneGitRow, error)
	// SaveCAS atomically stores both slots and their indexed has_pending flag.
	SaveCAS(ctx context.Context, row laneGitRow) (bool, error)
	// ClearEvent clears only the delivered slot at the observed revision.
	ClearEvent(ctx context.Context, row laneGitRow, kind string) (bool, error)
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

type memLaneGitStore struct {
	mu   sync.Mutex
	rows map[string]laneGitRow
}

func newMemLaneGitStore() *memLaneGitStore {
	return &memLaneGitStore{rows: map[string]laneGitRow{}}
}

func laneGitMemKey(taskID, laneKey string) string { return taskID + "\x00" + laneKey }

func (s *memLaneGitStore) Upsert(_ context.Context, row laneGitRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := laneGitMemKey(row.TaskID, row.LaneKey)
	old, ok := s.rows[key]
	if ok && (old.Repo != row.Repo || old.Branch != row.Branch) {
		row = laneGitRow{Owner: row.Owner, TaskID: row.TaskID, LaneKey: row.LaneKey, Repo: row.Repo, Branch: row.Branch, CIState: laneGitCIStateNone, InBatch: laneGitInBatchUnknown, Rev: old.Rev + 1}
		s.rows[key] = row
		return nil
	}
	if !ok {
		if row.Rev == 0 {
			row.Rev = 1
		}
		if row.CIState == "" {
			row.CIState = laneGitCIStateNone
		}
		if row.InBatch == "" {
			row.InBatch = laneGitInBatchUnknown
		}
		s.rows[key] = row
		return nil
	}
	old.Owner, old.Repo, old.Branch = row.Owner, row.Repo, row.Branch
	s.rows[key] = old
	return nil
}

func (s *memLaneGitStore) Delete(_ context.Context, taskID, laneKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, laneGitMemKey(taskID, laneKey))
	return nil
}

func (s *memLaneGitStore) Get(_ context.Context, taskID, laneKey string) (laneGitRow, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[laneGitMemKey(taskID, laneKey)]
	return row, ok, nil
}

func (s *memLaneGitStore) List(_ context.Context, limit int) ([]laneGitRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]laneGitRow, 0, len(s.rows))
	for _, row := range s.rows {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastPollAt.Equal(out[j].LastPollAt) {
			return laneGitMemKey(out[i].TaskID, out[i].LaneKey) < laneGitMemKey(out[j].TaskID, out[j].LaneKey)
		}
		return out[i].LastPollAt.Before(out[j].LastPollAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memLaneGitStore) SaveCAS(_ context.Context, row laneGitRow) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := laneGitMemKey(row.TaskID, row.LaneKey)
	old, ok := s.rows[key]
	if !ok || old.Rev != row.Rev || old.Repo != row.Repo || old.Branch != row.Branch {
		return false, nil
	}
	row.Rev = old.Rev + 1
	row.HasPending = row.hasPending()
	s.rows[key] = row
	return true, nil
}

func (s *memLaneGitStore) ListPending(ctx context.Context, limit int) ([]laneGitRow, error) {
	rows, err := s.List(ctx, 0)
	if err != nil {
		return nil, err
	}
	out := make([]laneGitRow, 0)
	for _, row := range rows {
		if row.hasPending() {
			out = append(out, row)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (s *memLaneGitStore) ClearEvent(_ context.Context, row laneGitRow, kind string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := laneGitMemKey(row.TaskID, row.LaneKey)
	old, ok := s.rows[key]
	if !ok || old.Rev != row.Rev || old.Repo != row.Repo || old.Branch != row.Branch {
		return false, nil
	}
	if kind == laneGitEventPushed && old.PendingPushed == nil || kind == laneGitEventCI && old.PendingCI == nil {
		return false, nil
	}
	laneGitClearSlot(&old, kind)
	old.Rev++
	s.rows[key] = old
	return true, nil
}

// ── MySQL 实现 ─────────────────────────────────────────────────────────────

type mysqlLaneGitStore struct{ pg *MySQLStore }

func newMysqlLaneGitStore(pg *MySQLStore) *mysqlLaneGitStore { return &mysqlLaneGitStore{pg: pg} }

func (s *mysqlLaneGitStore) Upsert(ctx context.Context, row laneGitRow) error {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Registration and reset commit together; a poller cannot save an old head in the new branch.
	if _, err = tx.ExecContext(ctx, `UPDATE agent_lane_git SET rev=rev+1, head_sha=NULL, head_seen_at=NULL, head_committed_at=NULL, revert_check=0, pr_number=NULL, pr_state='', ci_sha=NULL, ci_state='none', ci_json=NULL, in_batch='unknown', batch_head_sha=NULL, etag_ref='', etag_ci='', etag_pr='', last_error=NULL, pending_pushed=NULL, pending_ci=NULL, has_pending=0 WHERE task_id=? AND lane_key=? AND (repo<>? OR branch<>?)`, row.TaskID, row.LaneKey, row.Repo, row.Branch); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_lane_git(owner,task_id,lane_key,repo,branch,ci_state,in_batch,rev) VALUES(?,?,?,?,?,'none','unknown',1) ON DUPLICATE KEY UPDATE owner=VALUES(owner), repo=VALUES(repo), branch=VALUES(branch), rev=rev+1`, row.Owner, row.TaskID, row.LaneKey, row.Repo, row.Branch)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *mysqlLaneGitStore) Delete(ctx context.Context, taskID, laneKey string) error {
	_, err := s.pg.db.ExecContext(ctx, `DELETE FROM agent_lane_git WHERE task_id=? AND lane_key=?`, taskID, laneKey)
	return err
}

func (s *mysqlLaneGitStore) Get(ctx context.Context, taskID, laneKey string) (laneGitRow, bool, error) {
	rows, err := s.pg.db.QueryContext(ctx, laneGitSelect+` WHERE task_id=? AND lane_key=?`, taskID, laneKey)
	if err != nil {
		return laneGitRow{}, false, err
	}
	out, err := scanLaneGitRows(rows)
	if err != nil || len(out) == 0 {
		return laneGitRow{}, false, err
	}
	return out[0], true, nil
}

func (s *mysqlLaneGitStore) List(ctx context.Context, limit int) ([]laneGitRow, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.pg.db.QueryContext(ctx, laneGitSelect+` ORDER BY last_poll_at IS NOT NULL, last_poll_at LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanLaneGitRows(rows)
}

const laneGitSelect = `SELECT owner,task_id,lane_key,repo,branch,COALESCE(head_sha,''),head_seen_at,head_committed_at,revert_check,COALESCE(pr_number,0),pr_state,COALESCE(ci_sha,''),ci_state,COALESCE(ci_json,'null'),in_batch,COALESCE(batch_head_sha,''),etag_ref,etag_ci,etag_pr,last_poll_at,COALESCE(last_error,''),pending_pushed,pending_ci,has_pending,rev FROM agent_lane_git`

func scanLaneGitRows(rows *sql.Rows) ([]laneGitRow, error) {
	defer func() { _ = rows.Close() }()
	var out []laneGitRow
	for rows.Next() {
		var (
			row                      laneGitRow
			headSeen, headCommit     sql.NullTime
			lastPoll                 sql.NullTime
			revert                   bool
			ciJSON                   []byte
			pendingPushed, pendingCI []byte
		)
		if err := rows.Scan(&row.Owner, &row.TaskID, &row.LaneKey, &row.Repo, &row.Branch, &row.HeadSHA, &headSeen, &headCommit, &revert, &row.PRNumber, &row.PRState, &row.CISHA, &row.CIState, &ciJSON, &row.InBatch, &row.BatchHeadSHA, &row.ETagRef, &row.ETagCI, &row.ETagPR, &lastPoll, &row.LastError, &pendingPushed, &pendingCI, &row.HasPending, &row.Rev); err != nil {
			return nil, err
		}
		if headSeen.Valid {
			row.HeadSeen = headSeen.Time
		}
		if headCommit.Valid {
			row.HeadCommittedAt = headCommit.Time
		}
		if lastPoll.Valid {
			row.LastPollAt = lastPoll.Time
		}
		row.RevertCheck = revert
		if len(ciJSON) > 0 && string(ciJSON) != "null" {
			row.CIJSON = ciJSON
			var checks []wireBatchBoardCheckJSON
			if json.Unmarshal(ciJSON, &checks) == nil {
				row.Checks = checks
			}
		}
		if len(pendingPushed) > 0 && string(pendingPushed) != "null" {
			if err := json.Unmarshal(pendingPushed, &row.PendingPushed); err != nil {
				return nil, err
			}
		}
		if len(pendingCI) > 0 && string(pendingCI) != "null" {
			if err := json.Unmarshal(pendingCI, &row.PendingCI); err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *mysqlLaneGitStore) SaveCAS(ctx context.Context, row laneGitRow) (bool, error) {
	ciJSON := row.CIJSON
	if len(ciJSON) == 0 {
		ciJSON = []byte("null")
	}
	res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_lane_git SET head_sha=?, head_seen_at=?, head_committed_at=?, revert_check=?, pr_number=?, pr_state=?, ci_sha=?, ci_state=?, ci_json=?, in_batch=?, batch_head_sha=?, etag_ref=?, etag_ci=?, etag_pr=?, last_poll_at=?, last_error=?, pending_pushed=?, pending_ci=?, has_pending=?, rev=rev+1 WHERE task_id=? AND lane_key=? AND rev=? AND repo=? AND branch=?`,
		laneGitNullStr(row.HeadSHA), laneGitNullTime(row.HeadSeen), laneGitNullTime(row.HeadCommittedAt), row.RevertCheck, laneGitNullInt(row.PRNumber), row.PRState, laneGitNullStr(row.CISHA), row.CIState, ciJSON, row.InBatch, laneGitNullStr(row.BatchHeadSHA), row.ETagRef, row.ETagCI, row.ETagPR, laneGitNullTime(row.LastPollAt), laneGitNullStr(row.LastError), laneGitPendingJSON(row.PendingPushed), laneGitPendingJSON(row.PendingCI), row.hasPending(), row.TaskID, row.LaneKey, row.Rev, row.Repo, row.Branch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *mysqlLaneGitStore) ListPending(ctx context.Context, limit int) ([]laneGitRow, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.pg.db.QueryContext(ctx, laneGitSelect+` WHERE has_pending=1 ORDER BY last_poll_at LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanLaneGitRows(rows)
}
func (s *mysqlLaneGitStore) ClearEvent(ctx context.Context, row laneGitRow, kind string) (bool, error) {
	column, other := "pending_pushed", "pending_ci"
	if kind == laneGitEventCI {
		column, other = other, column
	} else if kind != laneGitEventPushed {
		return false, nil
	}
	res, err := s.pg.db.ExecContext(ctx, `UPDATE agent_lane_git SET `+column+`=NULL, has_pending=(`+other+` IS NOT NULL), rev=rev+1 WHERE task_id=? AND lane_key=? AND rev=? AND repo=? AND branch=? AND `+column+` IS NOT NULL`, row.TaskID, row.LaneKey, row.Rev, row.Repo, row.Branch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func laneGitNullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func laneGitNullTime(v time.Time) any {
	if v.IsZero() {
		return nil
	}
	return v
}

func laneGitNullInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

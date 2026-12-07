package relay

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// action_codename_store.go —— 代号行动在 agent_tasks 上的持久操作（牵线 J1）。
//
// 并发合同：
//   - 代号唯一性只由 agent_task_codenames 的主键 (owner, codename_key) 说了算，占用 / 改名 / 释放都在一个事务里；
//   - 档案写入按本次触及的对象核对；dossier_rev 只作变更游标；
//   - 状态迁移按「当前状态 ∈ From」加「当前主对话 = ExpectedMain」一条 UPDATE 完成，别处先改了就 changed=false。

// DossierMetaPatch 是对档案头部字段的一次修改；nil = 不动。
type DossierMetaPatch struct {
	Log            *ActionLogEntry
	GovernanceJSON *string
	Brief          *string
	GoalDocPath    *string
	LaunchJSON     *string
}

// TaskTransition 是一次行动状态迁移（CAS）。
type TaskTransition = ext.TaskTransition

type codenameTaskStore interface {
	// CreateCodenameTask 占住代号并写入任务。草稿同时核对账号草稿上限（actionDraftLimit）。
	// 代号被占用回 codenameTakenError（带占用它的行动编号）。
	CreateCodenameTask(ctx context.Context, t AgentTask) (AgentTask, error)
	// FindTaskByCodename 按规范化键找行动：现用代号，或 30 天内的旧代号（viaAlias=true）。已删除的草稿不算找到。
	FindTaskByCodename(ctx context.Context, owner, key string, now time.Time) (t AgentTask, viaAlias, found bool, err error)
	// TransitionTask 做一次状态迁移；changed=false 表示别处先改了（返回现状）。
	TransitionTask(ctx context.Context, owner, id string, tr TaskTransition) (AgentTask, bool, error)
	// MarkUnhostedReminded 记下「没人主持」24 小时提醒已发；只有第一次返回 true。
	MarkUnhostedReminded(ctx context.Context, owner, id string, at time.Time) (bool, error)
	// AdvanceNoticeCursor 把成员事件游标只增不减地推进。
	AdvanceNoticeCursor(ctx context.Context, owner, id string, cursor uint64) error
	// DeleteDraft 软删除一条草稿（只有 draft 态可以）；代号保留 30 天。
	DeleteDraft(ctx context.Context, owner, id string, now time.Time) (AgentTask, bool, error)
	// ListCodenameTasks 列出 owner 全部带代号的行动（含草稿，不含已删除）。
	ListCodenameTasks(ctx context.Context, owner string) ([]AgentTask, error)
	// RenamePlainTask 改普通行动（无代号）的标题。CAS 在 expectedTitle 上：标题已被别处改过、或这条行动已补了代号，回 errDossierConflict 并带回现状。
	RenamePlainTask(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (AgentTask, error)
	// PromoteToCodename 给普通行动补代号，升级为代号行动：会话与主持不动，行动编号不变。
	// CAS 在 expectedTitle 上；代号被占用回 codenameTakenError；已经有代号（别处先补了）回 errDossierConflict。
	PromoteToCodename(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (AgentTask, error)
}

// CodenamePromotion 是补代号时要落下的东西。生命周期状态由存储按此刻的结束 / 主持情况决定（事务内读，避免和结束并发时写错）。
type CodenamePromotion struct {
	Display string
	Key     string
	Brief   string // 一句话简介；可空
	At      time.Time
}

// promotedState 是普通行动升级时的初始生命周期状态：已结束就是 ended，没有主对话是 unhosted，其余 active。
func promotedState(ended bool, mainSessionID string) string {
	switch {
	case ended:
		return actionStateEnded
	case mainSessionID == "":
		return actionStateUnhosted
	}
	return actionStateActive
}

func stateIn(state string, from []string) bool {
	for _, s := range from {
		if s == state {
			return true
		}
	}
	return false
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

type memCodenameRow struct {
	taskID    string
	display   string
	alias     bool
	expiresAt time.Time
}

func codenameMapKey(owner, key string) string { return owner + "\x00" + key }

func (s *memAgentTaskStore) reserveLocked(owner, key, display, taskID string, now time.Time) error {
	if s.codenames == nil {
		s.codenames = map[string]memCodenameRow{}
	}
	k := codenameMapKey(owner, key)
	if row, ok := s.codenames[k]; ok {
		switch {
		case row.taskID == taskID:
		case row.alias && now.After(row.expiresAt):
		default:
			return codenameTakenError{TaskID: row.taskID}
		}
	}
	s.codenames[k] = memCodenameRow{taskID: taskID, display: display}
	return nil
}

func (s *memAgentTaskStore) CreateCodenameTask(ctx context.Context, t AgentTask) (AgentTask, error) {
	return s.createCodenameTaskCA2(ctx, t)
}

func (s *memAgentTaskStore) FindTaskByCodename(_ context.Context, owner, key string, now time.Time) (AgentTask, bool, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.codenames[codenameMapKey(owner, key)]
	if !ok || (row.alias && now.After(row.expiresAt)) {
		return AgentTask{}, false, false, nil
	}
	t, ok := s.tasks[row.taskID]
	if !ok || t.Owner != owner || t.DeletedAt != nil {
		return AgentTask{}, false, false, nil
	}
	return t, row.alias, true, nil
}

func (s *memAgentTaskStore) TransitionTask(ctx context.Context, owner, id string, tr TaskTransition) (AgentTask, bool, error) {
	return s.transitionTaskCA2(ctx, owner, id, tr)
}

func (s *memAgentTaskStore) MarkUnhostedReminded(ctx context.Context, owner, id string, at time.Time) (bool, error) {
	return s.markUnhostedRemindedCA2(ctx, owner, id, at)
}

func (s *memAgentTaskStore) AdvanceNoticeCursor(ctx context.Context, owner, id string, cursor uint64) error {
	return s.advanceNoticeCursorCA2(ctx, owner, id, cursor)
}

func (s *memAgentTaskStore) DeleteDraft(ctx context.Context, owner, id string, now time.Time) (AgentTask, bool, error) {
	return s.deleteDraftCA2(ctx, owner, id, now)
}

func (s *memAgentTaskStore) ListCodenameTasks(_ context.Context, owner string) ([]AgentTask, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []AgentTask{}
	for _, t := range s.tasks {
		if t.Owner == owner && t.hasCodename() && t.DeletedAt == nil {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (s *memAgentTaskStore) RenamePlainTask(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (AgentTask, error) {
	return s.renamePlainTaskCA2(ctx, owner, id, expectedTitle, title, now)
}

func (s *memAgentTaskStore) PromoteToCodename(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (AgentTask, error) {
	return s.promoteToCodenameCA2(ctx, owner, id, expectedTitle, p)
}

// ── MySQL 实现 ──────────────────────────────────────────────────────────────

// reserveCodenameTx 在事务里占住一个代号：空闲 / 自己的别名 / 过期的别名可以占，其余回 codenameTakenError。
func reserveCodenameTx(ctx context.Context, tx *sql.Tx, owner, key, display, taskID string, now time.Time) error {
	// Insert first: the unique key serializes contenders for an absent name.
	// A preceding missing-row FOR UPDATE would acquire compatible gap locks,
	// then deadlock when two different actions both tried to insert.
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_codenames(owner,codename_key,task_id,display,kind,expires_at,created_at) VALUES(?,?,?,?,'current',NULL,?) ON DUPLICATE KEY UPDATE codename_key=VALUES(codename_key)`, owner, key, taskID, display, now.UTC()); err != nil {
		return err
	}
	var holder, kind string
	var expires sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT task_id, kind, expires_at FROM agent_task_codenames WHERE owner=? AND codename_key=? FOR UPDATE`, owner, key).Scan(&holder, &kind, &expires)
	switch {
	case err != nil:
		return err
	}
	if holder != taskID && !(kind == "alias" && expires.Valid && now.After(expires.Time)) {
		return codenameTakenError{TaskID: holder}
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_task_codenames SET task_id=?, display=?, kind='current', expires_at=NULL WHERE owner=? AND codename_key=?`, taskID, display, owner, key)
	return err
}

// withTx 跑一个事务。两个事务同时抢一个还不存在的代号会在间隙锁上互等，MySQL 回滚其中一个（1213）：
// 这是预期内的竞争，整笔重来即可——重来后输家会读到赢家已占住的代号，得到的是干净的 codename_taken。
func (s *mysqlAgentTaskStore) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		err = s.runTx(ctx, fn)
		if err == nil || !isMySQLErrorNumber(err, 1213) {
			return err
		}
	}
	return err
}

func (s *mysqlAgentTaskStore) runTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *mysqlAgentTaskStore) CreateCodenameTask(ctx context.Context, t AgentTask) (AgentTask, error) {
	return s.createCodenameTaskCA2(ctx, t)
}

func (s *mysqlAgentTaskStore) FindTaskByCodename(ctx context.Context, owner, key string, now time.Time) (AgentTask, bool, bool, error) {
	var taskID, kind string
	var expires sql.NullTime
	err := s.pg.db.QueryRowContext(ctx, `SELECT task_id, kind, expires_at FROM agent_task_codenames WHERE owner=? AND codename_key=?`, owner, key).Scan(&taskID, &kind, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentTask{}, false, false, nil
	}
	if err != nil {
		return AgentTask{}, false, false, err
	}
	alias := kind == "alias"
	if alias && (!expires.Valid || now.After(expires.Time)) {
		return AgentTask{}, false, false, nil
	}
	t, found, err := s.GetTask(ctx, taskID)
	if err != nil || !found || t.Owner != owner || t.DeletedAt != nil {
		return AgentTask{}, false, false, err
	}
	return t, alias, true, nil
}

func (s *mysqlAgentTaskStore) TransitionTask(ctx context.Context, owner, id string, tr TaskTransition) (AgentTask, bool, error) {
	return s.transitionTaskCA2(ctx, owner, id, tr)
}

func (s *mysqlAgentTaskStore) MarkUnhostedReminded(ctx context.Context, owner, id string, at time.Time) (bool, error) {
	return s.markUnhostedRemindedCA2(ctx, owner, id, at)
}

func (s *mysqlAgentTaskStore) AdvanceNoticeCursor(ctx context.Context, owner, id string, cursor uint64) error {
	return s.advanceNoticeCursorCA2(ctx, owner, id, cursor)
}

func (s *mysqlAgentTaskStore) DeleteDraft(ctx context.Context, owner, id string, now time.Time) (AgentTask, bool, error) {
	return s.deleteDraftCA2(ctx, owner, id, now)
}

func (s *mysqlAgentTaskStore) ListCodenameTasks(ctx context.Context, owner string) ([]AgentTask, error) {
	return s.scanTasksCA2(ctx, `SELECT `+agentTaskColumns+` FROM agent_tasks WHERE owner=? AND codename<>'' AND deleted_at IS NULL ORDER BY created_at DESC, id DESC LIMIT 500`, owner, false, owner)
}

func (s *mysqlAgentTaskStore) RenamePlainTask(ctx context.Context, owner, id, expectedTitle, title string, now time.Time) (AgentTask, error) {
	return s.renamePlainTaskCA2(ctx, owner, id, expectedTitle, title, now)
}

func (s *mysqlAgentTaskStore) PromoteToCodename(ctx context.Context, owner, id, expectedTitle string, p CodenamePromotion) (AgentTask, error) {
	return s.promoteToCodenameCA2(ctx, owner, id, expectedTitle, p)
}

func (s *mysqlAgentTaskStore) rawDeleteDraftCA2(ctx context.Context, owner, id string, now time.Time) (AgentTask, bool, error) {
	var changed bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := s.markDraftDeletedCA2(ctx, tx, owner, id, now)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return nil
		}
		changed = true
		_, err = tx.ExecContext(ctx, `UPDATE agent_task_codenames SET kind='alias', expires_at=? WHERE owner=? AND task_id=? AND kind='current'`, now.UTC().Add(codenameAliasTTL), owner, id)
		return err
	})
	if err != nil {
		return AgentTask{}, false, err
	}
	cur, found, getErr := s.GetTask(ctx, id)
	if getErr != nil {
		return AgentTask{}, false, getErr
	}
	if !found || cur.Owner != owner {
		return AgentTask{}, false, sql.ErrNoRows
	}
	return cur, changed, nil
}

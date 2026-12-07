package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
)

// action_dependency_store.go —— 草稿先后依赖的持久层（迁移 0179；ActionDossierStore 的一部分，内存与 MySQL 两份实现）。
//
// 依赖挂在草稿上，是启动闸门（action_dependency.go）读的事实来源；「已满足」不落库，每次读时对着行动 / 项目管理应用现状算。
// 落库的只有两件事：依赖本身，和「已满足」通知有没有发过（notified_at，通知只发一次）。

// 依赖种类。
const (
	depKindAction    = "action"    // 等另一条行动结束
	depKindMilestone = "milestone" // 等项目管理应用里程碑关闭
	depKindCriterion = "criterion" // 等项目管理应用里程碑上某条判据达成
)

// actionDependenciesMax 是一条草稿最多挂几个依赖。
const actionDependenciesMax = 20

// ActionDependency 是草稿的一个依赖。
type ActionDependency struct {
	Owner  string `json:"-"`
	TaskID string `json:"-"`
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	// TargetTaskID 是被等的行动（kind=action）。
	TargetTaskID string `json:"targetActionId,omitempty"`
	// RobinProjectID / MilestoneID / CriterionCode 指向项目管理应用里被等的里程碑或判据（kind=milestone / criterion）。
	RobinProjectID string `json:"robinProjectId,omitempty"`
	MilestoneID    string `json:"milestoneId,omitempty"`
	CriterionCode  string `json:"criterionCode,omitempty"`
	// Label 是添加时记下的名字（行动代号、里程碑名、判据编号），界面直接显示。
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"createdAt"`
	// NotifiedAt：这条依赖所在的草稿，「全部满足」的通知已经发过（或不必再发）。
	NotifiedAt *time.Time `json:"-"`
	// NoticeAttempts：这条依赖所在草稿的「可以启动了」通知已经连续失败了几次（落库，重启不清零）。
	NoticeAttempts int `json:"-"`
}

// DependencyTaskRef 指向一条挂着未结清依赖的草稿。
type DependencyTaskRef struct{ Owner, TaskID string }

// dependencyIDOf 由依赖内容推出编号：同一条草稿重复添加同一个依赖是同一行。
func dependencyIDOf(d ActionDependency) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{d.Kind, d.TargetTaskID, d.RobinProjectID, d.MilestoneID, d.CriterionCode}, "\x00")))
	return "dp_" + hex.EncodeToString(sum[:])[:20]
}

func sortDependencies(list []ActionDependency) {
	sort.SliceStable(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		}
		return list[i].ID < list[j].ID
	})
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

func (s *memActionDossierStore) AddDependency(ctx context.Context, d ActionDependency) (ActionDependency, bool, error) {
	return s.addDependencyCA2(ctx, d)
}

func (s *memActionDossierStore) RemoveDependency(ctx context.Context, owner, taskID, depID string) (bool, error) {
	return s.removeDependencyCA2(ctx, owner, taskID, depID)
}

func (s *memActionDossierStore) ListDependencies(_ context.Context, owner, taskID string) ([]ActionDependency, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionDependency{}
	for _, d := range s.deps[taskID] {
		if d.Owner == owner {
			out = append(out, d)
		}
	}
	sortDependencies(out)
	return out, nil
}

func (s *memActionDossierStore) ListDependentTasks(_ context.Context, owner, targetTaskID string, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for taskID, list := range s.deps {
		for _, d := range list {
			if d.Owner == owner && d.Kind == depKindAction && d.TargetTaskID == targetTaskID && d.NotifiedAt == nil && !seen[taskID] {
				seen[taskID] = true
				out = append(out, taskID)
			}
		}
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memActionDossierStore) ListWaitingDependencyTasks(_ context.Context, after DependencyTaskRef, limit int) ([]DependencyTaskRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[DependencyTaskRef]bool{}
	out := []DependencyTaskRef{}
	for taskID, list := range s.deps {
		for _, d := range list {
			ref := DependencyTaskRef{Owner: d.Owner, TaskID: taskID}
			if d.NotifiedAt != nil || seen[ref] {
				continue
			}
			if ref.Owner < after.Owner || (ref.Owner == after.Owner && ref.TaskID <= after.TaskID) {
				continue
			}
			seen[ref] = true
			out = append(out, ref)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Owner != out[j].Owner {
			return out[i].Owner < out[j].Owner
		}
		return out[i].TaskID < out[j].TaskID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *memActionDossierStore) SettleDependencies(_ context.Context, owner, taskID string, depIDs []string, at time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	list := s.deps[taskID]
	for i := range list {
		if list[i].Owner == owner && list[i].NotifiedAt == nil && slices.Contains(depIDs, list[i].ID) {
			t := at.UTC()
			list[i].NotifiedAt = &t
			n++
		}
	}
	return n, nil
}

func (s *memActionDossierStore) RecordNoticeFailure(_ context.Context, owner, taskID string, depIDs []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	highest := 0
	list := s.deps[taskID]
	for i := range list {
		if list[i].Owner == owner && list[i].NotifiedAt == nil && slices.Contains(depIDs, list[i].ID) {
			list[i].NoticeAttempts++
			highest = max(highest, list[i].NoticeAttempts)
		}
	}
	return highest, nil
}

func (s *memActionDossierStore) deleteDependenciesOf(owner string) {
	for id, list := range s.deps {
		if len(list) > 0 && list[0].Owner == owner {
			delete(s.deps, id)
		}
	}
}

// ── MySQL 实现 ──────────────────────────────────────────────────────────────

const actionDependencyColumns = `owner, task_id, dep_id, kind, target_task_id, robin_project_id, milestone_id, criterion_code, label, created_at, notified_at, notice_attempts`

func (s *mysqlActionDossierStore) AddDependency(ctx context.Context, d ActionDependency) (ActionDependency, bool, error) {
	return s.addDependencyWriteCA2(ctx, d)
}

func (s *mysqlActionDossierStore) rawAddDependencyCA2(ctx context.Context, d ActionDependency) (ActionDependency, bool, error) {
	d.ID = dependencyIDOf(d)
	// 锁住这条草稿的任务行再数、再写：并发添加不会一起越过上限，行动结束了也不再收新依赖。
	tx, err := s.lockTaskTx(ctx, d.Owner, d.TaskID, TaskGuard{Writable: true, Draft: true})
	if err != nil {
		return ActionDependency{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT dep_id,label FROM action_dependencies WHERE owner=? AND task_id=?`, d.Owner, d.TaskID)
	if err != nil {
		return ActionDependency{}, false, err
	}
	n, exists, changed := 0, false, true
	for rows.Next() {
		var id, label string
		if err = rows.Scan(&id, &label); err != nil {
			_ = rows.Close()
			return ActionDependency{}, false, err
		}
		n++
		if id == d.ID {
			exists = true
			changed = label != d.Label
		}
	}
	if err = rows.Close(); err != nil {
		return ActionDependency{}, false, err
	}
	if err = rows.Err(); err != nil {
		return ActionDependency{}, false, err
	}
	if !exists && n >= actionDependenciesMax {
		return ActionDependency{}, false, errDependencyLimit
	}
	if exists {
		if _, err = tx.ExecContext(ctx, `UPDATE action_dependencies SET label=? WHERE owner=? AND task_id=? AND dep_id=?`, d.Label, d.Owner, d.TaskID, d.ID); err != nil {
			return ActionDependency{}, false, err
		}
	} else if _, err = tx.ExecContext(ctx, `INSERT INTO action_dependencies(owner,task_id,dep_id,kind,target_task_id,robin_project_id,milestone_id,criterion_code,label,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		d.Owner, d.TaskID, d.ID, d.Kind, d.TargetTaskID, d.RobinProjectID, d.MilestoneID, d.CriterionCode, d.Label, sqlx.CanonicalTime(d.CreatedAt)); err != nil {
		return ActionDependency{}, false, err
	}
	got, err := scanActionDependency(tx.QueryRowContext(ctx, `SELECT `+actionDependencyColumns+` FROM action_dependencies WHERE owner=? AND task_id=? AND dep_id=?`, d.Owner, d.TaskID, d.ID))
	if err != nil {
		return ActionDependency{}, false, err
	}
	if changed {
		if _, err := advanceDossierCursorTx(ctx, tx, d.Owner, d.TaskID, "relay", time.Now()); err != nil {
			return ActionDependency{}, false, err
		}
	}
	return got, !exists, tx.Commit()
}

func scanActionDependency(row rowScanner) (ActionDependency, error) {
	var d ActionDependency
	var notified sql.NullTime
	if err := row.Scan(&d.Owner, &d.TaskID, &d.ID, &d.Kind, &d.TargetTaskID, &d.RobinProjectID, &d.MilestoneID, &d.CriterionCode, &d.Label, &d.CreatedAt, &notified, &d.NoticeAttempts); err != nil {
		return ActionDependency{}, err
	}
	d.CreatedAt = d.CreatedAt.UTC()
	if notified.Valid {
		t := notified.Time.UTC()
		d.NotifiedAt = &t
	}
	return d, nil
}

func (s *mysqlActionDossierStore) RemoveDependency(ctx context.Context, owner, taskID, depID string) (bool, error) {
	return s.removeDependencyWriteCA2(ctx, owner, taskID, depID)
}

func (s *mysqlActionDossierStore) rawRemoveDependencyCA2(ctx context.Context, owner, taskID, depID string) (bool, error) {
	tx, err := s.lockTaskTx(ctx, owner, taskID, TaskGuard{Writable: true, Draft: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM action_dependencies WHERE owner=? AND task_id=? AND dep_id=?`, owner, taskID, depID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		if _, err := advanceDossierCursorTx(ctx, tx, owner, taskID, "relay", time.Now()); err != nil {
			return false, err
		}
	}
	return n > 0, tx.Commit()
}

func (s *mysqlActionDossierStore) ListDependencies(ctx context.Context, owner, taskID string) ([]ActionDependency, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+actionDependencyColumns+` FROM action_dependencies WHERE owner=? AND task_id=? ORDER BY created_at, dep_id LIMIT ?`, owner, taskID, actionDependenciesMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionDependency{}
	for rows.Next() {
		d, err := scanActionDependency(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListDependentTasks(ctx context.Context, owner, targetTaskID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT DISTINCT task_id FROM action_dependencies WHERE owner=? AND kind=? AND target_task_id=? AND notified_at IS NULL ORDER BY task_id LIMIT ?`, owner, depKindAction, targetTaskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListWaitingDependencyTasks(ctx context.Context, after DependencyTaskRef, limit int) ([]DependencyTaskRef, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT DISTINCT owner, task_id FROM action_dependencies
		WHERE notified_at IS NULL AND (owner>? OR (owner=? AND task_id>?)) ORDER BY owner, task_id LIMIT ?`,
		after.Owner, after.Owner, after.TaskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DependencyTaskRef{}
	for rows.Next() {
		var ref DependencyTaskRef
		if err := rows.Scan(&ref.Owner, &ref.TaskID); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func inPlaceholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func idArgs(owner, taskID string, depIDs []string) []any {
	args := []any{owner, taskID}
	for _, id := range depIDs {
		args = append(args, id)
	}
	return args
}

func (s *mysqlActionDossierStore) SettleDependencies(ctx context.Context, owner, taskID string, depIDs []string, at time.Time) (int, error) {
	if len(depIDs) == 0 {
		return 0, nil
	}
	args := append([]any{sqlx.CanonicalTime(at)}, idArgs(owner, taskID, depIDs)...)
	res, err := s.pg.db.ExecContext(ctx, `UPDATE action_dependencies SET notified_at=? WHERE owner=? AND task_id=? AND notified_at IS NULL AND dep_id IN (`+inPlaceholders(len(depIDs))+`)`, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *mysqlActionDossierStore) RecordNoticeFailure(ctx context.Context, owner, taskID string, depIDs []string) (int, error) {
	if len(depIDs) == 0 {
		return 0, nil
	}
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	in := inPlaceholders(len(depIDs))
	if _, err = tx.ExecContext(ctx, `UPDATE action_dependencies SET notice_attempts=notice_attempts+1 WHERE owner=? AND task_id=? AND notified_at IS NULL AND dep_id IN (`+in+`)`, idArgs(owner, taskID, depIDs)...); err != nil {
		return 0, err
	}
	var highest sql.NullInt64
	if err = tx.QueryRowContext(ctx, `SELECT MAX(notice_attempts) FROM action_dependencies WHERE owner=? AND task_id=? AND notified_at IS NULL AND dep_id IN (`+in+`)`, idArgs(owner, taskID, depIDs)...).Scan(&highest); err != nil {
		return 0, err
	}
	return int(highest.Int64), tx.Commit()
}

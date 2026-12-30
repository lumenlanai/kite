package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

// watch_store.go —— 托管观察 / 有限次定时器 / 待叫醒行的落库。
//
// 三张表（迁移 0369）都只在 relay 里读写；relay 对命令、输出一律当数据，不解析、不执行（W0）。
// 受理、触发、取消、结局、对话真正结束全部走同一条短事务：先锁 sessions 行，再动本对话的等待项行，
// 事务里不发帧、不调送达、不取任何 Go 锁；sessions.holds_rev 在同一事务里加 1。

const (
	watchWakeKindWatch = "watch"
	watchWakeKindStep  = "step"
	watchWakeKindTimer = "timer"
	// flow 是发布流程的通报：只借叫醒的投递，不算等待项。
	watchWakeKindFlow = "flow"

	wakeHandled = "handled"
	wakeSkipped = "skipped"

	timerActive    = "active"
	timerDone      = "done"
	timerCancelled = "cancelled"
)

var errWatchSessionGone = errors.New("session_not_found")

type watchStore struct {
	db  *sql.DB
	now func() time.Time
}

func newWatchStore(db *sql.DB) *watchStore { return &watchStore{db: db, now: time.Now} }

func (s *watchStore) nowMs() int64 { return s.now().UnixMilli() }

// watchRow 是 session_watches 的一行。
type watchRow struct {
	ID, Owner, SessionID, RunID, MachineID, Label, Shell, State, Reason, ArgsHash, PermissionKind string
	ActionID, Command, Steps, Workdir, LogPath, IdemKey, Progress, StepsResult                    sql.NullString
	Tail                                                                                          []byte
	NotExecuted, TailTruncated, Redacted, LogTruncated                                            bool
	ExitCode, PausedUntil, StartedAt, EndedAt                                                     sql.NullInt64
	TailBytes, StepK, StepN                                                                       int
	Seq, CreatedAt, DeadlineAt, NotAfter                                                          int64
}

const watchColumns = `id,owner,session_id,run_id,action_id,machine_id,label,command,steps,shell,workdir,log_path,state,reason,not_executed,exit_code,tail,tail_bytes,tail_truncated,redacted,log_truncated,step_k,step_n,steps_result,progress,paused_until_ms,idem_key,args_hash,seq,created_at_ms,started_at_ms,deadline_at_ms,not_after_ms,ended_at_ms,permission_kind`

type watchRowScanner interface{ Scan(...any) error }
type watchQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func scanWatch(sc watchRowScanner) (watchRow, error) {
	var w watchRow
	err := sc.Scan(&w.ID, &w.Owner, &w.SessionID, &w.RunID, &w.ActionID, &w.MachineID, &w.Label, &w.Command, &w.Steps, &w.Shell, &w.Workdir, &w.LogPath,
		&w.State, &w.Reason, &w.NotExecuted, &w.ExitCode, &w.Tail, &w.TailBytes, &w.TailTruncated, &w.Redacted, &w.LogTruncated, &w.StepK, &w.StepN,
		&w.StepsResult, &w.Progress, &w.PausedUntil, &w.IdemKey, &w.ArgsHash, &w.Seq, &w.CreatedAt, &w.StartedAt, &w.DeadlineAt, &w.NotAfter, &w.EndedAt, &w.PermissionKind)
	return w, err
}

func (w watchRow) terminal() bool { return wire.WatchState(w.State).IsTerminal() }

// getWatch 按编号取一行；forUpdate 只在事务里用。
func getWatch(ctx context.Context, q watchQuerier, id string, forUpdate bool) (watchRow, bool, error) {
	query := `SELECT ` + watchColumns + ` FROM session_watches WHERE id=?`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	w, err := scanWatch(q.QueryRowContext(ctx, query, id))
	if errors.Is(err, sql.ErrNoRows) {
		return watchRow{}, false, nil
	}
	return w, err == nil, err
}

// timerRow 是 session_timers 的一行。
type timerRow struct {
	ID, Owner, SessionID, Note, State, EndReason, ArgsHash string
	ActionID, IdemKey                                      sql.NullString
	DelayS, EveryS, MaxWakes, Fired                        int
	NextAt, CreatedAt                                      int64
	EndedAt                                                sql.NullInt64
}

const timerColumns = `id,owner,session_id,action_id,note,delay_s,every_s,max_wakes,fired,next_at_ms,state,end_reason,idem_key,args_hash,created_at_ms,ended_at_ms`

func scanTimer(sc watchRowScanner) (timerRow, error) {
	var t timerRow
	err := sc.Scan(&t.ID, &t.Owner, &t.SessionID, &t.ActionID, &t.Note, &t.DelayS, &t.EveryS, &t.MaxWakes, &t.Fired, &t.NextAt, &t.State, &t.EndReason, &t.IdemKey, &t.ArgsHash, &t.CreatedAt, &t.EndedAt)
	return t, err
}

func getTimer(ctx context.Context, q watchQuerier, id string, forUpdate bool) (timerRow, bool, error) {
	query := `SELECT ` + timerColumns + ` FROM session_timers WHERE id=?`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	t, err := scanTimer(q.QueryRowContext(ctx, query, id))
	if errors.Is(err, sql.ErrNoRows) {
		return timerRow{}, false, nil
	}
	return t, err == nil, err
}

// wakeRow 是 session_hold_wakes 的一行：固定送达编号 + 已渲染好的正文。
type wakeRow struct {
	Owner, SessionID, DeliveryID, Kind, RefID, Text, State string
	CreatedAt                                              int64
}

const wakeColumns = `owner,session_id,delivery_id,kind,ref_id,text,state,created_at_ms`

func scanWake(sc watchRowScanner) (wakeRow, error) {
	var w wakeRow
	err := sc.Scan(&w.Owner, &w.SessionID, &w.DeliveryID, &w.Kind, &w.RefID, &w.Text, &w.State, &w.CreatedAt)
	return w, err
}

// inSessionTx 在锁住 sessions 行的短事务里运行 fn；fn 返回 changed=true 时 holds_rev 在同一事务里加 1。
func (s *watchStore) inSessionTx(ctx context.Context, sid string, fn func(tx *sql.Tx) (changed bool, err error)) error {
	ctx = dbpolicy.WithCachePath(ctx, dbpolicy.CacheWrite)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSessionRow(ctx, tx, sid); err != nil {
		return err
	}
	changed, err := fn(tx)
	if err != nil {
		return err
	}
	if changed {
		if err := bumpHoldsRev(ctx, tx, sid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// lockSessionRow 锁住对话行：等待项事务里它排在所有别的行锁之前。
func lockSessionRow(ctx context.Context, tx *sql.Tx, sid string) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE id=? FOR UPDATE`, sid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return errWatchSessionGone
	}
	return err
}

func bumpHoldsRev(ctx context.Context, tx *sql.Tx, sid string) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET holds_rev=holds_rev+1 WHERE id=?`, sid)
	return err
}

// flowWakes 回一次运行已经写了几条通报，以及这个送达编号是否已在其中。
func flowWakes(ctx context.Context, tx *sql.Tx, sid, runID, deliveryID string) (total, same int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(delivery_id=?),0) FROM session_hold_wakes WHERE session_id=? AND kind='flow' AND ref_id=?`,
		deliveryID, sid, runID).Scan(&total, &same)
	return
}

// hasHolds：此刻有没有等待项（未结观察含 paused / pending 待叫醒行，流程通报除外 / active 定时器）。读库一次；库不可用按没有处理。
func (s *watchStore) hasHolds(ctx context.Context, sid string) bool {
	if s == nil || s.db == nil || sid == "" {
		return false
	}
	var held bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_watches WHERE session_id=? AND state IN ('starting','running','paused'))
		OR EXISTS(SELECT 1 FROM session_hold_wakes WHERE session_id=? AND state='pending' AND kind<>'flow')
		OR EXISTS(SELECT 1 FROM session_timers WHERE session_id=? AND state='active')`, sid, sid, sid).Scan(&held)
	return err == nil && held
}

// holdsCounts 回三类等待项的数量，供轮末的后台项清单使用。
func (s *watchStore) holdsCounts(ctx context.Context, sid string) (running, pendingWakes, timers int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM session_watches WHERE session_id=? AND state IN ('starting','running','paused')),
		(SELECT COUNT(*) FROM session_hold_wakes WHERE session_id=? AND state='pending' AND kind<>'flow'),
		(SELECT COUNT(*) FROM session_timers WHERE session_id=? AND state='active')`, sid, sid, sid).Scan(&running, &pendingWakes, &timers)
	return
}

// loadWatchlist 读出一个对话当前的等待项快照（界面投影与 kite_get_session 的 watchlist 同源）。
func (s *watchStore) loadWatchlist(ctx context.Context, sid string) (wire.SessionWatchlist, error) {
	out := wire.SessionWatchlist{SessionID: sid, Watches: []wire.WatchlistWatch{}, Timers: []wire.WatchlistTimer{}}
	if err := s.db.QueryRowContext(ctx, `SELECT holds_rev FROM sessions WHERE id=?`, sid).Scan(&out.Rev); err != nil {
		return out, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+watchColumns+` FROM session_watches WHERE session_id=? AND state IN ('starting','running','paused') ORDER BY created_at_ms`, sid)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			rows.Close()
			return out, err
		}
		item := wire.WatchlistWatch{ID: w.ID, Label: w.Label, State: w.State, DeadlineAt: w.DeadlineAt, Progress: w.Progress.String, Paused: w.State == string(wire.WatchPaused)}
		if w.StartedAt.Valid {
			item.StartedAt = w.StartedAt.Int64
		}
		if w.StepN > 0 {
			item.Step = &wire.WatchlistStep{K: w.StepK, N: w.StepN, Label: stepLabelAt(w.Steps.String, w.StepK)}
		}
		out.Watches = append(out.Watches, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	trows, err := s.db.QueryContext(ctx, `SELECT `+timerColumns+` FROM session_timers WHERE session_id=? AND state='active' ORDER BY created_at_ms`, sid)
	if err != nil {
		return out, err
	}
	defer trows.Close()
	for trows.Next() {
		t, err := scanTimer(trows)
		if err != nil {
			return out, err
		}
		out.Timers = append(out.Timers, wire.WatchlistTimer{ID: t.ID, Note: t.Note, NextAt: t.NextAt, MaxWakes: t.MaxWakes, Fired: t.Fired})
	}
	if err := trows.Err(); err != nil {
		return out, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_hold_wakes WHERE session_id=? AND state='pending' AND kind<>'flow'`, sid).Scan(&out.PendingWakes)
	return out, err
}

// stepLabelAt 取 steps JSON 里第 k 步（从 1 起）的标签；解析不了就是空。
func stepLabelAt(stepsJSON string, k int) string {
	if stepsJSON == "" || k < 1 {
		return ""
	}
	var steps []wire.WatchStepSpec
	if json.Unmarshal([]byte(stepsJSON), &steps) != nil || k > len(steps) {
		return ""
	}
	return steps[k-1].Label
}

// insertWake 在调用方的事务里写一行待叫醒。同一个送达编号只会有一行（主键），重复写忽略。
func insertWake(ctx context.Context, q watchQuerier, w wakeRow) error {
	_, err := q.ExecContext(ctx, `INSERT IGNORE INTO session_hold_wakes(owner,session_id,delivery_id,kind,ref_id,text,state,created_at_ms) VALUES(?,?,?,?,?,?,'pending',?)`,
		w.Owner, w.SessionID, w.DeliveryID, w.Kind, w.RefID, w.Text, w.CreatedAt)
	return err
}

// timerCursor 是到期定时器扫描的位置：按 (next_at_ms, id) 往后翻页，翻到头再回到开头。
type timerCursor struct {
	NextAt int64
	ID     string
}

type dueTimerRef struct {
	ID     string
	NextAt int64
}

// dueTimers 列出游标之后到期的 active 定时器；停用成员留在前面的行不会挡住后面的。
func (s *watchStore) dueTimers(ctx context.Context, now int64, limit int, after timerCursor) ([]dueTimerRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, next_at_ms FROM session_timers
		WHERE state='active' AND next_at_ms<=?
		  AND (next_at_ms>? OR (next_at_ms=? AND id>?))
		ORDER BY next_at_ms, id LIMIT ?`, now, after.NextAt, after.NextAt, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]dueTimerRef, 0)
	for rows.Next() {
		var item dueTimerRef
		if err := rows.Scan(&item.ID, &item.NextAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// wakeCursor 是补投扫描的位置：按 (created_at_ms, delivery_id) 往后翻页，翻到头再回到开头。
type wakeCursor struct {
	At int64
	ID string
}

// pendingWakes 列出游标之后的 pending 待叫醒行（补投用）；排在前面的行一直投不出去，也不会挡住后面的。
func (s *watchStore) pendingWakes(ctx context.Context, limit int, after wakeCursor) ([]wakeRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+wakeColumns+` FROM session_hold_wakes WHERE state='pending' AND (created_at_ms>? OR (created_at_ms=? AND delivery_id>?)) ORDER BY created_at_ms, delivery_id LIMIT ?`, after.At, after.At, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wakeRow
	for rows.Next() {
		w, err := scanWake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// settleWake 把一行 pending 的待叫醒结案（handled / skipped）；返回是否真的改了行。
// pendingWakesOf 读一个对话还没投的叫醒。
func (s *watchStore) pendingWakesOf(ctx context.Context, sid string) ([]wakeRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+wakeColumns+` FROM session_hold_wakes WHERE session_id=? AND state='pending' ORDER BY created_at_ms, delivery_id LIMIT 100`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wakeRow
	for rows.Next() {
		w, err := scanWake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *watchStore) settleWake(ctx context.Context, w wakeRow, state string) (bool, error) {
	changed := false
	err := s.inSessionTx(ctx, w.SessionID, func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, `UPDATE session_hold_wakes SET state=?, settled_at_ms=? WHERE owner=? AND session_id=? AND delivery_id=? AND state='pending'`,
			state, s.nowMs(), w.Owner, w.SessionID, w.DeliveryID)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		return changed, nil
	})
	if errors.Is(err, errWatchSessionGone) {
		// 对话行已经没了：待叫醒行不会再有人读，直接清掉。
		_, derr := s.db.ExecContext(ctx, `UPDATE session_hold_wakes SET state=?, settled_at_ms=? WHERE owner=? AND session_id=? AND delivery_id=? AND state='pending'`,
			state, s.nowMs(), w.Owner, w.SessionID, w.DeliveryID)
		return false, derr
	}
	return changed, err
}

// purgeSettled 清掉结案超过 7 天的行：三张表都只清已结案的。
func (s *watchStore) purgeSettled(ctx context.Context) (int, error) {
	cut := s.now().Add(-time.Duration(wire.WatchRetainDays) * 24 * time.Hour).UnixMilli()
	total := 0
	for _, q := range []string{
		`DELETE FROM session_watches WHERE state NOT IN ('starting','running','paused') AND ended_at_ms IS NOT NULL AND ended_at_ms<? LIMIT 200`,
		`DELETE FROM session_timers WHERE state<>'active' AND ended_at_ms IS NOT NULL AND ended_at_ms<? LIMIT 200`,
		`DELETE FROM session_hold_wakes WHERE state<>'pending' AND settled_at_ms IS NOT NULL AND settled_at_ms<? LIMIT 200`,
	} {
		res, err := s.db.ExecContext(ctx, q, cut)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	return total, nil
}

// watchSessionIDs 是 sessions 里有等待项的对话编号集合的一部分：按 session_id 去重列出仍有未结等待项的对话。
func (s *watchStore) openSessionIDs(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT session_id FROM session_watches WHERE state IN ('starting','running','paused')
		UNION SELECT session_id FROM session_timers WHERE state='active'
		UNION SELECT session_id FROM session_hold_wakes WHERE state='pending' AND kind<>'flow' LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

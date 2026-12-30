package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// watch_schedule.go —— 托管观察与定时器的周期工作，全部走 relay/schedule：
//
//	watch.sweep     每 5 秒：截止判定（W1）、启动未确认、暂停超时、定时器到点；只在 leader 上跑。
//	watch.redeliver 每 60 秒：补投还没送达的待叫醒行（含 relay 重启之后）。
//	watch.project   每 15 秒：核对各对话的等待项投影，修正漏发的 session.watchlist。
//	watch.retain    每小时：清掉结案超过 7 天的行。

const (
	watchSweepBatch      = 50
	watchRedeliverBatch  = 100
	watchRedeliverAfter  = 30 * time.Second
	watchProjectBatch    = 200
	watchDeadlineGraceMs = int64(wire.WatchDeadlineGraceSeconds) * 1000
)

func init() {
	registerScheduleGroup("wt", func(a *App, s *schedule.Scheduler) {
		w := a.watch
		if w == nil {
			return
		}
		db := w.st.db
		reg := func(spec schedule.Spec, run schedule.RunFunc) *schedule.Handle {
			h, err := s.Register(spec, run)
			if err != nil {
				panic(err)
			}
			return h
		}
		w.due = reg(schedule.Spec{Name: "watch.sweep", Every: 5 * time.Second, FixedInterval: true, Scope: schedule.Global, Timeout: 30 * time.Second,
			Budget: schedule.Budget{Reads: 400, Writes: 400, Tx: 200, RowsWritten: 400},
			Probe: func(ctx context.Context) (bool, error) {
				now := w.st.nowMs()
				return schedule.ProbeExists(ctx, db, `SELECT EXISTS(SELECT 1 FROM session_watches WHERE
					(state IN ('starting','running','paused') AND deadline_at_ms<?)
					OR (state='starting' AND not_after_ms<?)
					OR (state='paused' AND paused_until_ms<?))
					OR EXISTS(SELECT 1 FROM session_timers WHERE state='active' AND next_at_ms<=?)`, now-watchDeadlineGraceMs, now, now, now)
			}}, w.sweep)
		reg(schedule.Spec{Name: "watch.redeliver", Every: time.Minute, FixedInterval: true, Scope: schedule.Global, Timeout: 30 * time.Second,
			Budget: schedule.Budget{Reads: 400, Writes: 400, Tx: 200, RowsWritten: 400},
			Probe: func(ctx context.Context) (bool, error) {
				return schedule.ProbeExists(ctx, db, `SELECT EXISTS(SELECT 1 FROM session_hold_wakes WHERE state='pending')`)
			}}, w.redeliver)
		reg(schedule.Spec{Name: "watch.project", Every: 15 * time.Second, FixedInterval: true, Scope: schedule.Local, Timeout: 30 * time.Second,
			Budget: schedule.Budget{Reads: 800, Writes: 0, Tx: 0, RowsWritten: 0},
			Probe: func(ctx context.Context) (bool, error) {
				w.mu.Lock()
				held := len(w.proj) > 0
				w.mu.Unlock()
				if held {
					return true, nil
				}
				return schedule.ProbeExists(ctx, db, `SELECT EXISTS(SELECT 1 FROM session_watches WHERE state IN ('starting','running','paused'))
					OR EXISTS(SELECT 1 FROM session_timers WHERE state='active')
					OR EXISTS(SELECT 1 FROM session_hold_wakes WHERE state='pending')`)
			}}, w.reconcileProjections)
		reg(schedule.Spec{Name: "watch.retain", Every: time.Hour, FixedInterval: true, Scope: schedule.Global, Timeout: 30 * time.Second,
			Budget: schedule.Budget{Reads: 20, Writes: 20, Tx: 20, RowsWritten: 700},
			Probe: func(ctx context.Context) (bool, error) {
				cut := w.st.now().Add(-time.Duration(wire.WatchRetainDays) * 24 * time.Hour).UnixMilli()
				return schedule.ProbeExists(ctx, db, `SELECT EXISTS(SELECT 1 FROM session_watches WHERE state NOT IN ('starting','running','paused') AND ended_at_ms<?)
					OR EXISTS(SELECT 1 FROM session_timers WHERE state<>'active' AND ended_at_ms<?)
					OR EXISTS(SELECT 1 FROM session_hold_wakes WHERE state<>'pending' AND settled_at_ms<?)`, cut, cut, cut)
			}}, w.retain)
	})
}

func (w *watchService) idsOf(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := w.st.db.QueryContext(ctx, query, args...)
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

// sweep 做四件到点的事。每件都按 CAS 落库，重复执行、多实例同时执行都只会生效一次。
func (w *watchService) sweep(ctx context.Context) (schedule.Outcome, error) {
	now := w.st.nowMs()
	worked := 0
	// W1：截止 + 2 分钟还没有结果 → timed_out/no_result；那台电脑此刻不在线 → lost。
	expired, err := w.idsOf(ctx, `SELECT id FROM session_watches WHERE state IN ('starting','running','paused') AND deadline_at_ms<? ORDER BY deadline_at_ms LIMIT ?`, now-watchDeadlineGraceMs, watchSweepBatch)
	if err != nil {
		return schedule.Failed, err
	}
	for _, id := range expired {
		row, found, gerr := getWatch(ctx, w.st.db, id, false)
		if gerr != nil || !found || row.terminal() {
			continue
		}
		o := watchOutcome{State: wire.WatchTimedOut, Reason: wire.WatchReasonNoResult}
		if !w.a.hub.DaemonOnline(row.MachineID) {
			o = watchOutcome{State: wire.WatchLost, Reason: wire.WatchReasonMachineOffline}
		}
		o.Only = onlyExpired(now)
		if _, changed, ferr := w.finish(ctx, id, o); ferr == nil && changed {
			w.sendCancelFrame(row.MachineID, id, wire.WatchReasonTimeout)
			worked++
		}
	}
	// W2：受理后 60 秒还没有 daemon 的第一个回报 → start_unconfirmed（命令可能没有跑，也可能跑了）。
	unconfirmed, err := w.idsOf(ctx, `SELECT id FROM session_watches WHERE state='starting' AND not_after_ms<? ORDER BY not_after_ms LIMIT ?`, now, watchSweepBatch)
	if err != nil {
		return schedule.Failed, err
	}
	for _, id := range unconfirmed {
		row, found, gerr := getWatch(ctx, w.st.db, id, false)
		if gerr != nil || !found {
			continue
		}
		o := watchOutcome{State: wire.WatchStartUnconfirmed, Reason: wire.WatchReasonStartExpired,
			Only: onlyStarting(now)}
		if _, changed, ferr := w.finish(ctx, id, o); ferr == nil && changed {
			w.sendCancelFrame(row.MachineID, id, wire.WatchReasonStartExpired)
			worked++
		}
	}
	// 暂停超过 30 分钟没有人继续 → 取消并叫醒成员。
	paused, err := w.idsOf(ctx, `SELECT id FROM session_watches WHERE state='paused' AND paused_until_ms<? ORDER BY paused_until_ms LIMIT ?`, now, watchSweepBatch)
	if err != nil {
		return schedule.Failed, err
	}
	for _, id := range paused {
		row, found, gerr := getWatch(ctx, w.st.db, id, false)
		if gerr != nil || !found {
			continue
		}
		o := watchOutcome{State: wire.WatchCancelled, Reason: wire.WatchReasonPauseTimeout, Only: onlyPaused(row.StepK, now)}
		if _, changed, ferr := w.finish(ctx, id, o); ferr == nil && changed {
			w.sendCancelFrame(row.MachineID, id, wire.WatchReasonPauseTimeout)
			worked++
		}
	}
	// 定时器到点：按 (next_at_ms, id) 游标翻页；停用成员留在队首的到期行不会饿死后面的活跃成员。
	w.mu.Lock()
	timerAfter := w.timerCur
	w.mu.Unlock()
	timers, err := w.st.dueTimers(ctx, now, watchSweepBatch, timerAfter)
	if err != nil {
		return schedule.Failed, err
	}
	timerNext := timerCursor{}
	if len(timers) >= watchSweepBatch {
		last := timers[len(timers)-1]
		timerNext = timerCursor{NextAt: last.NextAt, ID: last.ID}
	}
	w.mu.Lock()
	w.timerCur = timerNext
	w.mu.Unlock()
	for _, timer := range timers {
		if w.fireTimer(ctx, timer.ID) {
			worked++
		}
	}
	if worked > 0 {
		return schedule.Worked, ctx.Err()
	}
	return schedule.Idle, ctx.Err()
}

// 扫描先选出、再落库之间，那一行可能已经确认、恢复或进入下一步：落库时在行锁里按这三个条件复核，不符就不动。
func onlyExpired(now int64) func(watchRow) bool {
	return func(r watchRow) bool { return r.DeadlineAt < now-watchDeadlineGraceMs }
}

func onlyStarting(now int64) func(watchRow) bool {
	return func(r watchRow) bool { return r.State == string(wire.WatchStarting) && r.NotAfter < now }
}

func onlyPaused(step int, now int64) func(watchRow) bool {
	return func(r watchRow) bool {
		return r.State == string(wire.WatchPaused) && r.StepK == step && r.PausedUntil.Valid && r.PausedUntil.Int64 < now
	}
}

// fireTimer 触发一个到点的定时器：计数、下次时刻和这次的待叫醒行在同一个事务里；CAS 条件含当前次数和
// 下次时刻，取消、会话结束、别的实例已触发过都会让它落空。叫醒本身提交之后才投递。
func (w *watchService) fireTimer(ctx context.Context, id string) bool {
	t, found, err := getTimer(ctx, w.st.db, id, false)
	if err != nil || !found || t.State != timerActive {
		return false
	}
	return w.fireTimerRow(ctx, t)
}

// fireTimerRow 按读到的那一行去触发：CAS 条件认得当时的状态、次数和下次时刻，读到之后被取消或被别人触发过就落空。
func (w *watchService) fireTimerRow(ctx context.Context, t timerRow) bool {
	// 归属人停用期间不触发、不扣次数、不推进下次时间；一次查库失败也不能误伤，
	// 保持原样等下一轮扫描，重新启用后过期定时器只补一次。
	if w.a.hasTeamPolicy() && !w.a.teamPolicy().TeamMemberActive(ctx, t.Owner) {
		return false
	}
	now := w.st.nowMs()
	k := t.Fired + 1
	state, next, ended := timerActive, t.NextAt, any(nil)
	if k >= t.MaxWakes {
		state, ended = timerDone, now
	} else {
		step := int64(t.EveryS) * 1000
		next = max(t.NextAt+step, now+step)
	}
	var wake *wakeRow
	err := w.st.inSessionTx(ctx, t.SessionID, func(tx *sql.Tx) (bool, error) {
		res, uerr := tx.ExecContext(ctx, `UPDATE session_timers SET fired=?, next_at_ms=?, state=?, ended_at_ms=? WHERE id=? AND state='active' AND fired=? AND next_at_ms=? AND next_at_ms<=?`,
			k, next, state, ended, t.ID, t.Fired, t.NextAt, now)
		if uerr != nil {
			return false, uerr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return false, nil
		}
		wk := wakeRow{Owner: t.Owner, SessionID: t.SessionID, DeliveryID: "timer:" + t.ID + ":" + itoa(k), Kind: watchWakeKindTimer, RefID: t.ID, Text: w.renderTimerWake(t, k), CreatedAt: now}
		if ierr := insertWake(ctx, tx, wk); ierr != nil {
			return false, ierr
		}
		wake = &wk
		return true, nil
	})
	if errors.Is(err, errWatchSessionGone) {
		// 对话行已经没了：直接收掉这个定时器，不再触发。
		_, _ = w.st.db.ExecContext(ctx, `UPDATE session_timers SET state='ended', end_reason='session_ended', ended_at_ms=? WHERE id=? AND state='active'`, now, t.ID)
		return true
	}
	if err != nil || wake == nil {
		return false
	}
	w.refreshProjection(t.SessionID)
	w.deliverWake(ctx, *wake)
	return true
}

// redeliver 补投还没送达的待叫醒行：relay 重启、对话暂时不可用、送达接口出错之后都靠它接上。
func (w *watchService) redeliver(ctx context.Context) (schedule.Outcome, error) {
	w.mu.Lock()
	after := w.wakeCur
	w.mu.Unlock()
	wakes, err := w.st.pendingWakes(ctx, watchRedeliverBatch, after)
	if err != nil {
		return schedule.Failed, err
	}
	// 这一页翻完就推进游标；翻到头（不满一页）回到开头，下一轮从最早的重新来。
	next := wakeCursor{}
	if len(wakes) >= watchRedeliverBatch {
		last := wakes[len(wakes)-1]
		next = wakeCursor{At: last.CreatedAt, ID: last.DeliveryID}
	}
	w.mu.Lock()
	w.wakeCur = next
	w.mu.Unlock()
	cut := w.st.now().Add(-watchRedeliverAfter).UnixMilli()
	n := 0
	for _, wk := range wakes {
		if wk.CreatedAt > cut {
			continue
		}
		w.deliverWake(ctx, wk)
		n++
	}
	if n > 0 {
		return schedule.Worked, ctx.Err()
	}
	return schedule.Idle, ctx.Err()
}

// reconcileProjections 对账：有等待项的对话、以及本实例投影里还挂着的对话，都重读一遍；只有 rev 更大才发布。
func (w *watchService) reconcileProjections(ctx context.Context) (schedule.Outcome, error) {
	ids, err := w.st.openSessionIDs(ctx, watchProjectBatch)
	if err != nil {
		return schedule.Failed, err
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		seen[id] = true
	}
	w.mu.Lock()
	for id := range w.proj {
		if !seen[id] && len(seen) < 2*watchProjectBatch {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	w.mu.Unlock()
	for _, id := range ids {
		w.refreshProjection(id)
	}
	if len(ids) > 0 {
		return schedule.Worked, ctx.Err()
	}
	return schedule.Idle, ctx.Err()
}

func (w *watchService) retain(ctx context.Context) (schedule.Outcome, error) {
	n, err := w.st.purgeSettled(ctx)
	if err != nil {
		return schedule.Failed, err
	}
	if n > 0 {
		return schedule.Worked, ctx.Err()
	}
	return schedule.Idle, ctx.Err()
}

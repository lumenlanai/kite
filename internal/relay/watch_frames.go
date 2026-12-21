package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// watch_frames.go —— daemon 上行的 watch.* 帧。
//
// 帧里的每个字段都当不可信数据：机器编号来自连接认证，编号必须属于这台机器、运行号必须对得上（W7）；
// 输出和进度先打码再入库；终态之后迟到的结果只回确认、不改结局（W3）。
// 入站队列有界：每台机器一个，满了先丢进度帧；状态帧不丢，丢不下就不确认，daemon 会按序重发。

const (
	watchInboxMax    = 256
	watchFrameMaxLen = 192 << 10
)

type watchInbox struct {
	q       []wire.Frame
	running bool
}

// onWatchFrame 是 handleDaemonFrame 的入口：只入队，处理在按需起的 drain 里串行跑，读循环不被库阻塞。
func (a *App) onWatchFrame(machineID string, f wire.Frame) {
	w := a.watch
	if w == nil {
		return
	}
	if len(f.Payload) > watchFrameMaxLen {
		w.reject(machineID, "", "frame_too_large")
		return
	}
	w.mu.Lock()
	ib := w.inbox[machineID]
	if ib == nil {
		ib = &watchInbox{}
		w.inbox[machineID] = ib
	}
	if len(ib.q) >= watchInboxMax {
		if f.Type == wire.TypeWatchProgress {
			w.mu.Unlock()
			return
		}
		dropped := false
		for i, old := range ib.q {
			if old.Type == wire.TypeWatchProgress {
				ib.q = append(ib.q[:i], ib.q[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			w.mu.Unlock()
			return
		}
	}
	ib.q = append(ib.q, f)
	start := !ib.running
	ib.running = true
	w.mu.Unlock()
	if start {
		go w.drain(machineID)
	}
}

func (w *watchService) drain(machine string) {
	for {
		w.mu.Lock()
		ib := w.inbox[machine]
		if ib == nil || len(ib.q) == 0 {
			if ib != nil {
				ib.running = false
				delete(w.inbox, machine)
			}
			w.mu.Unlock()
			return
		}
		f := ib.q[0]
		ib.q = ib.q[1:]
		w.mu.Unlock()
		w.handleFrame(machine, f)
	}
}

func (w *watchService) handleFrame(machine string, f wire.Frame) {
	ctx, cancel := watchCtx()
	defer cancel()
	switch f.Type {
	case wire.TypeWatchState:
		var fr wire.WatchStateFrame
		if f.Decode(&fr) != nil {
			w.reject(machine, "", "decode")
			return
		}
		w.onState(ctx, machine, fr)
	case wire.TypeWatchStep:
		var fr wire.WatchStepFrame
		if f.Decode(&fr) != nil {
			w.reject(machine, "", "decode")
			return
		}
		w.onStep(ctx, machine, fr)
	case wire.TypeWatchProgress:
		var fr wire.WatchProgressFrame
		if f.Decode(&fr) != nil {
			return
		}
		w.onProgress(ctx, machine, fr)
	case wire.TypeWatchSnapshot:
		var fr wire.WatchSnapshot
		if f.Decode(&fr) != nil {
			w.reject(machine, "", "decode")
			return
		}
		w.onSnapshot(ctx, machine, fr)
	}
}

func (w *watchService) reject(machine, id, why string) {
	w.a.audit.Log(AuditEntry{Kind: AuditWatchReportRejected, MachineID: machine, Target: id, Result: "rejected", Detail: why})
}

// ownedRow 取出观察并核对机器与运行号；不符的整帧拒收。
func (w *watchService) ownedRow(ctx context.Context, machine, id, runID string) (watchRow, bool) {
	if !wire.ValidWatchID(id) {
		w.reject(machine, "", "bad_id")
		return watchRow{}, false
	}
	row, found, err := getWatch(ctx, w.st.db, id, false)
	if err != nil {
		return watchRow{}, false
	}
	if !found || row.MachineID != machine {
		w.reject(machine, id, "unknown_watch")
		return watchRow{}, false
	}
	if runID != "" && row.RunID != runID {
		w.reject(machine, id, "run_mismatch")
		return watchRow{}, false
	}
	return row, true
}

// ackIfGone：终态回报对应的行确定已经不存在（不是库出错）时回确认，daemon 才会停止无望的重发。
func (w *watchService) ackIfGone(ctx context.Context, machine string, fr wire.WatchStateFrame) {
	if !fr.State.IsTerminal() || !wire.ValidWatchID(fr.WatchID) {
		return
	}
	if _, found, err := getWatch(ctx, w.st.db, fr.WatchID, false); err == nil && !found {
		w.sendAck(machine, fr.WatchID, fr.Seq)
	}
}

func (w *watchService) sendAck(machine, id string, seq int64) {
	if f, err := wire.NewFrame(wire.TypeWatchAck, wire.WatchAck{WatchID: id, Seq: seq}); err == nil {
		w.a.hub.SendToDaemon(machine, f)
	}
}

var watchKnownReasons = map[string]bool{
	wire.WatchReasonExitNonzero: true, wire.WatchReasonSpawnFailed: true, wire.WatchReasonTimeout: true, wire.WatchReasonNoResult: true,
	wire.WatchReasonByMember: true, wire.WatchReasonByHost: true, wire.WatchReasonByUser: true, wire.WatchReasonPauseTimeout: true,
	wire.WatchReasonSessionEnded: true, wire.WatchReasonDaemonRestarted: true, wire.WatchReasonDaemonRestarting: true,
	wire.WatchReasonMachineOffline: true, wire.WatchReasonPermissionChanged: true, wire.WatchReasonRunChanged: true,
	wire.WatchReasonStartExpired: true, wire.WatchReasonWorkdirOutside: true, wire.WatchReasonMachineWatchLimit: true,
	wire.WatchReasonShellUnavailable: true,
}

// cleanTail 把 daemon 回报的输出打码并截到上限（保留末尾），返回内容、是否改动过、是否被截。
func cleanTail(s string) (tail []byte, redacted, truncated bool) {
	raw := []byte(strings.ToValidUTF8(s, "?"))
	out := redact.Bytes(raw)
	redacted = !bytes.Equal(out, raw)
	if len(out) > wire.WatchTailMaxBytes {
		out = out[len(out)-wire.WatchTailMaxBytes:]
		for len(out) > 0 && !utf8.Valid(out) {
			out = out[1:]
		}
		truncated = true
	}
	return out, redacted, truncated
}

func (w *watchService) onState(ctx context.Context, machine string, fr wire.WatchStateFrame) {
	if !fr.State.ValidFromDaemon() || fr.Seq < 0 || len(fr.Steps) > wire.WatchMaxSteps || len(fr.Reason) > 64 || fr.RunID == "" {
		w.reject(machine, fr.WatchID, "bad_state")
		return
	}
	row, ok := w.ownedRow(ctx, machine, fr.WatchID, fr.RunID)
	if !ok {
		w.ackIfGone(ctx, machine, fr)
		return
	}
	if row.terminal() {
		// 迟到的帧：结局已定。运行态的要 daemon 停掉；终态的只回确认，不改结局。
		if !fr.State.IsTerminal() {
			w.sendCancelFrame(machine, row.ID, wire.WatchReasonRunChanged)
		} else if row.State != string(fr.State) {
			w.a.audit.Log(AuditEntry{Kind: AuditWatchLateResult, MachineID: machine, Actor: row.Owner, SessionID: row.SessionID, Target: row.ID, Result: string(fr.State), Detail: "settled=" + row.State})
		}
		w.sendAck(machine, row.ID, fr.Seq)
		return
	}
	if fr.State.IsTerminal() {
		reason := fr.Reason
		if !watchKnownReasons[reason] {
			reason = ""
		}
		tail, redacted, truncated := cleanTail(fr.Tail)
		o := watchOutcome{State: fr.State, Reason: reason, ExitCode: fr.ExitCode, Tail: tail, TailBytes: fr.TailBytes, TailTruncated: fr.TailTruncated || truncated,
			LogTruncated: fr.LogTruncated, Redacted: redacted, Seq: fr.Seq, StartedAt: fr.StartedAt, EndedAt: fr.EndedAt,
			NotExecuted: fr.NotExecuted && (wire.WatchNotExecutedReason(reason) || reason == wire.WatchReasonDaemonRestarting)}
		if o.TailBytes < 0 || o.TailBytes > 1<<30 {
			o.TailBytes = len(tail)
		}
		if len(fr.Steps) > 0 {
			steps := make([]wire.WatchStepResult, 0, len(fr.Steps))
			for _, s := range fr.Steps {
				if s.K >= 1 && s.K <= wire.WatchMaxSteps && len(s.State) <= 32 {
					steps = append(steps, s)
				}
			}
			if b, err := json.Marshal(steps); err == nil {
				o.StepsResult = string(b)
			}
		}
		if _, _, err := w.finish(ctx, row.ID, o); err != nil {
			return // 没提交成功就不确认，daemon 会重发
		}
		w.sendAck(machine, row.ID, fr.Seq)
		return
	}
	// running / paused：只推进状态，不叫醒成员。
	changed := false
	err := w.st.inSessionTx(ctx, row.SessionID, func(tx *sql.Tx) (bool, error) {
		cur, found, gerr := getWatch(ctx, tx, row.ID, true)
		if gerr != nil || !found || cur.terminal() {
			return false, gerr
		}
		if fr.Seq != 0 && fr.Seq <= cur.Seq {
			return false, nil
		}
		now := w.st.nowMs()
		switch fr.State {
		case wire.WatchRunning:
			if cur.State == string(wire.WatchPaused) {
				return false, nil // 继续由 relay 下发 watch.resume 之后才算；旧的 running 不覆盖暂停
			}
			started := cur.StartedAt
			if !started.Valid {
				at := fr.StartedAt
				if at <= 0 {
					at = now
				}
				started = sql.NullInt64{Int64: at, Valid: true}
			}
			if _, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state='running', started_at_ms=?, seq=GREATEST(seq,?) WHERE id=?`, started, fr.Seq, cur.ID); uerr != nil {
				return false, uerr
			}
		case wire.WatchPaused:
			until := cur.PausedUntil
			if cur.State != string(wire.WatchPaused) || !until.Valid {
				until = sql.NullInt64{Int64: now + int64(wire.WatchPauseMaxSeconds)*1000, Valid: true}
			}
			if _, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state='paused', paused_until_ms=?, seq=GREATEST(seq,?) WHERE id=?`, until, fr.Seq, cur.ID); uerr != nil {
				return false, uerr
			}
		}
		changed = true
		return true, nil
	})
	if err != nil {
		return
	}
	if changed {
		w.refreshProjection(row.SessionID)
	}
	w.sendAck(machine, row.ID, fr.Seq)
}

func (w *watchService) onStep(ctx context.Context, machine string, fr wire.WatchStepFrame) {
	if fr.RunID == "" || fr.K < 1 || fr.K > wire.WatchMaxSteps || (fr.Action != wire.WatchOnSuccessNotify && fr.Action != wire.WatchOnSuccessPause) || len(fr.State) > 32 || len(fr.Tail) > 4*wire.WatchStepTailMaxBytes {
		w.reject(machine, fr.WatchID, "bad_step")
		return
	}
	row, ok := w.ownedRow(ctx, machine, fr.WatchID, fr.RunID)
	if !ok {
		return
	}
	if row.terminal() {
		w.sendCancelFrame(machine, row.ID, wire.WatchReasonRunChanged)
		return
	}
	tail, _, _ := cleanTail(fr.Tail)
	if len(tail) > wire.WatchStepTailMaxBytes {
		tail = tail[len(tail)-wire.WatchStepTailMaxBytes:]
	}
	var wake *wakeRow
	err := w.st.inSessionTx(ctx, row.SessionID, func(tx *sql.Tx) (bool, error) {
		cur, found, gerr := getWatch(ctx, tx, row.ID, true)
		if gerr != nil || !found || cur.terminal() || fr.K > cur.StepN || fr.K <= cur.StepK { // 已登记过的检查点重放：不再改状态
			return false, gerr
		}
		now := w.st.nowMs()
		k := max(cur.StepK, fr.K)
		if fr.Action == wire.WatchOnSuccessPause && cur.State != string(wire.WatchPaused) {
			until := now + int64(wire.WatchPauseMaxSeconds)*1000
			if _, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state='paused', paused_until_ms=?, step_k=? WHERE id=?`, until, k, cur.ID); uerr != nil {
				return false, uerr
			}
		} else if _, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET step_k=? WHERE id=?`, k, cur.ID); uerr != nil {
			return false, uerr
		}
		cur.StepK = k
		text := w.renderStepWake(cur, fr.K, fr.State, fr.Action, fr.ExitCode, tail, wire.WatchPauseMaxSeconds/60)
		wk := wakeRow{Owner: cur.Owner, SessionID: cur.SessionID, DeliveryID: "watch:" + cur.ID + ":s" + itoa(fr.K), Kind: watchWakeKindStep, RefID: cur.ID, Text: text, CreatedAt: now}
		if ierr := insertWake(ctx, tx, wk); ierr != nil {
			return false, ierr
		}
		wake = &wk
		return true, nil
	})
	if err != nil {
		return
	}
	w.refreshProjection(row.SessionID)
	if wake != nil {
		w.deliverWake(context.Background(), *wake)
	}
}

func (w *watchService) onProgress(ctx context.Context, machine string, fr wire.WatchProgressFrame) {
	row, ok := w.ownedRow(ctx, machine, fr.WatchID, "")
	if !ok || row.terminal() {
		return
	}
	now := w.st.nowMs()
	w.mu.Lock()
	mark := w.prog[row.ID]
	if now-mark.at < int64(wire.WatchProgressMinInterval)*1000 {
		w.mu.Unlock()
		return
	}
	w.prog[row.ID] = watchProgressMark{at: now}
	w.mu.Unlock()
	line := cleanProgress(fr.Line)
	if line == "" {
		return
	}
	err := w.st.inSessionTx(ctx, row.SessionID, func(tx *sql.Tx) (bool, error) {
		res, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET progress=? WHERE id=? AND state IN ('starting','running','paused')`, line, row.ID)
		if uerr != nil {
			return false, uerr
		}
		n, _ := res.RowsAffected()
		return n > 0, nil
	})
	if err == nil {
		w.refreshProjection(row.SessionID)
	}
}

// cleanProgress：一行、无控制字符、先打码再截断；只用于界面显示。
func cleanProgress(s string) string {
	s = redact.String(strings.ToValidUTF8(s, "?"))
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > wire.WatchProgressMaxBytes {
		s = s[:wire.WatchProgressMaxBytes]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

// reconcileLiveItem 把快照里仍在跑的条目和库里的状态对齐：库里还是「启动中」而电脑已在运行，推进到运行中；
// 库里已是运行中而电脑停在暂停点，说明继续的那一帧没送到，补发一次。
func (w *watchService) reconcileLiveItem(ctx context.Context, machine string, row watchRow, item wire.WatchSnapshotItem) {
	switch {
	case item.State == wire.WatchRunning && row.State == string(wire.WatchStarting):
		err := w.st.inSessionTx(ctx, row.SessionID, func(tx *sql.Tx) (bool, error) {
			res, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state='running', started_at_ms=COALESCE(started_at_ms,?) WHERE id=? AND state='starting'`, w.st.nowMs(), row.ID)
			if uerr != nil {
				return false, uerr
			}
			n, _ := res.RowsAffected()
			return n > 0, nil
		})
		if err == nil {
			w.refreshProjection(row.SessionID)
		}
	case item.State == wire.WatchPaused && row.State == string(wire.WatchRunning) && row.StepK > 0:
		w.sendResumeFrame(machine, row.ID, row.StepK)
	}
}

func (w *watchService) onSnapshot(ctx context.Context, machine string, snap wire.WatchSnapshot) {
	items := snap.Items
	if len(items) > 256 {
		items = items[:256]
	}
	for _, item := range items {
		if !wire.ValidWatchID(item.WatchID) {
			continue
		}
		row, found, err := getWatch(ctx, w.st.db, item.WatchID, false)
		if err != nil {
			continue
		}
		// 关系不上的、或结局已定而 daemon 还在跑的：让 daemon 停掉。
		if (!found || (row.MachineID == machine && row.terminal())) && !item.State.IsTerminal() {
			w.sendCancelFrame(machine, item.WatchID, wire.WatchReasonRunChanged)
		}
		if found && row.MachineID == machine && row.RunID == item.RunID {
			w.reconcileLiveItem(ctx, machine, row, item)
		}
	}
	w.reconcileSnapshot(machine, wire.WatchSnapshot{BootID: snap.BootID, Items: items})
}

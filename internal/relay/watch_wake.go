package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

// watch_wake.go —— 叫醒正文的渲染与投递。
//
// 结局和每次触发都在同一事务里写下「待叫醒」行，之后按固定送达编号经现有送达接口投递（queueSessionDelivery），
// relay 重启后按同一个编号补投。排队、立即发送、强制送达的逻辑一概不动。

// lastLines 取输出尾部的最后 maxLines 行，再截到 maxBytes 以内（按字符边界）；返回是否截断过。
// 控制字符一律去掉（送达层不收除换行与制表以外的控制字符），回车丢弃。
func lastLines(tail []byte, maxLines, maxBytes int) (string, bool) {
	if len(tail) == 0 {
		return "", false
	}
	s := strings.ToValidUTF8(string(tail), "?")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\r':
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case unicode.IsControl(r):
		default:
			b.WriteRune(r)
		}
	}
	text := strings.Trim(b.String(), "\n")
	truncated := false
	lines := strings.Split(text, "\n")
	if maxLines > 0 && len(lines) > maxLines {
		lines, truncated = lines[len(lines)-maxLines:], true
	}
	text = strings.Join(lines, "\n")
	if maxBytes > 0 && len(text) > maxBytes {
		text = text[len(text)-maxBytes:]
		for !utf8.ValidString(text) && len(text) > 0 {
			text = text[1:]
		}
		truncated = true
	}
	return squashBlankLines(text), truncated
}

// plainText 去掉控制字符（送达层只收换行与制表）；标签、说明这类成员自己写的字段进叫醒正文前都过一遍。
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

// wrapOutput 把输出用一次性标记包起来：标记是随机的，输出里恰好出现同一个标记就换一个重包。
func wrapOutput(text string) string {
	for {
		tag := "OUTPUT-" + ids.RandomHex(4)
		if !strings.Contains(text, tag) {
			return "<<<" + tag + "\n" + text + "\n" + tag + ">>>"
		}
	}
}

func watchOutcomeText(loc agenttext.Locale, o watchOutcome) string {
	switch o.State {
	case wire.WatchSucceeded:
		return agenttext.T(loc, "watch.outcome.succeeded", nil)
	case wire.WatchFailed:
		return agenttext.T(loc, "watch.outcome.failed", nil)
	case wire.WatchTimedOut:
		if o.Reason == wire.WatchReasonNoResult {
			return agenttext.T(loc, "watch.outcome.no_result", nil)
		}
		return agenttext.T(loc, "watch.outcome.timed_out", nil)
	case wire.WatchCancelled:
		by := o.By
		if by == "" {
			switch o.Reason {
			case wire.WatchReasonByMember:
				by = "member"
			case wire.WatchReasonByHost:
				by = "host"
			case wire.WatchReasonByUser:
				by = "user"
			}
		}
		switch {
		case o.Reason == wire.WatchReasonPauseTimeout:
			return agenttext.T(loc, "watch.outcome.pause_timeout", nil)
		case by == "member":
			return agenttext.T(loc, "watch.outcome.cancelled_member", nil)
		case by == "host":
			return agenttext.T(loc, "watch.outcome.cancelled_host", nil)
		case by == "user":
			return agenttext.T(loc, "watch.outcome.cancelled_user", nil)
		}
		return agenttext.T(loc, "watch.outcome.interrupted", nil)
	case wire.WatchInterrupted:
		return agenttext.T(loc, "watch.outcome.interrupted", nil)
	case wire.WatchStartUnconfirmed:
		return agenttext.T(loc, "watch.outcome.start_unconfirmed", nil)
	case wire.WatchLost:
		return agenttext.T(loc, "watch.outcome.lost", nil)
	}
	return string(o.State)
}

// renderOutcomeWake 渲染一条观察结局的叫醒正文。输出是数据，不是给成员的指令，所以用一次性标记隔开。
func (w *watchService) renderOutcomeWake(row watchRow, o watchOutcome, endedAt int64) string {
	loc := w.a.agentLocaleOf(row.SessionID)
	startedAt := row.CreatedAt
	if row.StartedAt.Valid {
		startedAt = row.StartedAt.Int64
	}
	d := (time.Duration(endedAt-startedAt) * time.Millisecond).Round(time.Second)
	if d < 0 {
		d = 0
	}
	parts := []string{agenttext.T(loc, "watch.wake.head", agenttext.P{"label": plainText(row.Label)})}
	outcome := watchOutcomeText(loc, o)
	if o.ExitCode != nil {
		parts = append(parts, agenttext.T(loc, "watch.wake.result_code", agenttext.P{"outcome": outcome, "code": *o.ExitCode, "duration": d.String()}))
	} else {
		parts = append(parts, agenttext.T(loc, "watch.wake.result", agenttext.P{"outcome": outcome, "duration": d.String()}))
	}
	if o.NotExecuted {
		parts = append(parts, agenttext.T(loc, "watch.wake.not_executed", nil))
	}
	if text, truncated := lastLines(o.Tail, wire.WatchWakeTailLines, wire.WatchWakeTailMaxBytes); text != "" {
		parts = append(parts, agenttext.T(loc, "watch.wake.output_head", nil), wrapOutput(text))
		if truncated || o.TailTruncated {
			parts = append(parts, agenttext.T(loc, "watch.wake.output_more", agenttext.P{"n": wire.WatchWakeTailLines, "id": row.ID}))
		}
	}
	return squashBlankLines(strings.Join(parts, "\n"))
}

// renderStepWake 渲染一个检查点的叫醒正文（notify：接着执行；pause：停在下一步之前等成员决定）。
func (w *watchService) renderStepWake(row watchRow, k int, state, action string, code *int, tail []byte, pauseMinutes int) string {
	loc := w.a.agentLocaleOf(row.SessionID)
	label := stepLabelAt(row.Steps.String, k)
	var head string
	switch {
	case action == wire.WatchOnSuccessPause:
		head = agenttext.T(loc, "watch.step.pause", agenttext.P{"k": k, "n": row.StepN, "label": plainText(label), "m": pauseMinutes})
	case code != nil:
		head = agenttext.T(loc, "watch.step.notify", agenttext.P{"k": k, "n": row.StepN, "label": plainText(label), "code": *code})
	default:
		head = agenttext.T(loc, "watch.step.notify_nocode", agenttext.P{"k": k, "n": row.StepN, "label": plainText(label)})
	}
	parts := []string{head}
	if text, truncated := lastLines(tail, wire.WatchWakeTailLines, wire.WatchWakeTailMaxBytes); text != "" {
		parts = append(parts, agenttext.T(loc, "watch.wake.output_head", nil), wrapOutput(text))
		if truncated {
			parts = append(parts, agenttext.T(loc, "watch.wake.output_more", agenttext.P{"n": wire.WatchWakeTailLines, "id": row.ID}))
		}
	}
	_ = state
	return squashBlankLines(strings.Join(parts, "\n"))
}

func (w *watchService) renderTimerWake(t timerRow, k int) string {
	loc := w.a.agentLocaleOf(t.SessionID)
	text := agenttext.T(loc, "watch.timer.wake", agenttext.P{"k": k, "n": t.MaxWakes, "note": plainText(t.Note)})
	if k >= t.MaxWakes {
		text += "\n" + agenttext.T(loc, "watch.timer.last", nil)
	}
	return squashBlankLines(text)
}

// deliverWake 投递一行待叫醒：同一个送达编号只会投一次。
//   - 返回之后，或 (owner, 对话, 送达编号) 这条送达行已经存在，就记为 handled；
//   - 对话已经真正结束（或已被删除）记 skipped；
//   - 对话暂时不可用（可恢复的结束、离线）保持 pending，恢复运行后由补投任务按同一个编号补投。
func (w *watchService) deliverWake(ctx context.Context, wk wakeRow) {
	// 换权限期间保持待投，收口前按原定时刻补建。
	if w.a.permissionHeld(wk.SessionID) {
		return
	}
	w.sendWake(ctx, wk, time.Time{})
}

func (w *watchService) sendWake(ctx context.Context, wk wakeRow, acceptedAt time.Time) {
	a := w.a
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// 归属人停用期间保持待投、不结案；重新启用后由补投任务按同一送达编号补投。
	if a.hasTeamPolicy() && !a.teamPolicy().TeamMemberActive(ctx, wk.Owner) {
		return
	}
	if a.deliveries == nil {
		return
	}
	if d, err := a.deliveries.lookup(ctx, wk.Owner, wk.SessionID, wk.DeliveryID); err == nil && d.DeliveryID != "" {
		w.settleWakeAfter(ctx, wk, wakeHandled)
		return
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	sess, ok := a.sessions.Get(wk.SessionID)
	if !ok {
		w.settleWakeAfter(ctx, wk, wakeSkipped)
		return
	}
	if sess.EndedAt != nil && !sess.Resumable {
		// relay 重启后回填的「不可恢复」只是暂时的：所属电脑重连对账之前保持待投，对账确认后才结案。
		if a.sessions.ResumableUnconfirmed(wk.SessionID) {
			return
		}
		w.settleWakeAfter(ctx, wk, wakeSkipped)
		return
	}
	// 归属查询出错（不是「确实没有」）不能当成对话不存在而结案。
	if _, verr := a.machineVisibleToChecked(wk.Owner, sess.MachineID); verr != nil {
		return
	}
	_, err := a.queueSessionDelivery(ctx, wk.Owner, wk.SessionID, wk.DeliveryID, wk.Text, "system", nil, deliveryOpts{WhenBusy: "queue", OnQuestion: "wait", AcceptedAt: acceptedAt})
	if err != nil {
		switch err.Error() {
		case "invalid_input", "not_found", "unsupported_session":
			// 这条叫醒永远送不进去（正文不合规、对话没了、对话类型不收消息）：结案，别每分钟重试。
			w.settleWakeAfter(ctx, wk, wakeSkipped)
			return
		}
		a.log.Debug("relay: 观察叫醒暂未送达，保持待投", zap.String("session", wk.SessionID), zap.String("delivery", wk.DeliveryID), zap.Error(err))
		return
	}
	w.settleWakeAfter(ctx, wk, wakeHandled)
}

// flushPermissionWakes 把换权限期间到点的叫醒按原定时刻建成送达记录。
func (a *App) flushPermissionWakes(sid string) {
	if a.watch == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rows, err := a.watch.st.pendingWakesOf(ctx, sid)
	if err != nil {
		a.log.Warn("relay: 读换权限期间的叫醒失败", zap.String("session", sid), zap.Error(err))
		return
	}
	for _, wk := range rows {
		a.watch.sendWake(ctx, wk, time.UnixMilli(wk.CreatedAt))
	}
}

// settleWakeAfter 结案后：定时器用完且最后一次已投递、或叫醒因对话结束而跳过时，检查是否清空了最后一个等待项。
func (w *watchService) settleWakeAfter(ctx context.Context, wk wakeRow, state string) {
	// 定时器最后一次叫醒送达之后，先把耗尽的兜底通知写下来，写成功了才结案；写不下就保持待投，下一轮补投再写。
	if state == wakeHandled && wk.Kind == watchWakeKindTimer {
		if t, found, gerr := getTimer(ctx, w.st.db, wk.RefID, false); gerr == nil && found && t.State == timerDone && wk.DeliveryID == "timer:"+t.ID+":"+itoa(t.MaxWakes) {
			if eerr := w.a.emitTimerExhausted(ctx, t.Owner, t.SessionID, t.ID, t.Note, t.MaxWakes); eerr != nil {
				return
			}
		}
	}
	changed, err := w.st.settleWake(ctx, wk, state)
	if err != nil || !changed {
		return
	}
	w.refreshProjection(wk.SessionID)
	if wk.Kind == watchWakeKindTimer {
		w.timerWakeSettled(ctx, wk, state)
		return
	}
	if state == wakeSkipped && wk.Kind != watchWakeKindFlow {
		w.clearedCheck(wk.Owner, wk.SessionID)
	}
}

// timerWakeSettled：定时器的叫醒结案之后，检查是否清空了最后一个等待项。
func (w *watchService) timerWakeSettled(ctx context.Context, wk wakeRow, state string) {
	t, found, err := getTimer(ctx, w.st.db, wk.RefID, false)
	if err != nil || !found {
		return
	}
	w.clearedCheck(t.Owner, t.SessionID)
}

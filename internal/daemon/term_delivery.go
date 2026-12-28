package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// deliverOnce 做一次送达：同一编号幂等，账本落盘；能写就走输入锁事务（term_deliver_tx.go），
// 不能写（面板 / 输入框认不出 / 暂存槽被占）只是等待，一个字节都不写，也不算失败（I18、I22、I35）。
// 智能体忙不是等待的理由：两家都会自己排队，直接写。
func (p *ProcSupervisor) deliverOnce(cmd wire.TermDeliver, admitted ...func()) wire.TermDelivered {
	return p.deliverOnceOpts(cmd, deliverOpts{}, admitted...)
}

type deliverOpts struct {
	noHook bool
	// watch 非空时配对观察不在事务里起，交给调用方在发出本次回执之后起。
	watch *func()
}

// startWatch 起配对观察。观察会自己发后续回执，起早了会抢在本次回执前面，把后到的结果盖掉。
func (o deliverOpts) startWatch(start func()) {
	if o.watch != nil {
		*o.watch = start
		return
	}
	start()
}

func (p *ProcSupervisor) deliverNoHook(cmd wire.TermDeliver) wire.TermDelivered {
	return p.deliverOnceOpts(cmd, deliverOpts{noHook: true})
}

func (p *ProcSupervisor) deliverOnceOpts(cmd wire.TermDeliver, opts deliverOpts, admitted ...func()) (res wire.TermDelivered) {
	// DSH 的 ACP 对象自带 FIFO 与账本，送达交给它（回报由对象自己上行）；对象还没写出时这里只给「在等」。
	if ds := p.acpSessionFor(cmd.SessionID); ds != nil {
		res = ds.Deliver(cmd)
		if res.Outcome == "" {
			res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitTurn
		}
		return res
	}
	cmd.Text = strings.ReplaceAll(cmd.Text, "\r\n", "\n")
	res = wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID}
	fail := func(reason string) wire.TermDelivered {
		res.Outcome = wire.DeliverFailed
		res.Reason = reason
		return res
	}
	textOK := deliveryTextValid(cmd.Text) || cmd.Text == "" && len(cmd.Attachments) > 0
	if cmd.DeliveryID == "" || utf8.RuneCountInString(cmd.DeliveryID) > 160 || !textOK || !attachmentsValid(cmd.Attachments) || cmd.QueuePolicy != "" && cmd.QueuePolicy != "wait" {
		return fail("invalid_text")
	}
	if cmd.Kind == wire.DeliverKindShell {
		// 用户命令只能是单行、非空的 `!命令`；不是就不是命令（relay 已按同一判定挡过，这是兜底）。
		if _, ok := wire.ShellCommandText(cmd.Text); !ok {
			return fail("invalid_text")
		}
	}
	ps, starting := p.deliveryTarget(cmd.SessionID)
	if ps == nil {
		// Registration may have completed between the first carrier lookup and
		// deliveryTarget. Recheck before interpreting absence as an ended session.
		if ds := p.acpSessionFor(cmd.SessionID); ds != nil {
			return ds.Deliver(cmd)
		}
		if cmd.DeadlineInMs != nil && *cmd.DeadlineInMs <= 0 {
			return fail("timeout")
		}
		if starting {
			// 会话已被 relay 确认、daemon 还在记基线 / 起进程：只是还没起好，不是没了。登记后会被叫醒（C21 R1）。
			res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitStart
			if cmd.Guard != nil && cmd.Guard.NoWait {
				res.Outcome = wire.DeliverFailed
			}
			return res
		}
		return fail("ended")
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	p.mu.Lock()
	vendor := p.sessMeta[cmd.SessionID].vendor
	p.mu.Unlock()
	cs := p.codexProtoOf(ps)
	claudeTx := carrierFor(vendor) == carrierClaudeTx
	hookJoin := false
	if ps.hookInterject && cmd.Join && cmd.WhenBusy == "interject" && cmd.Kind == "" && cmd.Guard == nil && len(cmd.Attachments) == 0 && !opts.noHook {
		working := ps.memberWorking.Load()
		if ps.convProj != nil {
			_, state := ps.convProj.CurrentTurn()
			working = working || state == wire.ConvTurnRunning
		}
		inbox := ps.interjectInbox
		if isMemberNotice(cmd) { // 还在等钩子的旧提醒即将被这一批换掉，不占它的预算。
			inbox = slices.DeleteFunc(slices.Clone(inbox), func(in wire.TermDeliver) bool { return isMemberNotice(in) })
		}
		hookJoin = working && !p.deliveryBlocked(ps) && !strings.ContainsAny(cmd.DeliveryID, "[]\r\n") && interjectInboxFits(inbox, cmd)
	}
	// 这一家没有登记「命令写进输入框」的方式（Codex 的送达走协议、不往输入框写字）：不支持就如实失败，不当普通消息发。
	if cmd.Kind == wire.DeliverKindShell && (cs != nil || ps.tty.shellInput == shellInputNone) {
		return fail("invalid_text")
	}
	// 忙时「立即发送」的并入请求：这家承载不支持就如实回等待原因，一个字节都不写。
	// relay 据此把「本轮结束后发送」显示给用户，而不是让那条消息一直停在「正在送达」。
	if cs == nil && cmd.Join && !hookJoin && !ttyJoinsRunningTurn(vendor) && !(cmd.NativeQueue && claudeTx) {
		res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitTurnNoInterject
		return res
	}
	dir := p.deliveryDir(cmd.SessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		return fail("ledger_unavailable")
	}
	save := func() error { return saveDeliveryLedger(dir, ledger) }
	if ledger.Lock != nil {
		if cmd.Guard != nil && cmd.Guard.NoWait {
			return fail(wire.WaitPrevious)
		}
		p.recoverStaleLock(ps, vendor, &ledger)
		if save() != nil {
			return fail("ledger_unavailable")
		}
	}
	if maintainDeliveryLedger(&ledger, p.deliveryTime()) {
		if save() != nil {
			return fail("ledger_unavailable")
		}
	}
	if p.dropUntouchedNotices(ps, cmd, &ledger, save) != nil {
		return fail("ledger_unavailable")
	}
	hash := deliveryHashOf(cmd)
	for _, t := range ledger.Tombstones {
		if t.ID == cmd.DeliveryID {
			if t.Hash != hash && !(t.Hash == "" && t.Outcome == wire.DeliverFailed) && !isMemberNotice(cmd) {
				return fail("delivery_conflict")
			}
			res.Outcome, res.Generation = t.Outcome, t.Generation
			return res
		}
	}
	at := -1
	for i, e := range ledger.Entries {
		if e.ID == cmd.DeliveryID {
			at = i
			break
		}
	}
	if at >= 0 && ledger.Entries[at].Hash != hash && isMemberNotice(cmd) {
		// 同编号换了正文：没写过就换成新的；写动过的沿用旧的，否则认不出已经贴进去的字；其余按原结果回。
		switch e := &ledger.Entries[at]; {
		case e.Stage == "waiting" && noticeUntouched(ps, e):
			e.Hash, e.Text = hash, cmd.Text
		case e.Stage == "waiting" && e.Text != "":
			cmd.Text, hash = e.Text, e.Hash
		default:
			hash = e.Hash
		}
	}
	if at >= 0 && ledger.Entries[at].Hash != hash && !(ledger.Entries[at].Stage == "canceled" && ledger.Entries[at].Hash == "") {
		return fail("delivery_conflict")
	}
	if at >= 0 && ledger.Entries[at].Stage != "waiting" {
		e := &ledger.Entries[at]
		if e.Stage == interjectPendingStage && !slices.ContainsFunc(ps.interjectInbox, func(pending wire.TermDeliver) bool {
			return pending.DeliveryID == cmd.DeliveryID
		}) {
			// A restarted daemon can safely retry an interjection that never reached the hook.
			if e.Generation != "" {
				e.DroppedGeneration = e.Generation
			}
			e.Stage, e.Outcome, e.Reason, e.Generation = "waiting", "", "", ""
			if save() != nil {
				return fail("ledger_unavailable")
			}
			return e.report(cmd.SessionID)
		}
		if e.Stage == interjectClaimedStage {
			e.Stage, e.Outcome = "entered", ""
		}
		if e.Outcome == "" {
			// 上一次写到一半 daemon 就没了：写没写进去无从确认，不重发（重发可能变成两条）。
			e.Outcome, e.Reason, e.Text, e.TerminalAt = wire.DeliverNotConfirmed, "restart", "", p.deliveryTime()
			if save() != nil {
				return fail("ledger_unavailable")
			}
		}
		res.Outcome, res.Reason, res.Generation, res.Via, res.Attempt, res.Erased, res.TurnDoneFollows = e.Outcome, e.Reason, e.Generation, e.Via, e.Attempt, e.Erased, e.TurnDoneFollows
		return res
	}
	if cmd.DeadlineInMs != nil && *cmd.DeadlineInMs <= 0 {
		e := newDeliveryEntry(cmd, hash, p.deliveryTime())
		advanceDelivery(&e, wire.DeliverFailed, "timeout", p.deliveryTime(), false)
		if at >= 0 {
			ledger.Entries[at] = e
		} else {
			if len(ledger.Entries) >= deliveryLedgerMaxEntries {
				return fail("ledger_full")
			}
			ledger.Entries = append(ledger.Entries, e)
		}
		if save() != nil {
			return fail("ledger_unavailable")
		}
		return fail("timeout")
	}
	if at >= 0 && cmd.Generation != "" && cmd.Generation == ledger.Entries[at].DroppedGeneration {
		// 放弃过的轮次标记（钩子退回、重启重置）：一个字节都不写，回 ready 让 relay 重新握手。
		res.Outcome = wire.DeliverReady
		return res
	}
	if at >= 0 {
		e := &ledger.Entries[at]
		res.Attempt = e.Attempt
		if ps.eraseRetries == nil {
			ps.eraseRetries = map[string]int{}
		}
		ps.eraseRetries[cmd.DeliveryID] = e.Attempt
		if !e.BusySince.IsZero() && !p.deliveryTime().Before(e.BusySince.Add(2*time.Minute)) {
			e.Stage, e.Outcome, e.Reason, e.TerminalAt = "entered", wire.DeliverFailed, "busy_exhausted", p.deliveryTime()
			e.Erased, e.Via = true, "pty"
			if save() != nil {
				return fail("ledger_unavailable")
			}
			delete(ps.eraseRetries, cmd.DeliveryID)
			res.Outcome, res.Reason, res.Erased = e.Outcome, e.Reason, true
			return res
		}
	}
	if at >= 0 {
		if out, done := p.startupVerdict(ps, cmd.DeliveryID); done {
			return p.settleStartupVerdict(ps, cmd, &ledger.Entries[at], out, save, opts)
		}
	}
	if hookJoin {
		if at < 0 && len(ledger.Entries) >= deliveryLedgerMaxEntries {
			return fail("ledger_full")
		}
		if ps.pairer != nil {
			ps.pairer.ExpectInterject(pairExpectation{ID: cmd.DeliveryID, Text: cmd.Text, Sender: convSenderOf(cmd.Source)})
		}
		entry := newDeliveryEntry(cmd, hash, p.deliveryTime())
		entry.Stage, entry.Outcome, entry.Reason, entry.Via = interjectPendingStage, wire.DeliverWaiting, interjectPendingStage, "hook"
		if at < 0 {
			ledger.Entries = append(ledger.Entries, entry)
		} else {
			ledger.Entries[at] = entry
		}
		if save() != nil {
			return fail("ledger_unavailable")
		}
		ps.interjectInbox = append(ps.interjectInbox, cmd)
		return entry.report(cmd.SessionID)
	}
	if cs != nil {
		// codex 走官方接口：忙闲、回执都按协议事件判，不读屏、不写输入框（codex_proto_deliver.go）。
		return p.deliverCodexProtoLocked(ps, cs, cmd, &ledger, at, hash, save, admitted)
	}
	if vendor == "custom" && cmd.Initial {
		if !ps.customInitialReady.Load() {
			res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitStart
			return res
		}
		if cmd.Generation == "" {
			res.Outcome = wire.DeliverReady
			return res
		}
		if ps.viewerInputSeq.Load() != 0 {
			return fail(wire.WaitDraft)
		}
		if at < 0 {
			if len(ledger.Entries) >= deliveryLedgerMaxEntries {
				return fail("ledger_full")
			}
			ledger.Entries = append(ledger.Entries, newDeliveryEntry(cmd, hash, p.deliveryTime()))
			at = len(ledger.Entries) - 1
		}
		entry := &ledger.Entries[at]
		entry.Stage, entry.Outcome = "writing", ""
		if save() != nil {
			return fail("ledger_unavailable")
		}
		body := attachmentSpecFor(vendor).body(cmd.Text, cmd.Attachments)
		_ = p.withTUIInputEpoch(cmd.SessionID, ps, func() error {
			return ps.Prompt(wire.SessionPrompt{SessionID: cmd.SessionID, Text: body})
		})
		// The generic CLI has no native record or known input-box shape.
		// A partial write is also ambiguous and must never be replayed.
		advanceDelivery(entry, wire.DeliverNotConfirmed, "not_confirmed", p.deliveryTime(), false)
		entry.Stage, entry.Text, entry.TerminalAt, entry.Via = "entered", "", p.deliveryTime(), "pty"
		if save() != nil {
			return fail("ledger_unavailable")
		}
		return entry.report(cmd.SessionID)
	}
	reason, snap := p.deliveryWait(ps, vendor)
	// 强制送达遇到等用户回答的面板，保留钩子消息并回 waiting_answer。
	if !opts.noHook && (reason == "question_dismiss_failed" || reason == wire.WaitAnswer && cmd.OnQuestion == "dismiss" && cmd.Guard == nil) {
		var dismissErr error
		if reason == "question_dismiss_failed" || !claudeTx || !ps.askOpen.Load() {
			dismissErr = errors.New("question dismissal unavailable")
		} else {
			dismissErr = dismissClaudeQuestion(ps)
		}
		if dismissErr != nil {
			if len(ledger.Entries) >= 500 || len(ledger.Tombstones) >= 5000 {
				return fail("ledger_full")
			}
			ledger.Entries = append(ledger.Entries, deliveryEntry{ID: cmd.DeliveryID, Hash: hash, Generation: cmd.Generation, Stage: "entered", Outcome: wire.DeliverFailed, Reason: "question_dismiss_failed", TerminalAt: p.deliveryTime()})
			if save() != nil {
				return fail("ledger_unavailable")
			}
			res.Outcome, res.Reason, res.Erased = wire.DeliverFailed, "question_dismiss_failed", true
			return res
		}
		reason, snap = p.deliveryWait(ps, vendor)
	}
	// 用户暂存槽已占用时，已入账的旧云鸢残留仍须先清掉；未知草稿照旧等待。OpenCode 同样放行去清。
	row, _ := rowFor(vendor)
	if reason == wire.WaitDraft && ps.owedDraft.Load() == nil && (claudeTx && ps.claudeUserStash.Load() || draftStashUnverified(vendor) || row.carrierSelect != nil) {
		if _, stale := staleLedgerBox(&ledger, snap.box, cmd.DeliveryID); stale {
			reason = ""
		}
	}
	if reason == "" && (strings.ContainsAny(cmd.Text, "\n\t") || len(cmd.Attachments) > 0) && !ps.bracketedPasteOn() {
		reason = wire.WaitTerminal // 多行 / 带附件的内容只能括号粘贴；这个终端此刻没开，等它开，不拆成逐键输入
	}
	if reason == "" && ps.startupHold(cmd.DeliveryID, snap.box, p.deliveryTime()) {
		reason = wire.WaitStart
	}
	if reason != "" {
		res.Outcome, res.Reason = wire.DeliverWaiting, reason
		if cmd.Guard != nil && cmd.Guard.NoWait {
			res.Outcome = wire.DeliverFailed
		}
		return res
	}
	// 斜杠命令没有轮次标记（不开轮）：不走就绪握手，直接写入；写入后以输入框清空且回显匹配算送到。
	if cmd.Generation == "" && cmd.Kind != wire.DeliverKindCommand {
		res.Outcome = wire.DeliverReady
		return res
	}
	reuseUntouched := at >= 0 && isMemberNotice(cmd) && noticeUntouched(ps, &ledger.Entries[at])
	if len(ledger.Tombstones) >= 5000 || len(ledger.Entries) >= 500 && !reuseUntouched {
		return fail("ledger_full")
	}
	if at < 0 {
		ledger.Entries = append(ledger.Entries, newDeliveryEntry(cmd, hash, p.deliveryTime()))
		at = len(ledger.Entries) - 1
	} else {
		// 复用条目：回执的代际要等于这次写入所用的代际（退回后 relay 带新代际重发）。
		ledger.Entries[at].Stage, ledger.Entries[at].Outcome = "writing", ""
		ledger.Entries[at].Generation = cmd.Generation
	}
	if save() != nil {
		return fail("ledger_unavailable")
	}
	logDeliveryStep(p.log, "开始写入", cmd.SessionID, cmd.DeliveryID, zap.String("vendor", vendor))
	txStart := time.Now()
	out := p.runDeliveryTx(ps, vendor, cmd, snap, &ledger.Entries[at], &ledger, save, admitted)
	// 斜杠命令不开轮：写进去（输入框清空且回显匹配）就算送到，不等原生记录配对。
	commandVia := false
	if cmd.Kind == wire.DeliverKindCommand && out.outcome == wire.DeliverWritten {
		out.outcome, out.reason = wire.DeliverDelivered, ""
		commandVia = true
	}
	fields := []zap.Field{zap.String("outcome", out.outcome), zap.String("reason", out.reason), zap.Duration("took", time.Since(txStart))}
	if out.outcome != wire.DeliverWritten && out.outcome != wire.DeliverDelivered {
		fields = append(fields, zap.Int("pasteBytes", out.pasteBytes), zap.Bool("epochRan", out.epochRan), zap.Int64("sinceResizeMs", out.sinceResizeMs))
	}
	logDeliveryStep(p.log, "write finished", cmd.SessionID, cmd.DeliveryID, fields...)
	e := &ledger.Entries[at]
	res.Erased, res.Attempt, res.Via = out.erased, out.attempt, "pty"
	res.NotSubmitted = out.notSubmitted
	if out.via != "" {
		res.Via = out.via
	}
	if out.outcome == wire.DeliverWaiting {
		// 已擦净，持久保存累计次数及起始时间，重启后仍遵守上限。
		e.Stage, e.Outcome, e.Reason = "waiting", out.outcome, out.reason
		e.Erased = out.erased
		if out.attempt > 0 {
			e.Attempt = out.attempt
		}
		if out.reason == wire.WaitBusy && e.BusySince.IsZero() {
			e.BusySince = p.deliveryTime()
		}
		if save() != nil {
			return fail("ledger_unavailable")
		}
		res.Outcome, res.Reason = out.outcome, out.reason
		return res
	}
	if !advanceDelivery(e, out.outcome, out.reason, p.deliveryTime(), out.outcome == wire.DeliverDelivered) {
		return e.report(cmd.SessionID)
	}
	e.Stage, e.Text, e.TerminalAt = "entered", "", p.deliveryTime()
	e.Attempt, e.Via, e.Erased = out.attempt, res.Via, out.erased
	if out.reason == wire.DeliverReasonSubmitNotTaken {
		e.Text = cmd.Text
	}
	// OpenCode 记下了可能留在框里的字：原文一并留着，清的时候按它数退格。
	if row.carrierSelect != nil && (e.Residue != "" || out.reason == wire.DeliverReasonSubmitNotTaken) {
		e.Text, e.Attachments = cmd.Text, cmd.Attachments
	}
	if commandVia {
		e.Via = "command"
	}
	if save() != nil {
		return fail("ledger_unavailable")
	}
	res.Outcome, res.Reason, res.Generation, res.AsFile, res.Erased = out.outcome, out.reason, e.Generation, out.asFile, out.erased
	if commandVia {
		res.Via = "command"
	}
	if !commandVia && (out.outcome == wire.DeliverWritten || out.outcome == wire.DeliverNotConfirmed || out.outcome == wire.DeliverDelivered) {
		gen, via := e.Generation, res.Via
		opts.startWatch(p.watchDAB1DeliveryPair(ps, cmd, gen, out.outcome, out.reason, via))
	}
	return res
}

// A native queued message is not delivered until the matching record arrives.
// Unlike an ordinary written message it does not expire at the pairing window.
// A shell command confirmed by the screen waits for the record without downgrading its receipt.
// 调用时就取好配对通道（事务里仍持 deliveryMu），返回的函数才真正起观察：两者之间通道被别的送达撤掉，
// 观察照样要起，否则账本停在「已写入」，队列一直等着它。
func (p *ProcSupervisor) watchDAB1DeliveryPair(ps *ptySession, cmd wire.TermDeliver, gen, outcome, reason, via string) (start func()) {
	if ps.pairer == nil && outcome == wire.DeliverNotConfirmed && via == "pty" {
		// Without a native observer there can be no queued transition; the existing
		// late-only watcher already handles this terminal unconfirmed case.
		return func() { p.watchDeliveryPair(ps, cmd, gen, outcome, reason) }
	}
	ch := ps.pairs.get(cmd.DeliveryID)
	if ch == nil {
		return func() {}
	}
	pairWindow, lateWindow := deliverPairTimeout, deliverPairLate
	watch := func() {
		defer ps.pairs.drop(cmd.DeliveryID)
		settle := func(outcome, reason string) {
			if !p.settleDelivery(ps, cmd.DeliveryID, outcome, reason) {
				return
			}
			p.emitDeliveryResult(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Generation: gen, Outcome: outcome, Reason: reason, Via: via})
		}
		queued := outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(reason)
		shellRunning := outcome == wire.DeliverDelivered && reason == wire.DeliverReasonShellRunning
		late := outcome == wire.DeliverNotConfirmed || shellRunning
		window := pairWindow
		if late {
			window = lateWindow
		}
		timer := time.NewTimer(window)
		defer timer.Stop()
		var pairTimeout <-chan time.Time = timer.C
		if queued {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			pairTimeout = nil
		}
		deadline := time.Now().Add(time.Hour)
		if d, has, _ := wire.DeadlineFrom(time.Now(), cmd.DeadlineInMs); has {
			deadline = d
		}
		var tickC <-chan time.Time
		if !shellRunning {
			tick := time.NewTicker(250 * time.Millisecond)
			defer tick.Stop()
			tickC = tick.C
		}
		for {
			select {
			case kind := <-ch:
				if kind == pairWithdrawn {
					return // 撤回时已经结案并撤掉了配对
				}
				// OpenCode has no native user-record matcher yet. A completion or
				// other unrelated event cannot prove that argv text was recorded.
				if row, _ := rowFor(ps.convVendor); cmd.Initial && via == "argv" && row.carrierSelect != nil {
					continue
				}
				if queued {
					current, starting := p.deliveryTarget(cmd.SessionID)
					if current != ps && !starting {
						settle(wire.DeliverFailed, "session_ended")
						return
					}
				}
				if kind == pairPaired {
					settle(wire.DeliverDelivered, "")
					return
				}
				if kind == pairQueued && !queued && !late {
					queued = true
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					pairTimeout = nil
					settle(wire.DeliverWritten, "native_queued")
				}
			case <-pairTimeout:
				if late {
					if ps.pairer != nil {
						ps.pairer.Forget(cmd.DeliveryID)
					}
					return
				}
				late = true
				settle(wire.DeliverNotConfirmed, "pair_timeout")
				timer.Reset(lateWindow)
			case <-tickC:
				current, starting := p.deliveryTarget(cmd.SessionID)
				if current != ps && !starting {
					if queued {
						settle(wire.DeliverFailed, "session_ended")
						return
					}
					// 停得比记录读得快：先等最后一批记录读完，再下结论。
					switch last := p.lastPairing(ps, ch); {
					case last == pairPaired:
						settle(wire.DeliverDelivered, "")
					case last == pairWithdrawn, late, p.ctx.Err() != nil:
					case last == pairQueued:
						settle(wire.DeliverFailed, "session_ended")
					default:
						settle(wire.DeliverNotConfirmed, "session_ended")
					}
					return
				}
				if queued && !cmd.NativeQueue && !time.Now().Before(deadline) {
					settle(wire.DeliverFailed, "timeout")
					return
				}
			case <-p.ctx.Done():
				return
			}
		}
	}
	return func() { go watch() }
}

// deliveryTarget 取送达的目标会话：已登记的 TUI 会话返回 ps；没有 ps 时 starting 说明它还在起。
// 「在起」与「已登记」在同一把 p.mu 下判，登记那一刻两边不会同时为空。
func (p *ProcSupervisor) deliveryTarget(sessionID string) (ps *ptySession, starting bool) {
	p.mu.Lock()
	_, registered := p.sessions[sessionID]
	_, starting = p.starting[sessionID]
	p.mu.Unlock()
	if !registered {
		return nil, starting
	}
	ps, _ = p.reviewInjectTarget(sessionID)
	return ps, false
}

// logDeliveryStep 记送达的一步：只记编号与结果，不含正文。daemon 此前对 term.deliver 全程不出声，
// 排查「到没到」只能靠推断（C21 R3）。
func logDeliveryStep(log *zap.Logger, step, sessionID, deliveryID string, fields ...zap.Field) {
	if log == nil {
		return
	}
	log.Info("term.deliver "+step, append([]zap.Field{zap.String("session", sessionID), zap.String("delivery", deliveryID)}, fields...)...)
}

func (l *RelayLink) logDelivery(step, sessionID, deliveryID string, fields ...zap.Field) {
	if l != nil {
		logDeliveryStep(l.log, step, sessionID, deliveryID, fields...)
	}
}

// One worker per session, with bounded admission; duplicate pending IDs don't
// allocate another worker or retry stream. Pending work survives link reconnects.
type termDeliveryQueue struct {
	mu        sync.Mutex
	lanes     map[string]map[string]wire.TermDeliver
	order     map[string][]string
	last      map[string]wire.TermDelivered
	deadlines map[string]time.Time     // original admission deadline; retries never renew it
	held      map[string]bool          // R3: an upgrade drain holds this session; new inputs end as daemon_upgrading
	kick      map[string]chan struct{} // 每个会话一根：新帧（比如带了轮次标记的重发）到了，叫醒正在等的 worker
	// requeued：这条刚被 fallbackInterjection 换成普通送达（键 sid+"\x00"+deliveryID）。worker 拿到「钩子待取」的
	// 旧结果时，据此保留换过的队列项继续送；其余一律删队列项（I3）。
	requeued map[string]bool
	wait     func(context.Context, time.Duration) bool
}

func (q *termDeliveryQueue) fallbackInterjection(l *RelayLink, cmd wire.TermDeliver) {
	q.mu.Lock()
	lane := q.lanes[cmd.SessionID]
	if old, found := lane[cmd.DeliveryID]; found && deliveryHashOf(old) == deliveryHashOf(cmd) {
		lane[cmd.DeliveryID] = cmd
		if q.requeued == nil {
			q.requeued = map[string]bool{}
		}
		q.requeued[cmd.SessionID+"\x00"+cmd.DeliveryID] = true
		q.wakeLocked(cmd.SessionID)
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()
	q.enqueue(l, cmd)
}

func (q *termDeliveryQueue) enqueue(l *RelayLink, cmd wire.TermDeliver) {
	l.sup.retryRetainedEnterTurn(cmd.SessionID)
	l.logDelivery("受理", cmd.SessionID, cmd.DeliveryID, zap.String("source", cmd.Source), zap.Bool("withGeneration", cmd.Generation != ""))
	q.mu.Lock()
	if q.lanes == nil {
		q.lanes = map[string]map[string]wire.TermDeliver{}
		q.order = map[string][]string{}
		q.last = map[string]wire.TermDelivered{}
		q.kick = map[string]chan struct{}{}
		q.deadlines = map[string]time.Time{}
	}
	if q.held[cmd.SessionID] {
		cached, haveReceipt := q.last[cmd.SessionID+"\x00"+cmd.DeliveryID]
		q.mu.Unlock()
		if !haveReceipt {
			cached = wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Generation: cmd.Generation, Outcome: wire.DeliverFailed, Reason: wire.DSRErrorDaemonUpgrading}
		}
		l.emitDelivery(cached)
		return
	}
	lane, running := q.lanes[cmd.SessionID]
	if !running {
		lane = map[string]wire.TermDeliver{}
		q.lanes[cmd.SessionID] = lane
	}
	if old, ok := lane[cmd.DeliveryID]; ok {
		if deliveryHashOf(old) == deliveryHashOf(cmd) {
			q.inheritDeadlineLocked(l.sup.deliveryTime(), cmd)
		}

		if deliveryHashOf(old) == deliveryHashOf(cmd) && cmd.Generation != "" && old.Generation == "" {
			lane[cmd.DeliveryID] = cmd
			q.wakeLocked(cmd.SessionID)
		}
		cached, haveReceipt := q.last[cmd.SessionID+"\x00"+cmd.DeliveryID]
		q.mu.Unlock()
		// 带轮次标记的重发说明 relay 已经收到过「就绪」：再回一张 ready 只会让它再发一遍，来回弹到写完为止。
		if deliveryHashOf(old) == deliveryHashOf(cmd) && haveReceipt && !(cached.Outcome == wire.DeliverReady && cmd.Generation != "") {
			l.emitDelivery(cached)
		}
		if deliveryHashOf(old) != deliveryHashOf(cmd) {
			l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: "failed", Reason: "delivery_conflict"})
		}
		return
	}
	if cmd.Guard != nil && cmd.Guard.NoWait && len(lane) > 0 {
		q.mu.Unlock()
		l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: wire.DeliverFailed, Reason: wire.WaitPrevious})
		return
	}
	if len(lane) >= 64 {
		q.mu.Unlock()
		l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: "failed", Reason: "queue_full"})
		return
	}
	q.inheritDeadlineLocked(l.sup.deliveryTime(), cmd)
	lane[cmd.DeliveryID] = cmd
	q.order[cmd.SessionID] = append(q.order[cmd.SessionID], cmd.DeliveryID)
	q.wakeLocked(cmd.SessionID)
	q.mu.Unlock()
	if !running {
		go q.work(l, cmd.SessionID)
	}
}

// wake 叫醒某会话的送达 worker（没有在等的就什么都不做）。
func (q *termDeliveryQueue) wake(sid string) {
	q.mu.Lock()
	q.wakeLocked(sid)
	q.mu.Unlock()
}

func (q *termDeliveryQueue) wakeLocked(sid string) {
	if ch := q.kick[sid]; ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// wakeDeliveries 叫醒这个会话等着的送达，让它当场再判断一次能不能写（不改判断条件）。
// 只投一个信号、不等结果，持 p.mu / convMu 时也能调。
func (p *ProcSupervisor) wakeDeliveries(sessionID string) {
	if p != nil && p.sessionSettled != nil {
		p.sessionSettled(sessionID)
	}
}

// dropTUIBlockedLocked 去掉这个会话「在等你回答」的状态（持 p.mu）；原来真在等的才叫醒等着的送达，并回报原来在不在等。
func (p *ProcSupervisor) dropTUIBlockedLocked(sessionID string) bool {
	_, had := p.tuiBlocked[sessionID]
	if had {
		delete(p.tuiBlocked, sessionID)
		p.wakeDeliveries(sessionID)
	}
	return had
}

// dropRequeuedLocked 清掉某会话残留的 requeued 标记（worker 退出时调，不依赖 q.order——它此时可能已空）。
func (q *termDeliveryQueue) dropRequeuedLocked(sid string) {
	prefix := sid + "\x00"
	for k := range q.requeued {
		if strings.HasPrefix(k, prefix) {
			delete(q.requeued, k)
		}
	}
}

func (q *termDeliveryQueue) work(l *RelayLink, sid string) {
	q.mu.Lock()
	wake := make(chan struct{}, 1)
	q.kick[sid] = wake
	q.mu.Unlock()
	var retry deliveryRetryState
	type busyState struct {
		since   time.Time
		attempt int
	}
	busy := map[string]busyState{}
	for {
		q.mu.Lock()
		lane := q.lanes[sid]
		var cmd wire.TermDeliver
		// Interjections may pass queue entries that have not yet been handed off.
		for _, id := range q.order[sid] {
			if c, ok := lane[id]; ok && c.WhenBusy == "interject" {
				cmd = c
				break
			}
		}
		if cmd.DeliveryID == "" {
			for _, id := range q.order[sid] {
				if c, ok := lane[id]; ok {
					cmd = c
					break
				}
			}
		}
		if cmd.DeliveryID == "" {
			for _, id := range q.order[sid] {
				delete(q.last, sid+"\x00"+id)
				delete(q.deadlines, sid+"\x00"+id)
			}
			delete(q.lanes, sid)
			delete(q.order, sid)
			delete(q.kick, sid)
			q.dropRequeuedLocked(sid)
			q.mu.Unlock()
			return
		}
		var inputDeadline time.Time
		if dl, ok := q.deadlines[sid+"\x00"+cmd.DeliveryID]; ok {
			inputDeadline = dl
			remaining := dl.Sub(l.sup.deliveryTime()).Milliseconds()
			cmd.DeadlineInMs = &remaining
		}
		q.mu.Unlock()
		if ds := l.sup.acpSessionFor(sid); ds != nil {
			// 起会话窗口里到的送达：会话登记成 DSH 的 ACP 对象之后交给它，后续回报由对象自己上行。
			if !l.sup.promptOrder.submit(sid, true, func() { ds.Deliver(cmd) }) {
				l.emitDelivery(wire.TermDelivered{SessionID: sid, DeliveryID: cmd.DeliveryID, Outcome: wire.DeliverFailed, Reason: wire.DeliverReasonNotSent})
			}
			q.mu.Lock()
			delete(q.lanes[sid], cmd.DeliveryID)
			delete(q.last, sid+"\x00"+cmd.DeliveryID)
			delete(q.deadlines, sid+"\x00"+cmd.DeliveryID)
			for i, id := range q.order[sid] {
				if id == cmd.DeliveryID {
					q.order[sid] = append(q.order[sid][:i], q.order[sid][i+1:]...)
					break
				}
			}
			q.mu.Unlock()
			continue
		}
		if b, ok := busy[cmd.DeliveryID]; ok && !l.sup.deliveryTime().Before(b.since.Add(2*time.Minute)) {
			res := l.sup.finishBusyDelivery(cmd, b.attempt)
			l.emitDelivery(res)
			q.mu.Lock()
			delete(q.lanes[sid], cmd.DeliveryID)
			delete(q.last, sid+"\x00"+cmd.DeliveryID)
			delete(q.deadlines, sid+"\x00"+cmd.DeliveryID)
			q.mu.Unlock()
			delete(busy, cmd.DeliveryID)
			continue
		}
		result := make(chan wire.TermDelivered, 1)
		var watch func()
		if !l.sup.promptOrder.submit(sid, true, func() {
			result <- l.sup.deliverOnceOpts(cmd, deliverOpts{watch: &watch}, func() { l.noteTurnStarted(wire.TurnStarted{SessionID: sid, Generation: cmd.Generation}) })
		}) {
			l.emitDelivery(wire.TermDelivered{SessionID: sid, DeliveryID: cmd.DeliveryID, Outcome: "failed", Reason: "queue_full"})
			q.mu.Lock()
			delete(q.lanes[sid], cmd.DeliveryID)
			delete(q.last, sid+"\x00"+cmd.DeliveryID)
			delete(q.deadlines, sid+"\x00"+cmd.DeliveryID)
			for i, id := range q.order[sid] {
				if id == cmd.DeliveryID {
					q.order[sid] = append(q.order[sid][:i], q.order[sid][i+1:]...)
					break
				}
			}
			q.mu.Unlock()
			continue
		}
		res := <-result
		if res.Outcome == wire.DeliverWaiting && res.Reason == wire.WaitBusy {
			b := busy[cmd.DeliveryID]
			if b.since.IsZero() {
				b.since = l.sup.deliveryTime()
			}
			b.attempt = res.Attempt
			busy[cmd.DeliveryID] = b
		}
		pendingHook := res.Outcome == wire.DeliverWaiting && res.Reason == interjectPendingStage
		if pendingHook {
			// 钩子待取：relay 声明了能力位才报 waiting_tool，否则照旧留空（旧 relay 不认识这个原因）。
			res.Reason, res.Via = "", "hook"
			if l.waitToolCap.Load() {
				res.Reason = wire.WaitTool
			}
		}
		// 借来的代际只对借出那一轮有效：轮已结束，先作废这一帧，再让 relay 重新握手。
		expiredJoin := res.Outcome == wire.DeliverWaiting && res.Reason == wire.WaitTurn && cmd.Join && res.Via == codexDeliveryVia
		changed := retry.changed(res)
		if changed {
			l.logDelivery("结果", sid, cmd.DeliveryID, zap.String("outcome", res.Outcome), zap.String("reason", res.Reason))
			if !expiredJoin {
				l.emitDelivery(res)
			}
		}
		if watch != nil {
			watch() // 要在 waitWritten 之前：它等的终态由观察写进账本
		}
		q.mu.Lock()
		q.last[sid+"\x00"+cmd.DeliveryID] = res
		q.mu.Unlock()
		if res.Outcome == wire.DeliverWritten && !cmd.NativeQueue {
			if !q.waitWritten(l, sid, cmd, wake) {
				return
			}
		}
		// ready 带着轮次标记只可能来自「放弃过的代际」（I10）：这一帧到此为止，换帧由 relay 重新握手。
		if expiredJoin || pendingHook || res.Outcome != wire.DeliverWaiting && res.Outcome != wire.DeliverReady || res.Outcome == wire.DeliverWaiting && res.Reason == wire.WaitTurnNoInterject || res.Outcome == wire.DeliverReady && cmd.Generation != "" {
			delete(busy, cmd.DeliveryID)
			// 已提交、失败或静态拒绝并入：这一帧到此为止；换帧由 relay 重新发起。
			q.mu.Lock()
			if pendingHook {
				if key := sid + "\x00" + cmd.DeliveryID; q.requeued[key] {
					// Stop already changed this in-flight handoff back to
					// ordinary delivery. Keep its original queue position.
					delete(q.requeued, key)
					delete(q.last, key)
					q.mu.Unlock()
					continue
				}
			}
			delete(q.lanes[sid], cmd.DeliveryID)
			delete(q.last, sid+"\x00"+cmd.DeliveryID)
			delete(q.deadlines, sid+"\x00"+cmd.DeliveryID)
			for i, id := range q.order[sid] {
				if id == cmd.DeliveryID {
					q.order[sid] = append(q.order[sid][:i], q.order[sid][i+1:]...)
					break
				}
			}
			q.mu.Unlock()
			if expiredJoin && changed {
				l.emitDelivery(res)
			}
			continue
		}
		var busyDeadline time.Time
		if b, ok := busy[cmd.DeliveryID]; ok {
			busyDeadline = b.since.Add(2 * time.Minute)
		}
		if !inputDeadline.IsZero() && (busyDeadline.IsZero() || inputDeadline.Before(busyDeadline)) {
			busyDeadline = inputDeadline
		}
		if !q.waitReady(l.sup.ctx, l.sup, sid, res, wake, busyDeadline) {
			q.mu.Lock()
			for _, id := range q.order[sid] {
				delete(q.last, sid+"\x00"+id)
				delete(q.deadlines, sid+"\x00"+id)
			}
			delete(q.lanes, sid)
			delete(q.order, sid)
			delete(q.kick, sid)
			q.dropRequeuedLocked(sid)
			q.mu.Unlock()
			return
		}
	}
}

// finishBusyDelivery records a timeout only while no text is in the agent.
func (p *ProcSupervisor) finishBusyDelivery(cmd wire.TermDeliver, attempt int) wire.TermDelivered {
	res := wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Generation: cmd.Generation, Outcome: wire.DeliverFailed, Reason: "busy_exhausted", Erased: true, Attempt: attempt, Via: "pty"}
	ps, _ := p.deliveryTarget(cmd.SessionID)
	if ps == nil {
		res.Reason = "session_ended"
		return res
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	ledger, err := loadDeliveryLedger(p.deliveryDir(cmd.SessionID))
	if err != nil || len(ledger.Entries) >= 500 {
		res.Reason = "ledger_unavailable"
		res.Erased = false
		return res
	}
	found := false
	for i := range ledger.Entries {
		e := &ledger.Entries[i]
		if e.ID != cmd.DeliveryID {
			continue
		}
		if e.Stage != "waiting" {
			res.Outcome, res.Reason, res.Generation = e.Outcome, e.Reason, e.Generation
			res.Erased = false
			return res
		}
		e.Stage, e.Outcome, e.Reason, e.TerminalAt = "entered", res.Outcome, res.Reason, p.deliveryTime()
		e.Attempt, e.Erased, e.Via = attempt, true, "pty"
		found = true
		break
	}
	if !found {
		ledger.Entries = append(ledger.Entries, deliveryEntry{ID: cmd.DeliveryID, Hash: deliveryHashOf(cmd), Generation: cmd.Generation, Stage: "entered", Outcome: res.Outcome, Reason: res.Reason, Attempt: attempt, Erased: true, Via: "pty", TerminalAt: p.deliveryTime()})
	}
	if saveDeliveryLedger(p.deliveryDir(cmd.SessionID), ledger) != nil {
		res.Reason = "ledger_unavailable"
		res.Erased = false
		return res
	}
	delete(ps.eraseRetries, cmd.DeliveryID)
	return res
}

// waitWritten keeps the session single-flight until the native record pairs or
// the delivery reaches a terminal state. Wakeups also publish waiting status to
// every later item; the ledger remains authoritative across a reconnect.
func (q *termDeliveryQueue) waitWritten(l *RelayLink, sid string, cmd wire.TermDeliver, wake chan struct{}) bool {
	ps, _ := l.sup.deliveryTarget(sid)
	for {
		q.mu.Lock()
		var waiting []wire.TermDelivered
		for _, id := range q.order[sid] {
			other, ok := q.lanes[sid][id]
			if !ok || id == cmd.DeliveryID {
				continue
			}
			key := sid + "\x00" + id
			res := wire.TermDelivered{SessionID: sid, DeliveryID: id, Generation: other.Generation, Outcome: wire.DeliverWaiting, Reason: wire.WaitPrevious}
			if old, ok := q.last[key]; !ok || old.Outcome != res.Outcome || old.Reason != res.Reason {
				q.last[key] = res
				waiting = append(waiting, res)
			}
		}
		q.mu.Unlock()
		for _, res := range waiting {
			l.emitDelivery(res)
		}
		if ps == nil {
			return true
		}
		ps.deliveryMu.Lock()
		ledger, err := loadDeliveryLedger(l.sup.deliveryDir(sid))
		terminal := false
		if err == nil {
			for _, e := range ledger.Entries {
				if e.ID == cmd.DeliveryID && e.Outcome != wire.DeliverWritten {
					terminal = true
					break
				}
			}
		}
		ps.deliveryMu.Unlock()
		if terminal {
			return true
		}
		select {
		case <-l.sup.ctx.Done():
			return false
		case <-wake:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (l *RelayLink) emitDelivery(res wire.TermDelivered) {
	if l.sup != nil && res.Outcome == wire.DeliverDelivered && res.Generation == "" {
		if ps, _ := l.sup.deliveryTarget(res.SessionID); ps != nil {
			ps.noteProgramStatusDelivery(res)
		}
	}
	if f, err := wire.NewFrame(wire.TypeTermDelivered, res); err == nil {
		l.emit(f)
	}
}

func (q *termDeliveryQueue) cancel(l *RelayLink, cmd wire.TermDeliveryCancel) {
	q.mu.Lock()
	pending, queued := q.lanes[cmd.SessionID][cmd.DeliveryID]
	q.mu.Unlock()
	l.logDelivery("取消请求", cmd.SessionID, cmd.DeliveryID, zap.Bool("queued", queued))
	ps, starting := l.sup.deliveryTarget(cmd.SessionID)
	if ps == nil {
		if starting && queued {
			// 会话还在起，这条只在队列里等着、什么都没写：撤掉它，免得登记后又被送出去。
			q.mu.Lock()
			delete(q.lanes[cmd.SessionID], cmd.DeliveryID)
			delete(q.last, cmd.SessionID+"\x00"+cmd.DeliveryID)
			delete(q.deadlines, cmd.SessionID+"\x00"+cmd.DeliveryID)
			q.mu.Unlock()
			l.logDelivery("取消", cmd.SessionID, cmd.DeliveryID, zap.String("when", "starting"))
			l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: wire.DeliverFailed, Reason: "canceled"})
		}
		return
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	dir := l.sup.deliveryDir(cmd.SessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		return
	}
	save := func() error { return saveDeliveryLedger(dir, ledger) }
	if maintainDeliveryLedger(&ledger, l.sup.deliveryTime()) {
		if save() != nil {
			return
		}
	}
	for _, t := range ledger.Tombstones {
		if t.ID == cmd.DeliveryID {
			l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: t.Outcome, Generation: t.Generation})
			return
		}
	}
	at := -1
	entry := deliveryEntry{ID: cmd.DeliveryID, Stage: "canceled", Outcome: wire.DeliverFailed, Reason: "canceled"}
	if queued {
		entry.Hash = deliveryHashOf(pending)
	}
	for i, e := range ledger.Entries {
		if e.ID != cmd.DeliveryID {
			continue
		}
		at = i
		if e.Stage == "waiting" || e.Stage == interjectPendingStage {
			entry.Hash, entry.Generation = e.Hash, e.Generation
			delete(ps.eraseRetries, cmd.DeliveryID)
			break
		}
		if e.Outcome != "" {
			l.emitDelivery(e.report(cmd.SessionID))
			return
		}
		entry.Hash, entry.Generation = e.Hash, e.Generation
		// 写到一半被取消：无从确认前一次的写入有没有到 CLI，记成没确认，不重复任何 PTY 动作。
		entry.Stage, entry.Reason = e.Stage, "not_confirmed"
		break
	}
	if at >= 0 {
		entry.TerminalAt = l.sup.deliveryTime()
		ledger.Entries[at] = entry
	} else {
		if len(ledger.Entries) >= 500 || len(ledger.Tombstones) >= 5000 {
			return
		}
		entry.TerminalAt = l.sup.deliveryTime()
		ledger.Entries = append(ledger.Entries, entry)
	}
	if save() != nil {
		return
	}
	if ps.hookInterject {
		ps.interjectInbox = slices.DeleteFunc(ps.interjectInbox, func(in wire.TermDeliver) bool {
			return in.DeliveryID == cmd.DeliveryID
		})
	}
	q.mu.Lock()
	delete(q.lanes[cmd.SessionID], cmd.DeliveryID)
	delete(q.last, cmd.SessionID+"\x00"+cmd.DeliveryID)
	delete(q.deadlines, cmd.SessionID+"\x00"+cmd.DeliveryID)
	q.mu.Unlock()
	l.emitDelivery(wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: entry.Outcome, Reason: entry.Reason, Generation: entry.Generation})
}

// deliveryWaitFallback 是等待态的兜底重判间隔：正常由「画面变了」叫醒，不靠轮询；
// 这一档只防止事件丢失时永远停着。
const deliveryWaitFallback = 30 * time.Second

// waitReady 等到值得再试一次的时刻：ready 握手等 relay 带着轮次标记重发（kick），
// 等待态等终端画面变化（不轮询）。返回 false 表示 daemon 在退出。
func (q *termDeliveryQueue) waitReady(ctx context.Context, p *ProcSupervisor, sid string, res wire.TermDelivered, kick chan struct{}, busyDeadline time.Time) bool {
	if q.wait != nil {
		return q.wait(ctx, 0)
	}
	var tick chan struct{}
	if ps, _ := p.reviewInjectTarget(sid); ps != nil && res.Outcome == wire.DeliverWaiting {
		tick = ps.outputTick
	}
	delay := deliveryWaitFallback
	if !busyDeadline.IsZero() {
		if remaining := busyDeadline.Sub(p.deliveryTime()); remaining < delay {
			delay = max(remaining, 0)
		}
	}
	select {
	case <-ctx.Done():
		return false
	case <-kick:
	case <-tick:
	case <-time.After(delay):
	}
	return true
}

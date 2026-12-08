package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// ACP only translates writes and response evidence. Queueing, deadlines,
// tombstones and receipt transitions are owned by delivery_core.go.

func (s *acpSession) saveLedgerLocked() error { return s.saveLedger(s.ledgerDir, s.led) }
func (s *acpSession) logLedgerErr(step string, err error) {
	if err != nil {
		s.log.Warn("DSH 送达账本落盘失败", zap.String("session", s.id), zap.String("step", step), zap.String("error", secretText(s.id, err.Error())))
	}
}
func (s *acpSession) deliveryCoreLocked() *deliveryCore {
	return &deliveryCore{
		id: s.id, mu: &s.mu, clock: s.clock, led: &s.led, fifo: &s.fifo, inflight: &s.inflight,
		save:       func() error { err := s.saveLedgerLocked(); s.logLedgerErr("delivery", err); return err },
		closed:     func() bool { return s.state == dshClosed },
		frozen:     func() bool { return s.upgradeFrozen },
		available:  func() bool { return s.state == dshIdle && !s.configuring && !s.upgradeHold },
		waitReason: s.waitReasonLocked, emit: s.emitDelivered, view: func(*deliveryItem, string, string) {},
		filter: func(text string) string { return secretText(s.id, text) },
		start:  s.startDeliveryLocked,
	}
}

// startDeliveryLocked 是送达核心「该写出这一条了」的回调。开轮失败（轮边界被仲裁者拒绝，或拿不到代际）
// 时不写 prompt：回到空闲、这一条以 failed/not_sent 收尾，再让泵处理下一条（R5）。
func (s *acpSession) startDeliveryLocked(it *deliveryItem) {
	s.state = dshRunning
	if err := s.openTurnLocked(it); err != nil {
		s.state = dshIdle
		s.inflight = nil
		s.finishItemLocked(it, wire.DeliverFailed, wire.DeliverReasonNotSent, !it.repl)
		s.pumpLocked()
		return
	}
	go s.writePrompt(it)
}
func (s *acpSession) Deliver(cmd wire.TermDeliver) wire.TermDelivered {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deliveryCoreLocked().accept(cmd)
}
func (s *acpSession) pumpLocked() { s.deliveryCoreLocked().pump() }
func (s *acpSession) waitReasonLocked() string {
	if s.state == dshStarting {
		return wire.WaitStart
	}
	return wire.WaitTurn
}

func (s *acpSession) writePromptBlocks(it *deliveryItem) ([]map[string]any, []string) {
	return promptBlocksWith(it.cmd.Text, it.cmd.Attachments, it.plan, os.ReadFile)
}

func (s *acpSession) writePrompt(it *deliveryItem) {
	if h := s.hooks.beforePromptRead; h != nil {
		h(it.id)
	}
	blocks, sent := s.writePromptBlocks(it)
	s.mu.Lock()
	agentID := s.agentID
	if !slices.Equal(sent, it.plan) && s.state != dshClosed && s.inflight == it && s.turn != nil && s.turn.item == it {
		user := &s.turn.user
		user.Attachments = acpConvAttachments(s.id, it.cmd.Attachments, sent)
		s.proj.DSHUser(user.ProjectionID, user.Text, user.At, user.DeliveryID, user.Source, user.Sender, user.Attachments)
		s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryUserAttachments, TurnID: s.turn.key, Attachments: user.Attachments})
		var downgraded []int
		for i, planned := range it.plan {
			if planned != sent[i] {
				downgraded = append(downgraded, i+1)
			}
		}
		it.plan = sent
		s.log.Warn("ACP 图片读入失败，按文件发送", zap.Ints("attachments", downgraded))
	}
	s.mu.Unlock()
	pd, err := s.peer.Send("session/prompt", map[string]any{"sessionId": agentID, "prompt": blocks})
	// Send 一返回就在锁内置位：撤回从这一刻起看到的就是「已写出」，不会在 Send 返回与置位之间的缝里回 uncertain。
	s.mu.Lock()
	if s.state == dshClosed || s.inflight != it {
		s.mu.Unlock()
		if pd != nil {
			pd.Abandon()
		}
		return
	}
	if err != nil {
		// 整帧写入出了错：可能已经写出了一部分，不能证明没发出。流的完整性也无从确认，所以连对象一起结束
		// （closeLocked 会把这条判 uncertain，不重发）。
		s.closeLocked(dshCloseViaWrite, "write_failed", err.Error(), err)
		s.mu.Unlock()
		s.killProcess()
		return
	}
	it.writeReturned = true
	s.mu.Unlock()
	if h := s.hooks.afterSend; h != nil {
		h(it.id)
	}
	s.mu.Lock()
	if s.state == dshClosed || s.inflight != it {
		s.mu.Unlock()
		pd.Abandon()
		return
	}
	s.deliveryCoreLocked().written(it)
	s.rec.add(s.clock.Now(), "prompt", map[string]any{"deliveryId": it.id, "turn": it.turnKey})
	s.mu.Unlock()
	go s.awaitResponse(it, pd)
}

// awaitResponse 等本次 prompt 的响应：这是送达唯一的确认证据。
func (s *acpSession) awaitResponse(it *deliveryItem, pd *acp.Pending) {
	var result struct {
		StopReason string `json:"stopReason"`
	}
	err := pd.Wait(context.Background(), &result)
	// 响应之前的 session/update 已经按序处理完（读循环顺序处理）；先放行扣住的正文再收尾，持锁时不能碰泵。
	s.flushOutputPumps()
	s.mu.Lock()
	defer func() {
		shapes := s.shapeBacklog
		s.shapeBacklog = nil
		s.mu.Unlock()
		for _, c := range shapes {
			s.reportShape(c)
		}
	}()
	if s.state == dshClosed || s.inflight != it {
		return
	}
	var rpcErr *acp.Error
	switch {
	case err == nil:
		s.completeLocked(it, result.StopReason, nil)
	case errors.As(err, &rpcErr):
		if dshSessionInvalid(rpcErr) {
			s.closeLocked(dshCloseViaStale, "exit_error", agenttext.T(agenttext.ZH, "acp.stale", nil), nil)
			go s.killProcess()
			return
		}
		s.completeLocked(it, "", rpcErr)
	default:
		// 对端断开：对象关闭时会把它判 uncertain，这里什么都不做。
	}
}

// completeLocked 收一轮：stopReason 来自响应；rpcErr 非空是 JSON-RPC 错误。cancelling 与 turn 两个状态走同一条路——
// 取消只是让响应带 cancelled 回来，任何响应都放它回 idle。
func (s *acpSession) completeLocked(it *deliveryItem, stopReason string, rpcErr *acp.Error) {
	s.flushTextLocked()
	var turnState, endReason, outcome, reason string
	switch {
	case rpcErr != nil:
		s.noteArbiterRPCFailure(rpcErr)
		turnState, outcome = wire.ConvTurnDone, wire.DeliverFailed
		reason = wire.DeliverReasonAgentError
		code := dshStoreTurnFailure(s.turn, rpcErr)
		if code == wire.DSRErrorAgentKeyMissing {
			reason = wire.DeliverReasonKeyMissing
			if s.onLocalResult != nil {
				s.onLocalResult(wire.AgentRuntimeKeyLocalMissing)
			}
		}
		endReason = reason
		s.rec.add(s.clock.Now(), "prompt_error", map[string]any{"deliveryId": it.id, "code": rpcErr.Code, "message": truncateACPRunes(secretText(s.id, rpcErr.Message), 300)})
	default:
		outcome = wire.DeliverDelivered
		switch stopReason {
		case "cancelled":
			turnState, endReason = wire.ConvTurnInterrupted, "cancelled"
		case "end_turn":
			turnState = wire.ConvTurnDone
			if s.onLocalResult != nil {
				s.onLocalResult(wire.AgentRuntimeKeyLocalVerified)
			}
		case "max_tokens", "max_turn_requests", "refusal":
			turnState, endReason = wire.ConvTurnDone, stopReason
		default:
			turnState, endReason = wire.ConvTurnDone, "unknown"
			s.rec.add(s.clock.Now(), "unknown_stop", map[string]any{"stopReason": truncateACPRunes(secretText(s.id, stopReason), 64)})
		}
		s.rec.add(s.clock.Now(), "response", map[string]any{"deliveryId": it.id, "stopReason": truncateACPRunes(secretText(s.id, stopReason), 64)})
	}
	if s.cancelKill != nil {
		s.cancelKill.Stop()
		s.cancelKill = nil
	}
	s.cancelWaitsLocked()
	s.closeTurnLocked(turnState, endReason)
	s.inflight = nil
	s.state = dshIdle
	// J2: a late ACP response is source evidence. Provisional uncertainty
	// upgrades once and emits delivered; delivered/failed remain absorbing.
	s.deliveryCoreLocked().finish(it, outcome, reason, true, outcome == wire.DeliverDelivered)
	if outcome == wire.DeliverDelivered {
		s.closeDeliveredAskLocked(it)
	}
	s.pumpLocked()
}

// Closure uses the same reducer; a provisional receipt cannot become failed.
func (s *acpSession) settleLedgerLocked(it *deliveryItem, outcome, reason string) {
	s.deliveryCoreLocked().settle(it, outcome, reason, false)
}
func (s *acpSession) finishItemLocked(it *deliveryItem, outcome, reason string, emit bool) {
	s.deliveryCoreLocked().finish(it, outcome, reason, emit, false)
}
func (s *acpSession) closeDeliveredAskLocked(it *deliveryItem) {
	if it.cmd.Source == wire.DeliverSourceAskReply {
		if waitID, _, err := wire.ParseReplyDeliveryID(it.id); err == nil {
			if w := s.waits[waitID]; w != nil {
				s.closeWaitLocked(w, wire.ConvWaitAnswered)
			}
		}
	}
}

// ── 撤回 ──────────────────────────────────────────────────────────────────────

func (s *acpSession) CancelDelivery(cmd wire.TermDeliveryCancel) wire.TermDelivered {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deliveryCoreLocked().cancel(cmd)
}

// ── REPL 本地提交 ─────────────────────────────────────────────────────────────

// Submit 是 REPL 回车：先进账本（Source=repl，存正文与附件），再进 FIFO。落盘失败不入 FIFO、返回错误。
func (s *acpSession) Submit(text string, attachments []wire.DeliverAttachment) (string, error) {
	return s.submitLocal(text, attachments, nil)
}
func (s *acpSession) submitLocal(text string, attachments []wire.DeliverAttachment, sender *wire.ConvSender) (string, error) {
	if !(deliveryTextValid(text) || text == "" && len(attachments) > 0) || !attachmentsValid(attachments) {
		return "", errors.New("invalid_text")
	}
	now := s.clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return "", errDSHClosed
	}
	if s.upgradeFrozen {
		return "", errDSHUpgrading
	}
	ok, changed := s.led.ledgerRoom(now, s.deliveryCoreLocked().reserved()+1)
	if changed {
		s.logLedgerErr("room", s.saveLedgerLocked())
	}
	if !ok {
		return "", errors.New("ledger_full")
	}
	s.replSeq++
	id := "repl:" + s.runID + ":" + itoa(s.replSeq)
	cmd := wire.TermDeliver{SessionID: s.id, DeliveryID: id, Text: text, Source: "repl", Attachments: attachments}
	it := &deliveryItem{id: id, cmd: cmd, hash: deliveryHashOf(cmd), repl: true, sender: sender, acceptedAt: now, stage: deliveryStageAccepted, attachments: attachments}
	idx, existed, old := s.deliveryCoreLocked().upsert(it, deliveryStageAccepted)
	if err := s.saveLedgerLocked(); err != nil {
		s.deliveryCoreLocked().revert(idx, existed, old)
		return "", err
	}
	s.fifo = append(s.fifo, it)
	s.pumpLocked()
	return id, nil
}

// ── 轮的开合 ──────────────────────────────────────────────────────────────────

// openTurnLocked：从 FIFO 写出一条 prompt 时开一轮（发 conv.turn running，放用户条目）。
func (s *acpSession) openTurnLocked(it *deliveryItem) error {
	if s.turnArbiter == nil {
		s.turnArbiter = newTurnArbiter(s.id, s.vendor, s.ledgerDir, func(f wire.Frame) bool { s.out(f); return true }, s.log)
	}
	runID := s.turnArbiter.currentRun()
	if it.cmd.Generation == "" {
		generation, err := s.turnArbiter.NativeGeneration(runID)
		if err != nil {
			s.logLedgerErr("turn generation", err)
			return err
		}
		it.cmd.Generation = generation
	} else if err := s.turnArbiter.Begin(runID, it.cmd.Generation); err != nil {
		s.logLedgerErr("turn boundary", err)
		return err
	}
	s.turnSeq++
	key := "dsh:" + s.runID + ":" + itoa(s.turnSeq)
	it.turnKey = key
	s.turn = &dshTurn{runID: runID, key: key, item: it, userID: "user:" + it.id}
	s.text = dshTextState{counter: s.text.counter}
	s.thought = dshTextState{counter: s.thought.counter}
	at := s.clock.Now().UnixMilli()
	s.proj.DSHTurnOpen(key, at)
	source := wire.ConvSourceKite
	if it.repl && it.sender == nil {
		source = wire.ConvSourceTerminal
	}
	delivery := it.id
	if it.repl && it.sender == nil {
		delivery = ""
	}
	safeText := secretText(s.id, it.cmd.Text)
	it.plan = acpAttachmentPlan(it.cmd.Attachments, s.imageReadyLocked(), os.Stat)
	atts := acpConvAttachments(s.id, it.cmd.Attachments, it.plan)
	s.proj.DSHUser(s.turn.userID, safeText, at, delivery, source, it.sender, atts)
	if s.turnSeq == 1 && !s.resumed {
		if title := dshTitleFromPrompt(safeText); title != "" {
			s.outFrame(wire.TypeSessionAITitle, wire.SessionAITitle{SessionID: s.id, Title: title})
		}
	}
	var historySender *wire.ConvSender
	if it.sender != nil {
		copy := *it.sender
		copy.Kind, copy.Name = secretText(s.id, copy.Kind), secretText(s.id, copy.Name)
		copy.Role, copy.Class = secretText(s.id, copy.Role), secretText(s.id, copy.Class)
		historySender = &copy
	}
	s.turn.user = dshHistoryFact{Kind: dshHistoryUser, TurnID: key, Text: safeText, At: at, ProjectionID: s.turn.userID,
		Source: source, DeliveryID: delivery, Sender: historySender, Attachments: atts}
	s.recordHistoryLocked(s.turn.user)
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryTurnOpen, TurnID: key})
	return nil
}

func (s *acpSession) closeTurnLocked(state, endReason string) {
	if s.turn == nil {
		return
	}
	key := s.turn.key
	s.proj.DSHTurnClose(key, state, endReason, s.clock.Now().UnixMilli())
	s.backlogChangedLocked()
	s.clearToolOutcomesLocked()
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryTurnClose, TurnID: key, EndReason: endReason, TurnState: state})
	code := "completed"
	if endReason != "" {
		code = endReason
	}
	if s.turn.errorCode != "" {
		code = s.turn.errorCode
	}
	message := tuiSummaryText(string(s.turn.message), tuiSummaryMaxRunes)
	failure := s.turn.failure
	if failure == nil {
		failure = s.turn.rpcFailure
	}
	if s.turn.errorCode == "" && failure != nil {
		code = ""
	}
	if (code == "" || code == "agent_error") && s.turn.rpcFailure != nil {
		failure = s.turn.rpcFailure
	}
	kind := FactTurnSucceeded
	if s.turn.errorCode != "" || failure != nil {
		kind = FactTurnFailed
	}
	if code == "cancelled" {
		kind = FactTurnInterrupted
	}
	s.turnArbiter.observeUntilSettled(Fact{SessionID: s.id, RunID: s.turn.runID, Generation: s.turn.item.cmd.Generation, Kind: kind, Source: "vendor", Code: code, Text: message, Failure: failure})
	s.turn = nil
}

// ── 中断 ──────────────────────────────────────────────────────────────────────

// Cancel 是 Esc / Ctrl+C：中断当前这一轮。发 session/cancel，把待批准的请求以 cancelled 应答，FIFO 不放；
// 等 prompt 的响应（任何 stopReason 或 JSON-RPC 错误）回 idle。30 秒仍无响应结束子进程。
func (s *acpSession) Cancel() error {
	s.mu.Lock()
	if s.state != dshRunning {
		closed := s.state == dshClosed
		s.mu.Unlock()
		if closed {
			return errDSHClosed
		}
		return nil
	}
	s.state = dshCancelling
	agentID := s.agentID
	s.cancelWaitsLocked()
	s.cancelKill = s.clock.AfterFunc(dshCancelKillAfter, s.onCancelKill)
	s.mu.Unlock()
	go func() { _ = s.peer.Notify("session/cancel", map[string]string{"sessionId": agentID}) }()
	return nil
}

func (s *acpSession) onCancelKill() {
	s.mu.Lock()
	if s.state != dshCancelling {
		s.mu.Unlock()
		return
	}
	s.closeLocked(dshCloseViaCancel, "cancel_timeout", agenttext.T(agenttext.ZH, "acp.cancel_timeout", nil), nil)
	s.mu.Unlock()
	s.killProcess()
}

// ── 恢复 ──────────────────────────────────────────────────────────────────────

// restore 在对象建好之后、握手之前读账本与 dsh-state：
//   - 上一个对象留下的 writing / written 而没有终态的条目：可能写出过，一律 not_confirmed(uncertain)，不重发；
//   - REPL 本地、还没写出的消息（stage=fifo）原样回到 FIFO（正文与附件都在账本里），并在 history 里以「待发送」呈现；
//   - 未关闭的提问按完整题面接回来。
//
// 返回要对 relay 回报的 uncertain（握手成功后发出）。
func (s *acpSession) restore() (recovered []wire.TermDelivered, nativeID string, err error) {
	st, serr := loadDSHState(s.ledgerDir)
	if serr != nil {
		// 状态文件读不出来（损坏、读不了）不能当成「没有记录」：续接会落进 resume_no_record，用户看不出真正的原因。
		s.log.Warn("DSH 会话状态读取失败", zap.String("session", s.id), zap.Error(serr))
		return nil, "", fmt.Errorf("%w: %v", errDSHStateCorrupt, serr)
	}
	led, err := loadDeliveryLedger(s.ledgerDir)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.led = led
	s.ignored = st.IgnoredUpdates
	s.restoreHistoryLocked()
	recovered = s.deliveryCoreLocked().restore()
	if len(recovered) > 0 || len(s.led.Entries) > 0 {
		s.logLedgerErr("restore", s.saveLedgerLocked())
	}
	s.recovered = recovered
	nativeID = st.NativeID
	s.nativeIDs = st.NativeIDs
	s.rememberNativeIDLocked(nativeID)
	s.selectedModel = st.SelectedModel
	s.selectedEffort = st.SelectedEffort
	s.asks = st.Asks
	if !st.ClosedAt.IsZero() {
		for i := range s.asks {
			if s.asks[i].ClosedAt.IsZero() {
				s.asks[i].ClosedAt = st.ClosedAt
			}
		}
	}
	s.restoreAsksLocked()
	return recovered, nativeID, nil
}

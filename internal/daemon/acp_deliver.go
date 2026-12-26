package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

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
		id: s.id, initialClass: s.initialClass, mu: &s.mu, clock: s.clock, led: &s.led, fifo: &s.fifo, inflight: &s.inflight,
		held: &s.held, steering: &s.steering, abortSteer: s.abortSteerLocked, steer: s.steerLocked, prompts: &s.turnPrompts, joinReady: s.joinReadyLocked, joinGate: s.joinAllowedLocked, join: s.deliverJoinLocked,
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
	s.turnPrompts = append(s.turnPrompts, it)
	s.lane.submit(func() { s.writePrompt(it) })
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

func (s *acpSession) joinReadyLocked(cmd wire.TermDeliver) bool {
	return cmd.WhenBusy == "interject" && s.turn != nil && s.state == dshRunning &&
		!s.configuring && !s.upgradeHold && !s.upgradeFrozen &&
		(s.sendNowMode == wire.SendNowJoin || s.sendNowMode == wire.SendNowTurnEnd)
}

func (s *acpSession) joinAllowedLocked(cmd wire.TermDeliver) bool {
	return s.joinReadyLocked(cmd) && s.turn.item.cmd.Generation == cmd.Generation
}

func (s *acpSession) deliverJoinLocked(it *deliveryItem) wire.TermDelivered {
	if s.sendNowMode == wire.SendNowJoin && s.unconfirmedJoin == nil && len(s.held) == 0 && !s.hasBlockingPermissionLocked() {
		return s.startJoinLocked(it)
	}
	core := s.deliveryCoreLocked()
	it.stage = deliveryStageHeld
	it.heldNative = s.sendNowMode == wire.SendNowTurnEnd
	idx, existed, previous := core.upsert(it, deliveryStageHeld)
	if err := core.save(); err != nil {
		core.revert(idx, existed, previous)
		it.heldNative = false
		core.finish(it, wire.DeliverFailed, wire.DeliverReasonNotSent, false, false)
	} else {
		s.held = append(s.held, it)
		if it.hasDeadline {
			core.arm(it, s.clock.Now())
		}
	}
	_, entry := s.led.entry(it.id)
	res := core.reply(entry.report(s.id))
	s.steerLocked()
	return res
}

func (s *acpSession) startJoinLocked(it *deliveryItem) wire.TermDelivered {
	core := s.deliveryCoreLocked()
	idx, existed, previous := core.upsert(it, deliveryStageWriting)
	if err := core.save(); err != nil {
		core.revert(idx, existed, previous)
		core.finish(it, wire.DeliverFailed, wire.DeliverReasonNotSent, false, false)
		_, entry := s.led.entry(it.id)
		return core.reply(entry.report(s.id))
	}
	it.stage, it.turnKey = deliveryStageWriting, s.turn.key
	it.plan = acpAttachmentPlan(it.cmd.Attachments, s.imageReadyLocked(), os.Stat)
	it.user = dshHistoryFact{Kind: dshHistoryUserJoin, TurnID: it.turnKey, Text: secretText(s.id, it.cmd.Text),
		At: s.clock.Now().UnixMilli(), ProjectionID: "user:" + it.id, Source: wire.ConvSourceKite,
		DeliveryID: it.id, Attachments: acpConvAttachments(s.id, it.cmd.Attachments, it.plan)}
	s.turnPrompts = append(s.turnPrompts, it)
	s.unconfirmedJoin = it
	s.lane.submit(func() { s.writePrompt(it) })
	return wire.TermDelivered{}
}

func (s *acpSession) releaseHeldLocked() {
	for len(s.held) > 0 && s.sendNowMode == wire.SendNowJoin && s.unconfirmedJoin == nil && !s.hasBlockingPermissionLocked() {
		it := s.held[0]
		if !s.joinAllowedLocked(it.cmd) {
			return
		}
		core := s.deliveryCoreLocked()
		core.remove(it)
		if it.hasDeadline && !s.clock.Now().Before(it.deadline) {
			core.finish(it, wire.DeliverFailed, wire.DeliverReasonTimeout, true, false)
			continue
		}
		s.startJoinLocked(it)
	}
}

func (s *acpSession) returnHeldLocked() {
	// Relay puts each returned item on the staging head.
	for i := len(s.held) - 1; i >= 0; i-- {
		s.finishItemLocked(s.held[i], wire.DeliverFailed, wire.DeliverReasonReturnedToStaged, true)
	}
	s.held = nil
}

func (s *acpSession) closeDeliveryPromptsLocked() {
	s.lane.close()
	for _, it := range s.turnPrompts {
		s.finishItemLocked(it, wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, !it.answeredEarly)
	}
	if s.inflight != nil && len(s.turnPrompts) == 0 {
		s.finishItemLocked(s.inflight, wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, !s.inflight.answeredEarly)
	}
	s.inflight, s.turnPrompts, s.unconfirmedJoin = nil, nil, nil
	s.closeSteerLocked()
	s.returnHeldLocked()
}

func (s *acpSession) reconcileJoinEvidenceLocked() {
	it := s.unconfirmedJoin
	if it == nil || it.acpPending == nil {
		return
	}
	ownSeq, ownOK := it.acpPending.Received()
	var predSeq uint64
	var predOK bool
	if it.predecessor != nil {
		predSeq, predOK = it.predecessor.acpPending.Received()
	}
	if !ownOK && !(predOK && predSeq > it.acpPending.WriteFrom() && (ownSeq == 0 || predSeq < ownSeq)) {
		return
	}
	u := it.user
	s.proj.DSHUser(u.ProjectionID, u.Text, u.At, u.DeliveryID, u.Source, u.Sender, u.Attachments)
	s.recordHistoryLocked(u)
	s.unconfirmedJoin = nil
	it.predecessor = nil
}

func (s *acpSession) writePrompt(it *deliveryItem) {
	if h := s.hooks.beforePromptRead; h != nil {
		h(it.id)
	}
	blocks, sent := s.writePromptBlocks(it)
	s.mu.Lock()
	if s.state == dshClosed {
		s.mu.Unlock()
		return
	}
	agentID := s.agentID
	if it == s.unconfirmedJoin {
		for i := len(s.turnPrompts) - 1; i >= 0; i-- {
			prev := s.turnPrompts[i]
			if prev != it && prev.writeReturned {
				it.predecessor = prev
				break
			}
		}
	}
	if !slices.Equal(sent, it.plan) && s.turn != nil {
		if it == s.turn.item {
			user := &s.turn.user
			user.Attachments = acpConvAttachments(s.id, it.cmd.Attachments, sent)
			s.proj.DSHUser(user.ProjectionID, user.Text, user.At, user.DeliveryID, user.Source, user.Sender, user.Attachments)
			s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryUserAttachments, TurnID: s.turn.key, ProjectionID: user.ProjectionID, Attachments: user.Attachments})
		} else {
			it.user.Attachments = acpConvAttachments(s.id, it.cmd.Attachments, sent)
		}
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
	s.mu.Lock()
	if s.state == dshClosed {
		s.mu.Unlock()
		if pd != nil {
			pd.Abandon()
		}
		return
	}
	if err != nil {
		s.closeLocked(dshCloseViaWrite, "write_failed", err.Error(), err)
		s.mu.Unlock()
		s.killProcess()
		return
	}
	it.writeReturned, it.acpPending = true, pd
	s.mu.Unlock()
	if h := s.hooks.afterSend; h != nil {
		h(it.id)
	}
	s.mu.Lock()
	if s.state == dshClosed {
		s.mu.Unlock()
		pd.Abandon()
		return
	}
	s.deliveryCoreLocked().written(it)
	s.rec.add(s.clock.Now(), "prompt", map[string]any{"deliveryId": it.id, "turn": it.turnKey})
	s.reconcileJoinEvidenceLocked()
	s.releaseHeldLocked()
	s.mu.Unlock()
	go s.awaitResponse(it, pd)
}

func (s *acpSession) awaitResponse(it *deliveryItem, pd *acp.Pending) {
	var result struct {
		StopReason string          `json:"stopReason"`
		Usage      json.RawMessage `json:"usage"`
	}
	err := pd.Wait(context.Background(), &result)
	s.flushOutputPumps()
	s.mu.Lock()
	dshUsage := s.dshUsageReadLocked()
	defer func() {
		shapes := s.shapeBacklog
		s.shapeBacklog = nil
		s.mu.Unlock()
		for _, c := range shapes {
			s.reportShape(c)
		}
		// DSH 一轮结束（成功或出错）都读一次它自己的累计用量；文件读写不占会话锁。
		dshUsage.emit(s)
	}()
	if s.state == dshClosed {
		return
	}
	var rpcErr *acp.Error
	if err != nil && !errors.As(err, &rpcErr) {
		if sequence, _ := pd.Received(); sequence != 0 {
			s.closeLocked(dshCloseViaWrite, "invalid_prompt_response", err.Error(), err)
			go s.killProcess()
		}
		return
	}
	if dshSessionInvalid(rpcErr) {
		s.closeLocked(dshCloseViaStale, "exit_error", agenttext.T(agenttext.ZH, "acp.stale", nil), nil)
		go s.killProcess()
		return
	}
	var turnUsage *wire.Usage
	if len(result.Usage) != 0 {
		var usage map[string]int64
		_ = json.Unmarshal(result.Usage, &usage)
		input, hasInput := usage["inputTokens"]
		output, hasOutput := usage["outputTokens"]
		read, hasRead := usage["cachedReadTokens"]
		write, hasWrite := usage["cachedWriteTokens"]
		if hasInput || hasOutput || hasRead || hasWrite {
			// thoughtTokens 已含在 outputTokens 里（agy 实录：totalTokens = input + cachedRead + output）。
			turnUsage = &wire.Usage{
				InputTokens: max(0, input), OutputTokens: max(0, output),
				CacheReadTokens: max(0, read), CacheCreationTokens: max(0, write),
				ReasoningTokens: min(max(0, usage["thoughtTokens"]), max(0, output)),
			}
		}
		fields := make(map[string]any, len(usage))
		for key, value := range usage {
			switch key {
			case "inputTokens", "outputTokens", "cachedReadTokens", "cachedWriteTokens", "thoughtTokens", "totalTokens":
				fields[key] = max(0, value)
			}
		}
		s.rec.add(s.clock.Now(), "usage", fields)
	}
	if turnUsage != nil {
		dshUsage = nil // 应答自己带了用量就以它为准（经 daemon.turn 入账），不再读累计，免得同一轮记两次
	}
	sequence, _ := pd.Received()
	s.settlePromptLocked(it, result.StopReason, turnUsage, rpcErr, sequence)
}

func agyNotTaken(rpcErr *acp.Error) bool {
	return rpcErr != nil && rpcErr.Code == -32603 && strings.HasPrefix(rpcErr.Message, "Can't add this prompt")
}

func (s *acpSession) settlePromptLocked(it *deliveryItem, stopReason string, usage *wire.Usage, rpcErr *acp.Error, sequence uint64) {
	if s.turn == nil {
		return
	}
	s.flushTextLocked()
	s.reconcileJoinEvidenceLocked()
	outcome, reason := wire.DeliverDelivered, ""
	switch {
	case rpcErr == nil:
		if s.turn.lastSuccess == 0 || sequence >= s.turn.lastSuccess {
			s.turn.lastSuccess, s.turn.stopReason = sequence, stopReason
			// Joined prompts share a generation. Keep usage from the same
			// authoritative response that determines this turn's stop reason.
			s.turn.usage = usage
		}
		s.rec.add(s.clock.Now(), "response", map[string]any{"deliveryId": it.id, "stopReason": truncateACPRunes(secretText(s.id, stopReason), 64)})
	case s.unconfirmedJoin == it && agyNotTaken(rpcErr):
		outcome, reason = wire.DeliverFailed, wire.DeliverReasonNotSent
		it.receiptVia = wire.DeliverViaACPJoinRejected
	default:
		outcome, reason = wire.DeliverFailed, wire.DeliverReasonAgentError
		s.turn.promptError = rpcErr
		if code := dshStoreTurnFailure(nil, rpcErr); code == wire.DSRErrorAgentKeyMissing {
			reason = wire.DeliverReasonKeyMissing
			if s.onLocalResult != nil {
				s.onLocalResult(wire.AgentRuntimeKeyLocalMissing)
			}
		} else {
			// 原因认得出时由随后的 turn.done 带上；relay 不要抢先按笼统的失败结束这一轮。
			it.turnDoneFollows = code != ""
		}
	}
	if rpcErr != nil {
		s.rec.add(s.clock.Now(), "prompt_error", map[string]any{"deliveryId": it.id, "code": rpcErr.Code, "message": truncateACPRunes(secretText(s.id, rpcErr.Message), 300)})
	}
	s.deliveryCoreLocked().finish(it, outcome, reason, true, outcome == wire.DeliverDelivered)
	if outcome == wire.DeliverDelivered {
		s.closeDeliveredAskLocked(it)
	}
	if s.unconfirmedJoin == it {
		s.unconfirmedJoin = nil
	}
	s.turnPrompts = removeDeliveryItem(s.turnPrompts, it)
	if len(s.turnPrompts) == 0 {
		s.closeTurnIfDoneLocked()
	} else {
		s.releaseHeldLocked()
	}
}

func (s *acpSession) closeTurnIfDoneLocked() {
	if s.steering != nil {
		s.awaitSteerBeforeCloseLocked()
		return
	}
	turnState, endReason := wire.ConvTurnDone, ""
	switch s.turn.stopReason {
	case "cancelled":
		turnState, endReason = wire.ConvTurnInterrupted, "cancelled"
	case "end_turn":
		if s.onLocalResult != nil {
			s.onLocalResult(wire.AgentRuntimeKeyLocalVerified)
		}
	case "max_tokens", "max_turn_requests", "refusal":
		endReason = s.turn.stopReason
	default:
		endReason = "unknown"
		if s.turn.lastSuccess == 0 && s.turn.promptError != nil {
			s.noteArbiterRPCFailure(s.turn.promptError)
			switch code := dshStoreTurnFailure(s.turn, s.turn.promptError); code {
			case wire.DSRErrorAgentKeyMissing:
				endReason = wire.DeliverReasonKeyMissing
			case "":
				endReason = wire.DeliverReasonAgentError
			default:
				endReason = code
			}
		}
	}
	if s.cancelKill != nil {
		s.cancelKill.Stop()
		s.cancelKill = nil
	}
	s.cancelWaitsLocked()
	if s.stopRequested {
		s.returnHeldLocked()
	} else if len(s.held) != 0 {
		for _, it := range s.held {
			it.receiptGen, it.cmd.Generation, it.stage = it.cmd.Generation, "", deliveryStageAccepted
		}
		s.fifo = append(s.held, s.fifo...)
		s.held = nil
	}
	s.closeTurnLocked(turnState, endReason)
	s.inflight, s.state = nil, dshIdle
	s.stopRequested, s.forcePending = false, false
	s.pumpLocked()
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
	s.text = dshTextState{}
	s.thought = dshTextState{}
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
	s.convStream.wakeDeferredResync()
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
	s.turnArbiter.observeUntilSettled(Fact{
		SessionID: s.id, RunID: s.turn.runID, Generation: s.turn.item.cmd.Generation,
		Kind: kind, Source: "vendor", Code: code, Text: message, Failure: failure,
		Usage: s.turn.usage, At: s.clock.Now().UTC(), transport: wire.SessionTransportACP,
		usageModel: s.usageModelLocked(),
	})
	s.turn = nil
}

// ── 中断 ──────────────────────────────────────────────────────────────────────

// Cancel 是 Esc / Ctrl+C：中断当前这一轮。发 session/cancel，把待批准的请求以 cancelled 应答，FIFO 不放；
// 等 prompt 的响应（任何 stopReason 或 JSON-RPC 错误）回 idle。30 秒仍无响应结束子进程。
func (s *acpSession) Cancel() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return errDSHClosed
	}
	if s.state == dshRunning || s.state == dshCancelling {
		s.stopRequested = true
		if reply := s.takeForceLocked(); reply != nil {
			// Stop wins over a force still waiting for the steer answer.
			s.forcePending = false
			reply(wire.DeliverReasonForceNotStopped)
		}
	}
	// A turn that already answered and only waits for the steer has nothing left to cancel.
	if s.state == dshRunning && (s.steering == nil || len(s.turnPrompts) != 0) {
		s.cancelTurnLocked(false)
	}
	return nil
}

// ForceHeld cancels the running turn so the waiting messages go now. reply gets the input result,
// at once except while a steered message is unanswered; it runs under s.mu.
func (s *acpSession) ForceHeld(reply func(result string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendNowMode != wire.SendNowTurnEnd || s.state != dshRunning || s.turn == nil || len(s.held) == 0 && s.steering == nil {
		reply(wire.DeliverReasonForceNotStopped)
		return
	}
	if received, _ := s.turn.item.acpPending.Received(); received != 0 {
		reply(wire.DeliverReasonForceNotStopped)
		return
	}
	if s.steering != nil {
		s.forceSteerLocked(reply)
		return
	}
	s.forcePending = true
	s.cancelTurnLocked(true)
	reply("written")
}

func (s *acpSession) cancelTurnLocked(force bool) {
	turn, agentID := s.turn, s.agentID
	s.state = dshCancelling
	s.cancelWaitsLocked()
	s.cancelKill = s.clock.AfterFunc(dshCancelKillAfter, s.onCancelKill)
	s.lane.submit(func() {
		s.mu.Lock()
		closed := s.state == dshClosed
		naturallyEnded := force && s.turn != turn
		if force && turn != nil {
			received, _ := turn.item.acpPending.Received()
			naturallyEnded = naturallyEnded || received != 0
		}
		s.mu.Unlock()
		if !closed && !naturallyEnded {
			_ = s.peer.Notify("session/cancel", map[string]string{"sessionId": agentID})
		}
	})
}

func (s *acpSession) onCancelKill() {
	s.mu.Lock()
	// A timer that had already fired when it was called off must not close the session.
	if s.state != dshCancelling || s.cancelKill == nil {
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

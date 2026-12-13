package daemon

import (
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const claudeForceArmTTL = 2 * time.Minute // 与 relay 的 queueForceMarkTTL 一致

func (p *ProcSupervisor) submitClaudeForceInput(cmd wire.TermInput, data []byte, accepted time.Time) bool {
	if cmd.Intent != wire.TermInputIntentForceQueued || string(data) != "\x1b" {
		return false
	}
	p.mu.Lock()
	ps, _ := p.sessions[cmd.SessionID].(*ptySession)
	vendor := p.sessMeta[cmd.SessionID].vendor
	p.mu.Unlock()
	if ps == nil || carrierFor(vendor) != carrierClaudeTx {
		return false
	}
	if cmd.Via != wire.ConvViaAgent {
		ps.preemptQuestionDrive()
	}
	if !p.promptOrder.submit(cmd.SessionID, true, func() { p.claudeForceQueued(ps, cmd.RequestID, accepted) }) {
		p.emitClaudeForceResult(wire.TermInputResult{
			SessionID: cmd.SessionID, RequestID: cmd.RequestID, Result: "failed", Reason: "timeout",
		})
	}
	return true
}

func (p *ProcSupervisor) emitClaudeForceResult(result wire.TermInputResult) {
	if result.RequestID == "" || len(result.RequestID) > 96 {
		return
	}
	if frame, err := wire.NewFrame(wire.TypeTermInputResult, result); err == nil {
		p.emit(frame)
	}
}

// claudeForceQueued 在 promptOrder 中串行搬运钩子待取的消息，再按一次 ESC。
func (p *ProcSupervisor) claudeForceQueued(ps *ptySession, requestID string, accepted time.Time) {
	result := wire.TermInputResult{SessionID: ps.sessionID, RequestID: requestID, Result: "failed", Reason: "session_unavailable"}
	defer func() { p.emitClaudeForceResult(result) }()
	if current, _ := p.deliveryTarget(ps.sessionID); current != ps {
		return
	}
	if until := ps.claudeForceUntil.Load(); until != 0 {
		if time.Now().UnixNano() < until {
			result.Result, result.Reason = "written", ""
			return
		}
		ps.claudeForceUntil.CompareAndSwap(until, 0)
	}
	deadline := accepted.Add(wire.DeliverReceiptWait - 2*time.Second)
	if !time.Now().Before(deadline) {
		result.Reason = "timeout"
		return
	}
	cmds := p.takeInterjectsForForce(ps)
	if cmds == nil {
		result.Reason = "ledger_unavailable"
		return
	}
	for i, cmd := range cmds {
		if !time.Now().Before(deadline) {
			p.restoreInterjects(ps, cmds[i:])
			result.Reason = "timeout"
			return
		}
		delivery := p.deliverNoHook(cmd)
		if delivery.Outcome != wire.DeliverWritten {
			p.restoreInterjects(ps, cmds[i:])
			result.Reason = delivery.Reason
			if result.Reason == "" {
				result.Reason = wire.WaitTerminal
			}
			return
		}
		p.emitDeliveryResult(delivery)
		if !wire.IsNativeQueuedReason(delivery.Reason) {
			p.restoreInterjects(ps, cmds[i+1:])
			result.Result, result.Reason = "written", ""
			return
		}
	}

	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	err := p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		if ps.closed.Load() || ps.waitDone.Load() {
			return nil
		}
		entries, _, _ := claudeQueueRegion(ps.screenRaw())
		if !time.Now().Before(deadline) {
			result.Reason = "timeout"
			return nil
		}
		if len(entries) == 0 {
			result.Reason = "nothing_queued"
			return nil
		}
		before := ps.lastConvTurn.Load()
		turnID := new(string)
		if before != nil {
			turnID = &before.TurnID
		}
		if err := ps.WriteInput([]byte{0x1b}); err != nil {
			return err
		}
		until := time.Now().Add(claudeForceArmTTL).UnixNano()
		ps.claudeForceTurn.Store(turnID)
		ps.claudeForceUntil.Store(until)
		// 写键期间可能已收到轮次边界。onConvTurn 先保存边界再检查上弦，这里补查尚未上弦时到的边界。
		if after := ps.lastConvTurn.Load(); after != nil && after != before && (after.State != wire.ConvTurnRunning || after.TurnID != *turnID) {
			ps.claudeForceUntil.CompareAndSwap(until, 0)
		}
		result.Result, result.Reason = "written", ""
		return nil
	})
	if err != nil {
		result.Reason = "write_failed"
		p.log.Warn("写 Claude 强制送达 ESC 失败", zap.String("session", ps.sessionID), zap.Error(err))
	}
}

// takeInterjectsForForce 返回 nil 表示账本不可用；空但非 nil 表示没有待搬运的条目。
func (p *ProcSupervisor) takeInterjectsForForce(ps *ptySession) []wire.TermDeliver {
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	cmds := make([]wire.TermDeliver, 0, len(ps.interjectInbox))
	if len(ps.interjectInbox) == 0 {
		return cmds
	}
	dir := p.deliveryDir(ps.sessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		return nil
	}
	var remaining []wire.TermDeliver
	for _, cmd := range ps.interjectInbox {
		_, entry := ledger.entry(cmd.DeliveryID)
		if entry == nil || entry.Stage != interjectPendingStage {
			remaining = append(remaining, cmd)
			continue
		}
		entry.Stage, entry.Outcome, entry.Reason = "waiting", "", ""
		cmds = append(cmds, cmd)
	}
	if len(cmds) == 0 {
		return cmds
	}
	if saveDeliveryLedger(dir, ledger) != nil {
		return nil
	}
	ps.interjectInbox = remaining
	if ps.pairer != nil {
		for _, cmd := range cmds {
			ps.pairer.Forget(cmd.DeliveryID)
		}
	}
	return cmds
}

func (p *ProcSupervisor) restoreInterjects(ps *ptySession, cmds []wire.TermDeliver) {
	if len(cmds) == 0 {
		return
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	dir := p.deliveryDir(ps.sessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		p.log.Warn("读取钩子收件箱账本失败", zap.String("session", ps.sessionID), zap.Error(err))
		return
	}
	var restored []wire.TermDeliver
	for _, cmd := range cmds {
		_, entry := ledger.entry(cmd.DeliveryID)
		if entry == nil || entry.Stage != "waiting" {
			continue // 已提交或无法确认的条目继续走原生配对，不能再交给钩子。
		}
		entry.Stage, entry.Outcome, entry.Reason, entry.Via = interjectPendingStage, wire.DeliverWaiting, interjectPendingStage, "hook"
		restored = append(restored, cmd)
	}
	if len(restored) == 0 {
		return
	}
	if err := saveDeliveryLedger(dir, ledger); err != nil {
		p.log.Warn("恢复钩子收件箱账本失败", zap.String("session", ps.sessionID), zap.Error(err))
		return
	}
	ps.interjectInbox = append(restored, ps.interjectInbox...)
	if ps.pairer != nil {
		for _, cmd := range restored {
			ps.pairer.ExpectInterject(pairExpectation{ID: cmd.DeliveryID, Text: cmd.Text, Sender: convSenderOf(cmd.Source)})
		}
	}
}

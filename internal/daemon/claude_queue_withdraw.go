package daemon

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 撤回 Claude 自己排队里的话（用户 2026-11-07 定：撤回 = 排队里的话全部退回待发送）。
//
// Claude 的排队只能整体弹回输入框：按 ↑，记录里每句一行 popAll（与停止时撤回同一个键，见 stop_withdraw.go）。
// 弹回之后把输入框删净，再把各句按原先后交给 relay，由它放回待发送。认得出是云鸢送的那几条在本地结案为
// 「已撤回」，不再等它们出现在记录里。

// queueWithdrawWait：按 ↑ 后等记录里出现全部 popAll 的上限。
const queueWithdrawWait = 2 * time.Second

func (p *ProcSupervisor) handleQueueWithdraw(cmd wire.TermQueueWithdraw) wire.TermQueueWithdrawResult {
	res := wire.TermQueueWithdrawResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Outcome: wire.QueueWithdrawUnavailable}
	ps, _ := p.deliveryTarget(cmd.SessionID)
	if ps == nil || ps.closed.Load() || ps.terminalEnding() {
		res.Reason = wire.QueueWithdrawSessionEnded
		return res
	}
	if cs := p.codexProtoOf(ps); cs != nil {
		return p.codexWithdrawQueue(ps, cs, cmd)
	}
	if wire.VendorOf(ps.convVendor) != "claude-code" || ps.convProj == nil {
		res.Reason = wire.QueueWithdrawUnsupported
		return res
	}
	if ps.convProj.NativeQueued() == 0 {
		res.Reason = wire.QueueWithdrawNothing
		return res
	}
	// 与送达事务互斥：撤回期间不能有别的消息往输入框里写。
	deadline := time.Now().Add(2 * time.Second)
	for !ps.deliveryMu.TryLock() {
		if !time.Now().Before(deadline) {
			res.Reason = wire.QueueWithdrawInputBusy
			return res
		}
		time.Sleep(termLockPoll) // poll-ok: 送达锁没有可等的通知，最多轮询 2 秒，拿不到就回 input_busy
	}
	defer ps.deliveryMu.Unlock()
	if ps.closed.Load() || ps.terminalEnding() {
		res.Reason = wire.QueueWithdrawSessionEnded
		return res
	}
	if ps.convProj.NativeQueued() == 0 {
		res.Reason = wire.QueueWithdrawNothing
		return res
	}
	var texts []string
	reason, ran := "", false
	err := p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		ran = true
		// 停在提问 / 审批 / 菜单上：↑ 会在那上面挪选项，不是弹回排队。
		if len(inputBlockers(ps)) > 0 {
			reason = wire.QueueWithdrawAsking
			return errors.New(reason)
		}
		// 输入框里有用户没发出的字：↑ 会动到它，弹回的话也会和它混在一起删不干净。
		box, readable := ps.deliveryInputBox("claude-code")
		if !readable || box != "" {
			reason = wire.QueueWithdrawInputBusy
			return errors.New(reason)
		}
		ps.convProj.TakePopped() // 之前（停止时）撤回的不算这一次
		ps.noteInput()
		if _, err := ps.backend().Write([]byte(stopWithdrawKey)); err != nil {
			reason = wire.QueueWithdrawUnavailable
			return err
		}
		end := time.Now().Add(queueWithdrawWait)
		for ps.convProj.NativeQueued() > 0 && time.Now().Before(end) {
			time.Sleep(50 * time.Millisecond) // poll-ok: 主信号是记录里的 popAll（排队计数归零）；记录由文件跟随异步读入，这里只兜底等上限
		}
		texts = ps.convProj.TakePopped()
		if len(texts) == 0 {
			reason = wire.QueueWithdrawUnconfirmed
			return errors.New(reason)
		}
		res.InputCleared = p.clearWithdrawnInput(ps, texts)
		return nil
	})
	if reason == "" && (!ran || err != nil) {
		reason = wire.QueueWithdrawUnavailable
	}
	if reason != "" {
		res.Reason = reason
		return res
	}
	res.Items = p.settleWithdrawnQueue(ps, texts)
	res.Outcome = wire.QueueWithdrawn
	return res
}

// clearWithdrawnInput 删净弹回输入框的文字（各句以换行相连），并核对输入框确实空了。
// 第一遍按记录里的原文算按键数；没删净再按输入框里看得到的字数补一遍。
func (p *ProcSupervisor) clearWithdrawnInput(ps *ptySession, texts []string) bool {
	n := len(texts) - 1
	for _, t := range texts {
		n += utf8.RuneCountInString(t)
	}
	for _, extra := range []int{0, 16} {
		if _, err := ps.backend().Write([]byte(eraseInputBytes("claude-code", n+extra))); err != nil {
			return false
		}
		box, ok := p.pollBox(ps, "claude-code", time.Now().Add(termLockStepTimeout), func(b string, ok bool) bool { return ok && b == "" })
		if ok {
			return true
		}
		n = utf8.RuneCountInString(box)
	}
	return false
}

// settleWithdrawnQueue 把弹回的各句对上云鸢的送达，并把对上的那几条在本地结案为「已撤回」。
// 调用方持 ps.deliveryMu。先按正文对（同一句话只对最早的一条）；剩下的按先后对（排队与送达都是先来先排）。
func (p *ProcSupervisor) settleWithdrawnQueue(ps *ptySession, texts []string) []wire.TermQueueWithdrawItem {
	items := make([]wire.TermQueueWithdrawItem, len(texts))
	for i, t := range texts {
		items[i].Text = t
	}
	dir := p.deliveryDir(ps.sessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		return items
	}
	type queuedEntry struct{ id, gen, norm string }
	var queued []queuedEntry
	for _, e := range ledger.Entries {
		if e.Outcome != wire.DeliverWritten || !wire.IsNativeQueuedReason(e.Reason) {
			continue
		}
		text, pending := ps.convPairing.Text(e.ID)
		if !pending {
			continue // 已经配上（智能体刚收走）或已放弃，不归这次撤回
		}
		queued = append(queued, queuedEntry{e.ID, e.Generation, convproj.NormalizeUserText(text)})
	}
	used := make([]bool, len(queued))
	for i, t := range texts {
		norm := convproj.NormalizeUserText(t)
		for j, q := range queued {
			// 带附件的消息，排队里的正文后面还跟着附件路径行。
			if !used[j] && (q.norm == norm || q.norm != "" && strings.HasPrefix(norm, q.norm)) {
				used[j], items[i].DeliveryID = true, q.id
				break
			}
		}
	}
	j := 0
	for i := range items {
		if items[i].DeliveryID != "" {
			continue
		}
		for j < len(queued) && used[j] {
			j++
		}
		if j == len(queued) {
			break
		}
		used[j], items[i].DeliveryID = true, queued[j].id
	}
	var settled []queuedEntry
	for j, q := range queued {
		if used[j] && ledger.advance(q.id, wire.DeliverFailed, "withdrawn", p.deliveryTime(), false) {
			settled = append(settled, q)
		}
	}
	if len(settled) == 0 || saveDeliveryLedger(dir, ledger) != nil {
		return items
	}
	for _, q := range settled {
		// 不再等它出现在记录里：撤掉配对，叫停在等它的那个配对协程。
		ps.convPairing.Forget(q.id)
		if ch := ps.pairs.get(q.id); ch != nil {
			select {
			case ch <- pairWithdrawn:
			default:
			}
		}
		p.emitDeliveryResult(wire.TermDelivered{SessionID: ps.sessionID, DeliveryID: q.id, Generation: q.gen, Outcome: wire.DeliverFailed, Reason: "withdrawn", Via: "pty"})
	}
	return items
}

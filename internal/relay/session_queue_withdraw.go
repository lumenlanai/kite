package relay

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/wire"
)

// 撤回还在 Claude 自己排队里的话（用户 2026-11-07 定）：
// 待发送 → 立即发送 → 进 Claude 的排队（等工具间隙或这一轮结束；「强制送达」立刻插进去）→ 撤回 = 排队里的全部退回待发送。
// Claude 只能把排队整体弹回输入框，所以撤回是对话级的：撤下来的各句按原先后放回待发送队首，列表停在「暂停逐条送出」，
// 由用户删掉不要的、再点立即发送——不会因为这一轮刚好结束就又被自动送走。

const queueWithdrawTimeout = 10 * time.Second

type queueWithdrawWait struct {
	machine, session string
	ch               chan wire.TermQueueWithdrawResult
}

func (a *App) inNativeQueue(d sessionDelivery, s Session) bool {
	if d.State != "done" || d.Outcome != wire.DeliverWritten || !wire.IsNativeQueuedReason(d.Reason) {
		return false
	}
	switch a.sessionSendNowMode(s) {
	case wire.SendNowTurnEnd:
		return true
	case wire.SendNowTerminalQueue:
		return a.hub != nil && a.hub.DaemonSupportsQueueWithdraw(s.MachineID)
	default:
		return false
	}
}

// withdrawNativeQueue 让 daemon 撤下排队里的全部话、放回待发送，回放回了几条。调用方不持会话的送达锁。
// 错误码：withdraw_unsupported / machine_offline / withdraw_unconfirmed / withdraw_too_late（排队已被收走）/
// withdraw_input_busy（终端输入框里有没发出的字）/ withdraw_asking（停在提问上）。
func (a *App) withdrawNativeQueue(ctx context.Context, actor string, s Session) (int, error) {
	if a.hub == nil || !a.hub.DaemonOnline(s.MachineID) {
		return 0, errors.New("machine_offline")
	}
	if a.sessionSendNowMode(s) != wire.SendNowTerminalQueue || !a.hub.DaemonSupportsQueueWithdraw(s.MachineID) {
		return 0, errors.New("withdraw_unsupported")
	}
	id := uuid.NewString()
	wait := queueWithdrawWait{machine: s.MachineID, session: s.ID, ch: make(chan wire.TermQueueWithdrawResult, 1)}
	a.queueWithdrawWaits.Store(id, wait)
	defer a.queueWithdrawWaits.Delete(id)
	frame, err := wire.NewFrame(wire.TypeTermQueueWithdraw, wire.TermQueueWithdraw{SessionID: s.ID, RequestID: id})
	if err != nil || !a.hub.SendToDaemon(s.MachineID, frame) {
		return 0, errors.New("machine_offline")
	}
	timer := time.NewTimer(queueWithdrawTimeout)
	defer timer.Stop()
	var res wire.TermQueueWithdrawResult
	select {
	case res = <-wait.ch:
	case <-timer.C:
		return 0, errors.New("withdraw_unconfirmed")
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if a.audit != nil {
		code := res.Outcome
		if res.Reason != "" {
			code = res.Reason
		}
		result, detail := code, ""
		switch code {
		case wire.QueueWithdrawUnsupported:
			result, detail = "unsupported", "reason="+code
		case wire.QueueWithdrawUnconfirmed:
			result, detail = "unconfirmed", "reason="+code
		}
		a.audit.Log(AuditEntry{Kind: "session.queue.withdraw", Actor: actor, MachineID: s.MachineID, SessionID: s.ID, Result: result, Detail: detail})
	}
	if res.Outcome != wire.QueueWithdrawn {
		switch res.Reason {
		case wire.QueueWithdrawNothing:
			return 0, errors.New("withdraw_too_late")
		case wire.QueueWithdrawInputBusy:
			return 0, errors.New("withdraw_input_busy")
		case wire.QueueWithdrawAsking:
			return 0, errors.New("withdraw_asking")
		case wire.QueueWithdrawSessionEnded:
			return 0, errors.New("session_unavailable")
		case wire.QueueWithdrawUnsupported:
			return 0, errors.New("withdraw_unsupported")
		default:
			return 0, errors.New("withdraw_unconfirmed")
		}
	}
	return a.returnWithdrawnToStaged(ctx, actor, s, res.Items)
}

// returnWithdrawnToStaged 把撤下来的各句放回待发送队首，并把对上的送达记录结案为「已撤回」。
// 云鸢送的那几条按送达记录还原（原文、附件、发起人）；终端里敲进排队的只有正文。
func (a *App) returnWithdrawnToStaged(ctx context.Context, actor string, s Session, items []wire.TermQueueWithdrawItem) (int, error) {
	rows, err := a.deliveries.list(ctx, "", s.ID, false)
	if err != nil {
		return 0, err
	}
	byDaemonID := make(map[string]sessionDelivery, len(rows))
	for _, d := range rows {
		byDaemonID[daemonDeliveryID(d)] = d
	}
	now := a.staged.nowMs()
	msgs := make([]stagedq.Message, 0, len(items))
	for _, it := range items {
		m := stagedq.Message{ID: uuid.NewString(), Text: it.Text, At: now, Owner: actor, Source: "web"}
		if d, ok := byDaemonID[it.DeliveryID]; ok && it.DeliveryID != "" {
			// daemon 的结案回执可能已先到：记录照样结案（重复的回执不改任何东西）。
			a.noteSessionDelivered(s.MachineID, wire.TermDelivered{SessionID: s.ID, DeliveryID: it.DeliveryID, Generation: d.Generation, Outcome: wire.DeliverFailed, Reason: "withdrawn"})
			m = returnedStagedMessage(d, m)
		}
		if strings.TrimSpace(m.Text) == "" && len(m.Attachments) == 0 {
			continue
		}
		msgs = append(msgs, m)
	}
	return a.requeueToStaged(ctx, s, msgs)
}

func returnedStagedMessage(d sessionDelivery, m stagedq.Message) stagedq.Message {
	switch {
	case d.MentionText != "":
		m.Text, m.ExpandMentions = d.MentionText, true
	case d.Text != "":
		m.Text = d.Text
	}
	m.Attachments = d.Attachments
	if d.Owner != "" {
		m.Owner = d.Owner
	}
	if d.Source == "mcp" {
		m.Source = "mcp"
		if d.Origin != nil && d.Origin.Kind == wire.OriginSession {
			m.From = d.Origin.SessionID
		}
	}
	return m
}

func (a *App) requeueToStaged(ctx context.Context, s Session, msgs []stagedq.Message) (int, error) {
	if len(msgs) == 0 {
		return 0, nil
	}
	// ReturnQueued never dispatches a new delivery. Avoid reconciling an
	// unrelated unsent row here while the caller may hold deliveryLanes.
	out, before, err := a.staged.apply(ctx, s.ID, stagedq.Op{Kind: stagedq.OpReturnQueued, Messages: msgs})
	if err != nil || !out.OK {
		// 排队已经撤空，话只剩在这里：落不了列表就如实报错，不假装放回去了。
		a.log.Warn("relay: 撤回的话没能放回待发送", zap.String("session", s.ID), zap.Int("count", len(msgs)), zap.String("reason", out.Reason), zap.Error(err))
		return 0, errors.New("withdraw_unconfirmed")
	}
	if out.List.Rev != before.Rev {
		a.pushStaged(s.ID, out.List)
	}
	if before.Mode == wire.StagedModeAuto && out.List.Mode == wire.StagedModeHeld {
		a.noticeStagedHeld(s.ID, stagedq.OpReturnQueued, out.List)
	}
	a.armStagedLease(s.ID, out.List)
	return len(msgs), nil
}

// requeueCarrierReceipt preserves a message before marking its delivery final.
func (a *App) requeueCarrierReceipt(ctx context.Context, s Session, d sessionDelivery, res *wire.TermDelivered) bool {
	if !isACPSession(s) || res.Outcome != wire.DeliverFailed {
		return true
	}
	rejected := res.Reason == wire.DeliverReasonNotSent && res.Via == wire.DeliverViaACPJoinRejected
	returned := res.Reason == wire.DeliverReasonReturnedToStaged ||
		res.Reason == "canceled" && d.Reason == "withdraw_requested" && a.sessionSendNowMode(s) == wire.SendNowTurnEnd
	if !rejected && !returned {
		return true
	}
	if d.Generation == "" || res.Generation != d.Generation || a.staged == nil {
		return false
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("carrier-return:"+s.ID+":"+daemonDeliveryID(d))).String()
	m := returnedStagedMessage(d, stagedq.Message{ID: id, At: a.staged.nowMs(), Owner: d.Owner, Source: "web"})
	if _, err := a.requeueToStaged(ctx, s, []stagedq.Message{m}); err != nil {
		return false
	}
	if returned {
		res.Reason = "withdrawn"
	}
	return true
}

func (a *App) noteQueueWithdrawResult(machineID string, res wire.TermQueueWithdrawResult) {
	value, ok := a.queueWithdrawWaits.Load(res.RequestID)
	if !ok {
		return
	}
	wait := value.(queueWithdrawWait)
	if wait.machine != machineID || wait.session != res.SessionID {
		return
	}
	select {
	case wait.ch <- res:
	default:
	}
}

func withdrawErrorStatus(code string) int {
	switch code {
	case "withdraw_too_late", "withdraw_input_busy", "withdraw_asking", "withdraw_unsupported", "session_unavailable":
		return 409
	case "withdraw_unconfirmed":
		return 504
	}
	return 503
}

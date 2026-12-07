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

// inNativeQueue：这条已写进 Claude、正停在它自己的排队里（还没被收走）。
func inNativeQueue(d sessionDelivery, s Session) bool {
	return wire.VendorOf(s.Vendor) == "claude-code" && d.State == "done" && d.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(d.Reason)
}

// withdrawNativeQueue 让 daemon 撤下排队里的全部话、放回待发送，回放回了几条。调用方不持会话的送达锁。
// 错误码：withdraw_unsupported / machine_offline / withdraw_unconfirmed / withdraw_too_late（排队已被收走）/
// withdraw_input_busy（终端输入框里有没发出的字）/ withdraw_asking（停在提问上）。
func (a *App) withdrawNativeQueue(ctx context.Context, actor string, s Session) (int, error) {
	if a.hub == nil || !a.hub.DaemonOnline(s.MachineID) {
		return 0, errors.New("machine_offline")
	}
	if wire.VendorOf(s.Vendor) != "claude-code" || !a.hub.DaemonSupportsQueueWithdraw(s.MachineID) {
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
		a.audit.Log(AuditEntry{Kind: "session.queue.withdraw", Actor: actor, MachineID: s.MachineID, SessionID: s.ID, Result: code})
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
		}
		if strings.TrimSpace(m.Text) == "" && len(m.Attachments) == 0 {
			continue
		}
		msgs = append(msgs, m)
	}
	if len(msgs) == 0 {
		return 0, nil
	}
	out, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpReturnQueued, Messages: msgs}, nil)
	if err != nil || !out.OK {
		// 排队已经撤空，话只剩在这里：落不了列表就如实报错，不假装放回去了。
		a.log.Warn("relay: 撤回的话没能放回待发送", zap.String("session", s.ID), zap.Int("count", len(msgs)), zap.String("reason", out.Reason), zap.Error(err))
		return 0, errors.New("withdraw_unconfirmed")
	}
	return len(msgs), nil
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

package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/wire"
)

// 暂存消息的一小时截止（D1 @4）：从暂存那一刻起算，到点没送出的就落一行失败(超时)，并从暂存里拿走。
// 只对开了截止继承的会话生效（deadlineInherit）。每分钟扫一轮，自动 / 停止 / 已结束三种模式都扫。

const stagedExpirySweepEvery = time.Minute

// stagedExpired：这条消息的受理时刻到现在已满一小时。
func (a *App) stagedExpired(m stagedq.Message) bool {
	return a.staged.nowMs()-m.At >= sessionDeliveryReplayWindow.Milliseconds()
}

// stagedFailTimeout 用这条消息自己的编号落一行失败(超时)。幂等：同编号已有一行（比如它刚好被送出了）就什么都不做。
func (a *App) stagedFailTimeout(ctx context.Context, s Session, m stagedq.Message) error {
	recipient, found, err := lookupMachineOwner(a.authn, s.MachineID)
	if err != nil {
		return err
	}
	if !found || recipient == "" {
		recipient = m.Owner
	}
	source := stagedSource(m)
	if source == stagedSourceMCPInput {
		source = "mcp"
	}
	origin := &wire.DeliveryOrigin{Kind: wire.OriginSystem}
	if m.From != "" {
		origin = &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: m.From}
	}
	if source == "group" {
		origin = &wire.DeliveryOrigin{Kind: wire.OriginGroup}
	}
	d := sessionDelivery{Owner: m.Owner, Recipient: recipient, SessionID: s.ID, DeliveryID: m.ID, Text: m.Text, Source: source, Origin: origin, Attachments: m.Attachments, CreatedAt: time.UnixMilli(m.At)}
	if m.ExpandMentions && wire.HasMentionToken(m.Text) {
		d.MentionText, d.Text = m.Text, expandMentionTokens(m.Text)
	}
	inserted, err := a.deliveries.insertFailedTimeout(ctx, d)
	if err != nil {
		return err
	}
	if inserted {
		a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: s.ID, Outcome: wire.DeliverFailed, Reason: "timeout"})
	}
	return nil
}

// expireStagedOnce 扫一轮，返回结案了几条。先落送达记录、再从暂存里拿走：中途崩了，下一轮同一编号再走一遍，结果不变。
func (a *App) expireStagedOnce(ctx context.Context) int {
	cutoff := a.staged.nowMs() - sessionDeliveryReplayWindow.Milliseconds()
	cands, err := a.staged.expiredBefore(ctx, cutoff)
	if err != nil {
		a.log.Warn("relay: 扫描到期的暂存消息失败", zap.Error(err))
		return 0
	}
	n := 0
	for _, c := range cands {
		s, ok := a.sessions.Get(c.SessionID)
		if !ok || !deadlineInherit(s) {
			continue
		}
		if err := a.stagedFailTimeout(ctx, s, c.Message); err != nil {
			a.log.Warn("relay: 暂存消息超时结案失败，下一轮再试", zap.String("session", c.SessionID), zap.String("message", c.Message.ID), zap.Error(err))
			continue
		}
		if c.Sent {
			if err := a.staged.markDispatched(ctx, c.SessionID, c.Message.ID); err != nil {
				a.log.Warn("relay: 暂存消息超时结案后标记失败", zap.String("session", c.SessionID), zap.String("message", c.Message.ID), zap.Error(err))
				continue
			}
		} else if _, err := a.stagedDo(ctx, c.SessionID, stagedq.Op{Kind: stagedq.OpExpireItem, ID: c.Message.ID}, nil); err != nil {
			continue
		}
		n++
	}
	return n
}

// runStagedExpiry 每分钟扫一轮到期的暂存消息，并清掉过了有效期的续接请求。
func (a *App) runStagedExpiry(ctx context.Context) {
	a.startSAJobs(ctx, "session.staged.expiry", "session.resume.expiry")
}

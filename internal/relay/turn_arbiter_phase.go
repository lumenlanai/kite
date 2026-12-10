package relay

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// phaseArbiterTurnLifecycle 是 daemon 仲裁者原生开轮（turn.started，代际 d:<sid>:<n>）在 relay 的消费端：
// 校验运行编号、把阶段转到 turn_running、落历史、广播。调用方已持有会话生命周期锁并认证了机器。
type phaseArbiterTurnLifecycle struct{ a *App }

var _ arbiterTurnLifecycle = phaseArbiterTurnLifecycle{}

func (l phaseArbiterTurnLifecycle) ApplyTurnStarted(ctx context.Context, sess Session, inbox TerminalInboxEvent, event wire.TurnStarted) error {
	a := l.a
	// 1. 运行编号不属于当前生命周期：确认后丢弃（计数与日志由 phaseFrameAllowed 负责）。
	if !a.phaseFrameAllowed(inbox.MachineID, event.SessionID, phaseFrameRunID(inbox.Frame), wire.TypeTurnStarted) {
		return nil
	}
	// 2. 不是 daemon 原生代际：relay 签发过的，历史里早有这条开轮；不是 relay 签发的，永久拒绝。
	if !isDaemonGeneration(event.Generation) {
		if a.validateTurnGeneration(event.SessionID, event.Generation) && event.Generation != "" {
			return nil
		}
		return terminalInboxPermanent("turn.started generation was not issued by relay")
	}
	if !wire.ValidateDaemonGeneration(event.Generation, event.SessionID) {
		return terminalInboxPermanent("invalid daemon turn generation")
	}
	// 3. 这一代际已经有 turn.done，或者尚未消费（重放）：不再落第二条。
	if _, found, err := a.sessions.TurnDoneByGeneration(event.SessionID, event.Generation); err != nil {
		return err
	} else if found {
		return nil
	}
	if a.sessions.HasUnconsumedTurnGeneration(event.SessionID, event.Generation) {
		return nil
	}
	// 4. 阶段转换。被拒（比如 relay 自己的一轮正在跑）：只计数、记日志，不落历史。
	_, changed, err := a.sessions.transitionPhase(event.SessionID, phaseTurnStarted, "", event.Generation, nil)
	if errors.Is(err, errNativeUnderRelayTurn) {
		phaseRejectedEvents.WithLabelValues("native_under_relay_turn").Inc()
		a.log.Info("relay: relay 轮正在运行，丢弃重叠的原生开轮",
			zap.String("session", event.SessionID), zap.String("generation", event.Generation))
		return nil
	}
	if err != nil {
		phaseRejectedEvents.WithLabelValues("native_turn_rejected").Inc()
		a.log.Warn("relay: 原生开轮与当前阶段冲突，丢弃",
			zap.String("session", event.SessionID), zap.String("generation", event.Generation), zap.Error(err))
		return nil
	}
	if changed {
		if err := a.publishCurrentPhase(event.SessionID); err != nil {
			return err
		}
	}
	// 5. 落历史：有送达编号走幂等写，否则必写。出错原样返回，由收件箱重试。
	var seq int64
	if inbox.DeliveryID != "" {
		seq, _, err = a.sessions.AppendDurable(event.SessionID, inbox.Frame, inbox.DeliveryID)
	} else {
		seq, err = a.sessions.AppendRequired(event.SessionID, inbox.Frame)
	}
	if err != nil {
		return err
	}
	// 6. 广播。
	frame := inbox.Frame
	frame.Seq = seq
	a.broadcastSessionEvent(event.SessionID, frame)
	return nil
}

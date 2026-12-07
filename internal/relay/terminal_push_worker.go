package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// terminalPushSuppressedByRead is the last server-side boundary before a completion
// notification may reach APNs/FCM.  A web connection means this informational
// notification is created as read; an explicit read after enqueue is caught by the
// durable notification dedupe key.  Actionable session.blocked pushes do not use this
// outbox and remain unaffected.
func (a *App) terminalPushSuppressedByRead(ctx context.Context, event pushEvent) (bool, error) {
	deleted, err := a.operationHooks().Fenced(ctx, event.UserID)
	if err != nil || deleted {
		return deleted, err
	}
	if event.NotifType != "turn.done" && event.NotifType != "session.done" {
		return false, nil
	}
	if a.hub != nil && a.hub.HasWebActor(event.UserID) {
		return true, nil
	}
	if a.notifyStore == nil {
		return false, nil
	}
	return a.notifyStore.IsReadByDedupe(ctx, event.UserID, event.DedupeKey)
}

// 当前部署未安装锁屏推送提供方时，终态通知只在站内投递。
// 这种部署不入队；以前积压下来的意图在认领时直接结案，不再重试。
func (a *App) terminalPushNeverDelivers() bool {
	return a.pushNotifier == nil
}

func (a *App) enqueueTerminalPush(ctx context.Context, event pushEvent, at time.Time) error {
	// Persist independently of current gateway configuration.  During a rolling deploy
	// one relay may temporarily lack the URL/secret; retaining the intent lets a later
	// correctly configured process deliver it instead of making the outage permanent.
	if a.terminalPushOutbox == nil || event.UserID == "" ||
		isDevEscapeActor(event.UserID) || a.terminalPushNeverDelivers() {
		return nil
	}
	if strings.TrimSpace(event.DedupeKey) == "" || len(event.DedupeKey) > 191 {
		return errors.New("terminal push event needs a bounded dedupe key")
	}
	suppressed, err := a.terminalPushSuppressedByRead(ctx, event)
	if err != nil {
		return fmt.Errorf("check terminal notification read state: %w", err)
	}
	if suppressed {
		return nil
	}
	intent, err := newTerminalPushIntent(event, at)
	if err != nil {
		return err
	}
	if err := a.terminalPushOutbox.Put(ctx, intent); err != nil {
		return err
	}
	a.kickSA("terminal.push")
	select {
	case a.terminalPushKick <- struct{}{}:
	default:
	}
	return nil
}

func (a *App) runTerminalPushOutbox(ctx context.Context) {
	a.startSAJobs(ctx, "terminal.push")
}

func (a *App) drainTerminalPushOutbox(ctx context.Context, limit int) int {
	if a.terminalPushOutbox == nil || limit <= 0 {
		return 0
	}
	processed := 0
	for processed < limit && ctx.Err() == nil {
		intent, err := a.terminalPushOutbox.Claim(ctx,
			terminalLeaseClaimOwner(a.terminalPushWorkerID), time.Now(), terminalPushLease)
		if err != nil {
			a.log.Warn("relay: claim terminal push intent 失败", zap.Error(err))
			break
		}
		if intent == nil {
			break
		}
		processed++
		if a.terminalPushNeverDelivers() {
			if err := a.terminalPushOutbox.MarkApplied(ctx, intent.DedupeKey, intent.LeaseOwner, time.Now()); err != nil {
				a.log.Debug("relay: 未配置推送的积压意图结案失败", zap.String("dedupe", intent.DedupeKey), zap.Error(err))
			}
			continue
		}

		// The user may read the station notification after enqueue but before this
		// worker acquires it.  Recheck immediately before the irreversible gateway
		// handoff; a read intent converges to applied without touching APNs/FCM.
		suppressed, readErr := a.terminalPushSuppressedByRead(ctx, intent.Event)
		if readErr != nil {
			reason := ext.TruncateTerminalInboxLog(readErr.Error())
			retryAt := time.Now().Add(terminalInboxRetryDelay(intent.Attempts))
			if releaseErr := a.terminalPushOutbox.Release(ctx, intent.DedupeKey,
				intent.LeaseOwner, reason, retryAt); releaseErr != nil && !errors.Is(releaseErr, errTerminalPushLease) {
				a.log.Warn("relay: release terminal push intent after read-state failure 失败",
					zap.String("dedupe", intent.DedupeKey), zap.Error(releaseErr))
			}
			a.log.Warn("relay: 查询通知已读态失败，推送暂缓重试",
				zap.String("dedupe", intent.DedupeKey), zap.Error(readErr))
			continue
		}
		if suppressed {
			if err := a.terminalPushOutbox.MarkApplied(ctx, intent.DedupeKey,
				intent.LeaseOwner, time.Now()); err != nil {
				a.log.Warn("relay: 已读推送抑制后标记 applied 失败",
					zap.String("dedupe", intent.DedupeKey), zap.Error(err))
			}
			continue
		}

		dispatchCtx, dispatchCancel := context.WithCancel(ctx)
		leaseResult := make(chan error, 1)
		go a.renewTerminalPushLease(dispatchCtx, dispatchCancel, *intent, leaseResult)
		dispatchErr := a.pushNotifier.DispatchSync(dispatchCtx, intent.Event)
		dispatchCancel()
		leaseErr := <-leaseResult
		if leaseErr != nil {
			a.log.Warn("relay: terminal push dispatch lease 丢失，等待新 owner 收敛",
				zap.String("dedupe", intent.DedupeKey), zap.Error(leaseErr))
			continue
		}
		if dispatchErr != nil {
			reason := ext.TruncateTerminalInboxLog(dispatchErr.Error())
			retryAt := time.Now().Add(terminalInboxRetryDelay(intent.Attempts))
			if releaseErr := a.terminalPushOutbox.Release(ctx, intent.DedupeKey,
				intent.LeaseOwner, reason, retryAt); releaseErr != nil && !errors.Is(releaseErr, errTerminalPushLease) {
				a.log.Warn("relay: release terminal push intent 失败", zap.String("dedupe", intent.DedupeKey), zap.Error(releaseErr))
			}
			a.log.Warn("relay: push-gateway 暂未接管，intent 已持久化等待重试",
				zap.String("dedupe", intent.DedupeKey), zap.Int("attempt", intent.Attempts), zap.Error(dispatchErr))
			continue
		}
		if err := a.terminalPushOutbox.MarkApplied(ctx, intent.DedupeKey,
			intent.LeaseOwner, time.Now()); err != nil {
			a.log.Warn("relay: terminal push 已发送但标记 applied 失败；稳定 dedupe 将安全重投",
				zap.String("dedupe", intent.DedupeKey), zap.Error(err))
		}
	}
	return processed
}

func (a *App) renewTerminalPushLease(ctx context.Context, cancel context.CancelFunc,
	intent terminalPushIntent, result chan<- error) {
	err := saRenewUntil(ctx, "terminal.push.renew", terminalPushLease, func(renewCtx context.Context) error {
		return a.terminalPushOutbox.Renew(renewCtx, intent.DedupeKey,
			intent.LeaseOwner, time.Now(), terminalPushLease)
	})
	if err != nil {
		cancel()
	}
	result <- err
}

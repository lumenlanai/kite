package relay

import (
	"cmp"
	"context"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type updateWaitReasons struct {
	current []wire.UpdateWaitReason
	last    []wire.UpdateWaitReason
}

func sameWaitReason(a, b wire.UpdateWaitReason) bool {
	return a.Scope == b.Scope && a.Code == b.Code && a.SessionID == b.SessionID &&
		a.JobID == b.JobID && a.RunID == b.RunID && a.Target == b.Target && a.Count == b.Count
}

// noteUpdateWait records one scope's reasons and returns the machine's reasons
// as they stand right after this write, taken under the same lock. admit, when
// given, is the writer's generation check: it runs under that lock before any
// write, and a stale writer changes nothing and gets ok=false.
func (a *App) noteUpdateWait(machineID, scope string, reasons []wire.UpdateWaitReason, admit ...func() bool) (current []wire.UpdateWaitReason, ok bool) {
	now := a.sessions.now()
	u := &a.upgradeWaiting
	u.reasonMu.Lock()
	for _, admitted := range admit {
		if !admitted() {
			u.reasonMu.Unlock()
			return nil, false
		}
	}
	previous := u.reasons[machineID]
	var merged []wire.UpdateWaitReason
	if previous != nil {
		for _, reason := range previous.current {
			if reason.Scope != scope {
				merged = append(merged, reason)
			}
		}
	}
	for _, reason := range reasons {
		reason.Scope = scope
		if reason.Since.IsZero() {
			reason.Since = now
		}
		if previous != nil {
			for _, old := range previous.current {
				if sameWaitReason(old, reason) {
					reason.Since = old.Since
					break
				}
			}
		}
		merged = append(merged, reason)
	}
	slices.SortFunc(merged, compareWaitReason)
	if previous == nil && len(merged) == 0 || previous != nil && slices.Equal(previous.current, merged) {
		u.reasonMu.Unlock()
		return slices.Clone(merged), true
	}
	next := &updateWaitReasons{current: merged, last: merged}
	if len(merged) == 0 {
		next.last = previous.last
	}
	if u.reasons == nil {
		u.reasons = make(map[string]*updateWaitReasons)
	}
	u.reasons[machineID] = next
	if u.db != nil {
		if u.pendingReasons == nil {
			u.pendingReasons = make(map[string]*updateWaitReasons)
		}
		u.pendingReasons[machineID] = next
	}
	wake := u.reasonWake
	u.reasonMu.Unlock()
	a.log.Info("机器更新等待原因变化", zap.String("machine", machineID), zap.Any("reasons", merged))
	select {
	case wake <- struct{}{}:
	default:
	}
	return slices.Clone(merged), true
}

func compareWaitReason(a, b wire.UpdateWaitReason) int {
	left := [...]string{a.Scope, a.Code, a.SessionID, a.JobID, a.RunID, a.Target}
	right := [...]string{b.Scope, b.Code, b.SessionID, b.JobID, b.RunID, b.Target}
	if byKey := slices.Compare(left[:], right[:]); byKey != 0 {
		return byKey
	}
	return cmp.Compare(a.Count, b.Count)
}

func (u *upgradeWaitingTracker) updateWaitReasons(machineID string) []wire.UpdateWaitReason {
	u.reasonMu.Lock()
	defer u.reasonMu.Unlock()
	if state := u.reasons[machineID]; state != nil {
		return slices.Clone(state.current)
	}
	return nil
}

func (a *App) writeUpdateWaitReasons(ctx context.Context) {
	u := &a.upgradeWaiting
	if u.db == nil {
		return
	}
	u.reasonMu.Lock()
	u.reasonWake = make(chan struct{}, 1)
	wake := u.reasonWake
	u.reasonMu.Unlock()
	retry := schedule.RetryPolicy{Budget: time.Minute, InitialInterval: time.Second}
	for ctx.Err() == nil {
		if err := schedule.Retry(ctx, "machine.update.wait_reasons", retry, func(ctx context.Context) (bool, error) {
			u.reasonMu.Lock()
			machines := make([]string, 0, len(u.pendingReasons))
			for machineID := range u.pendingReasons {
				machines = append(machines, machineID)
			}
			u.reasonMu.Unlock()
			var retryErr error
			for _, machineID := range machines {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if err := u.storeUpdateWaitReasons(ctx, machineID, a.sessions.now()); err != nil {
					a.log.Warn("机器更新等待原因落库失败", zap.String("machine", machineID), zap.Error(err))
					retryErr = err
				}
			}
			return retryErr != nil, retryErr
		}); err != nil {
			continue
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return
		}
	}
}

func (a *App) logUpgradeBlocked(machineID string, reason wire.UpdateWaitReason, source string) {
	a.log.Info("机器更新暂不下发", zap.String("machine", machineID), zap.String("code", reason.Code),
		zap.String("target", reason.Target), zap.Time("nextAt", reason.NextAt), zap.String("source", source))
}

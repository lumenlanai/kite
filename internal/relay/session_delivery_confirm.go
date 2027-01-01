package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// deliveryWaitWritten 回答 d 此刻是否还要等某条「已写入、未送达」的前一条；原因为空就是不用等。只读。
func deliveryWaitWritten(written []sessionDelivery, current Session, hasCurrent, internal bool, d sessionDelivery) (reason, blockedBy string) {
	for _, previous := range written {
		if internal {
			continue
		}
		if previous.CreatedAt.After(d.CreatedAt) || (previous.CreatedAt.Equal(d.CreatedAt) && previous.DeliveryID >= d.DeliveryID) {
			continue
		}
		if d.WhenBusy == "interject" && (previous.WhenBusy != "interject" || wire.IsNativeQueuedReason(previous.Reason) || hasCurrent && isACPSession(current)) {
			continue
		}
		waitReason, blockedBy := deliveryWaitBehind(current, hasCurrent, d, previous)
		if waitReason == "" {
			continue
		}
		return waitReason, blockedBy
	}
	return "", ""
}

// wakeAfterDeliveryConfirmed：前一条确认送到（已写入 / 已送达）并落库后，立即发排着的下一句，不等扫描。
// 下一句可能还没下发过（pending），所以不能用只认 inflight 的 wakeSessionDeliveries。发哪条仍由 sendSessionDelivery 定；
// 它只会记成「在等」的情形这里一律不调用，叫醒不让任何等待原因提前出现。调用方不得持送达锁。
func (a *App) wakeAfterDeliveryConfirmed(sessionID string) {
	s, ok := a.sessions.Get(sessionID)
	if !ok || !phaseCanStartTurn(s) || a.startHeld(s) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := a.deliveries.list(ctx, "", sessionID, true)
	if err != nil {
		return
	}
	written, err := a.deliveries.writtenDeliveries(ctx, sessionID)
	if err != nil {
		return
	}
	for i, d := range rows {
		// 只发还没下发过、没有别的等待原因的行；能排到队首的只有最早一条和立即发送。
		// 下发过的不再补：「已写入」「已送达」紧挨着到时不会连发两帧。
		if d.Attempts != 0 || d.Generation != "" || d.Reason != "" && d.Reason != wire.WaitPrevious || i > 0 && d.WhenBusy != "interject" {
			continue
		}
		// 另一条可能的队首自己在等：sendSessionDelivery 会把 d 记成「等前一条」，留给扫描。
		headWaiting := false
		for j, other := range rows {
			if j != i && (j == 0 || other.WhenBusy == "interject") && other.Outcome == wire.DeliverWaiting && other.Reason != "" {
				headWaiting = true
			}
		}
		internal := a.actionInternalDelivery(d) && d.WhenBusy == "interject"
		if reason, _ := deliveryWaitWritten(written, s, true, internal, d); headWaiting || reason != "" {
			continue
		}
		a.sendSessionDelivery(ctx, d)
	}
}

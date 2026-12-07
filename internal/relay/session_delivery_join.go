package relay

// 并入当前轮：智能体这一轮还在跑时，立即发送与 Codex 原生排队沿用当前这一轮的代际直接写进去
// （判定见 deliveryGateDecision）。 及以前这里被「先能开新一轮」挡住：daemon 每 10 秒回一次 ready、
// relay 每次拒绝开轮，直到 1 小时超时（生产 11-05 单条最多 336 次）。
//
// 并入沿用当前这一轮的代际：daemon 的 noteTurnStarted / 仲裁器 Begin 对同一代际是幂等的，这一轮结束仍按
// 原代际回报，账本不乱。并入的消息没有开轮，所以它写失败 / 没确认时绝不能替这一轮写「结束」。
// cancelDeliveryTurn 是送达失败 / 没确认时撤销「本条开的那一轮」的唯一入口：并入的送达没有开轮，不撤；
// 代际已经结束的也不撤（再写一次结束会把账本从下一轮拉回「已结束」）。
func (a *App) cancelDeliveryTurn(d sessionDelivery, machineID, code, message string) {
	if d.Generation == "" {
		return
	}
	openedBy, open := a.sessions.TurnOpenedBy(d.SessionID, d.Generation)
	if !open || openedBy != daemonDeliveryID(d) {
		return
	}
	a.cancelTurnStartedWith(turnStartBoundary{SessionID: d.SessionID, MachineID: machineID, Generation: d.Generation}, code, message)
}

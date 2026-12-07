package relay

import (
	"context"

	"go.uber.org/zap"
)

// queryTrafficByOwner 取某 owner 某月流量明细：有持久层查 MySQL（已 flush，最多 1min 延迟）；
// 无持久层（内存态）回落当前内存计量按 owner 过滤。
func (a *App) queryTrafficByOwner(ctx context.Context, period, owner string) ([]TrafficUsageRow, error) {
	if a.trafficRepo != nil {
		rows, err := a.trafficRepo.MonthlyByOwner(ctx, period, owner)
		if err != nil {
			a.log.Warn("查询月度流量失败", zap.String("owner", owner), zap.Error(err))
			return nil, err
		}
		return rows, nil
	}
	var out []TrafficUsageRow
	for _, r := range a.traffic.Snapshot() {
		o, _, ownerErr := lookupMachineOwner(a.authn, r.MachineID)
		if ownerErr != nil {
			return nil, ownerErr
		}
		if o == owner {
			out = append(out, TrafficUsageRow{
				Period: period, SessionID: r.SessionID, AccountID: owner,
				MachineID: r.MachineID, Down: r.Down, Up: r.Up,
			})
		}
	}
	return out, nil
}

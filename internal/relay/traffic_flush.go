package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

const trafficFlushInterval = ext.TrafficFlushInterval

// trafficSourceWriteTimeout 是展示用来源明细一次写入的预算。它从 context.Background 派生、与 flush 的上下文无关：
// 来源表被锁住或写得慢，只会让这一批展示数据丢掉，绝不能吃掉权威计费已经用掉 / 还要用的预算。
var trafficSourceWriteTimeout = 2 * time.Second

// recordTrafficSources 把这一批增量记到「来源 × 小时」明细。必须在 traffic_monthly / traffic_daily /
// traffic_entries 都落完之后调用；失败只告警，不影响计费。
func (a *App) recordTrafficSources(rows []TrafficUsageRow) {
	src, ok := a.trafficRepo.(trafficSourceStore)
	if !ok || len(rows) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), trafficSourceWriteTimeout)
	defer cancel()
	if err := src.UpsertSourceHourly(ctx, rows); err != nil {
		a.log.Warn("流量来源明细写入失败（只影响「谁在耗」的展示，不影响计费）", zap.Error(err))
	}
}

// recordOSSTraffic 把一次 OSS 传输的字节记进该 owner 的计费账 traffic_daily（无 session 维度正好
// 适配）。OSS 传输走 daemon↔OSS / web↔OSS 直连、不过 relay WS，与 PTY 转发字节不重叠，直接叠加。owner 空 / 字节
// <=0 忽略。同步执行——文件传输低频（同 flushSessionTraffic 精神），1 行 UPSERT 毫秒级、不堵读循环。
func (a *App) recordOSSTraffic(owner string, bytes int64) {
	if a.trafficLedger == nil || owner == "" || bytes <= 0 {
		return
	}
	if a.trafficBook != nil {
		a.recordOSSLedgerCA2(owner, bytes)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.trafficLedger.RecordDaily(ctx, owner, bytes); err != nil {
		a.log.Warn("OSS 传输流量记账失败（计价容许误差）", zap.String("owner", owner), zap.Int64("bytes", bytes), zap.Error(err))
	}
	if src, ok := a.trafficRepo.(trafficSourceStore); ok {
		fctx, fcancel := context.WithTimeout(context.Background(), trafficSourceWriteTimeout)
		defer fcancel()
		_ = src.AddFileTransferBytes(fctx, owner, bytes) // 只影响「谁在耗」的展示，失败不碍计费
	}
}

// trafficUsageRowsChecked 把会话级流量行 roll-up 成带 period + account 的 usage 行（owner 低频解析，
// 非热路径）。真正无主的 bootstrap 机器仍合法落空 account；查询后端失败则返回 ErrAuthUnavailable，
// 调用方必须保留原始 delta 并重试，不能把「答不出」写成「无主」形成永久错账。
func (a *App) trafficUsageRowsChecked(rows []TrafficRow) ([]TrafficUsageRow, error) {
	period := ext.CurrentTrafficPeriod()
	out := make([]TrafficUsageRow, 0, len(rows))
	for _, r := range rows {
		owner, _, err := lookupMachineOwner(a.authn, r.MachineID)
		if err != nil {
			return nil, err
		}
		out = append(out, TrafficUsageRow{
			Period: period, SessionID: r.SessionID, AccountID: owner,
			MachineID: r.MachineID, Down: r.Down, Up: r.Up,
		})
	}
	return out, nil
}

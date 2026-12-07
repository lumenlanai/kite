package relay

import (
	"context"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// TrafficUsageRow 一条会话月度流量增量（period + 三级归属 + 上下行字节）。flush 时由会话级 TrafficRow
// roll-up（补 period + account owner）而来。
type TrafficUsageRow = ext.TrafficUsageRow

// TrafficRepo 持久化会话月度流量：UpsertDelta 增量累加 + MonthlyByOwner 按 owner 查某月明细（web 三级展示
// roll-up）。nil 实现 = 无持久层（内存计量仅 Snapshot 可查、不落库出账，relay 重启清零）。
type TrafficRepo interface {
	UpsertDelta(ctx context.Context, rows []TrafficUsageRow) error
	MonthlyByOwner(ctx context.Context, period, accountID string) ([]TrafficUsageRow, error)
}

type mysqlTrafficRepo struct {
	pg *MySQLStore
}

// NewMysqlTrafficRepo 构建 MySQL 流量持久层（traffic_monthly 表，迁移 0011 建）。
func NewMysqlTrafficRepo(pg *MySQLStore) *mysqlTrafficRepo {
	return &mysqlTrafficRepo{pg: pg}
}

// UpsertDelta 把每条会话流量增量累加进 traffic_monthly（INSERT ... ON DUPLICATE KEY UPDATE +=）。
// 行数 = 活跃会话数，通常小；逐行执行（一个 flush 周期一次，非热路径）。account/machine 也一并刷新
// （会话归属一旦确定不变，刷新无害、且容错首帧未绑定 owner 后到的情况）。
func (r *mysqlTrafficRepo) UpsertDelta(ctx context.Context, rows []TrafficUsageRow) error {
	for _, row := range rows {
		if _, err := r.pg.db.ExecContext(ctx, `
			INSERT INTO traffic_monthly (period, session_id, account_id, machine_id, bytes_down, bytes_up)
			VALUES (?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE
				bytes_down = bytes_down + VALUES(bytes_down),
				bytes_up   = bytes_up   + VALUES(bytes_up),
				account_id = VALUES(account_id),
				machine_id = VALUES(machine_id)`,
			row.Period, row.SessionID, row.AccountID, row.MachineID, row.Down, row.Up); err != nil {
			return err
		}
	}
	return nil
}

// trafficSourceStore 是可选能力：按来源 × 小时记账，并按计费周期窗口回读。假实现 / 内存态不必提供，
// 调用方用类型断言取用，没有就退回内存计量。
type trafficSourceStore interface {
	// UpsertSourceHourly 把一批增量记到「来源 × 小时」明细上。它只服务「谁在耗」的展示：调用方必须在权威计费
	// （traffic_monthly / traffic_daily / traffic_entries）全部落完之后，再用独立的、带短超时的上下文调它。
	UpsertSourceHourly(ctx context.Context, rows []TrafficUsageRow) error
	// SourcesInWindow 返回某账号在 [start,end) 内各来源的用量（小时刻度，边界误差不超过 1 小时），按用量降序，
	// 最多 trafficSourcesQueryLimit 个；total 是窗口内**全部**来源的合计字节（不受截断影响）。
	SourcesInWindow(ctx context.Context, accountID string, start, end time.Time) (rows []TrafficUsageRow, total int64, err error)
	// AddFileTransferBytes 把一次文件传输的字节记到「文件传输」这个来源上。
	AddFileTransferBytes(ctx context.Context, accountID string, bytes int64) error
}

// fileTransferSourceKey 是文件传输在来源明细里的键。它不是会话，也不是调试页。
const fileTransferSourceKey = ext.FileTransferSourceKey

func (r *mysqlTrafficRepo) UpsertSourceHourly(ctx context.Context, rows []TrafficUsageRow) error {
	hour := time.Now().UTC().Truncate(time.Hour)
	var firstErr error
	for _, row := range rows {
		if row.AccountID == "" || row.SessionID == "" || row.Down+row.Up <= 0 {
			continue
		}
		if _, err := r.pg.db.ExecContext(ctx, `
			INSERT INTO traffic_source_hourly (account_id, hour_start, source_key, machine_id, bytes_down, bytes_up)
			VALUES (?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE
				bytes_down = bytes_down + VALUES(bytes_down),
				bytes_up   = bytes_up   + VALUES(bytes_up),
				machine_id = VALUES(machine_id)`,
			row.AccountID, hour, row.SessionID, row.MachineID, row.Down, row.Up); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (r *mysqlTrafficRepo) AddFileTransferBytes(ctx context.Context, accountID string, bytes int64) error {
	if accountID == "" || bytes <= 0 {
		return nil
	}
	return r.UpsertSourceHourly(ctx, []TrafficUsageRow{{AccountID: accountID, SessionID: fileTransferSourceKey, Down: bytes}})
}

// trafficSourcesQueryLimit 是一次最多取回的来源个数；超出的部分靠 total 补回，不会丢字节。
const trafficSourcesQueryLimit = 200

func (r *mysqlTrafficRepo) SourcesInWindow(ctx context.Context, accountID string, start, end time.Time) ([]TrafficUsageRow, int64, error) {
	from := start.UTC().Truncate(time.Hour)
	var total int64
	if err := r.pg.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(bytes_down+bytes_up),0) FROM traffic_source_hourly
		WHERE account_id=? AND hour_start>=? AND hour_start<?`, accountID, from, end.UTC()).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT source_key, MAX(machine_id), SUM(bytes_down), SUM(bytes_up)
		FROM traffic_source_hourly
		WHERE account_id=? AND hour_start>=? AND hour_start<?
		GROUP BY source_key
		ORDER BY SUM(bytes_down)+SUM(bytes_up) DESC
		LIMIT `+strconv.Itoa(trafficSourcesQueryLimit), accountID, from, end.UTC())
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []TrafficUsageRow
	for rows.Next() {
		u := TrafficUsageRow{AccountID: accountID}
		if err := rows.Scan(&u.SessionID, &u.MachineID, &u.Down, &u.Up); err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}

// MonthlyByOwner 查某 owner 某月的所有会话流量明细（web 三级展示按机器 / 会话 roll-up）。
func (r *mysqlTrafficRepo) MonthlyByOwner(ctx context.Context, period, accountID string) ([]TrafficUsageRow, error) {
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT session_id, machine_id, bytes_down, bytes_up FROM traffic_monthly WHERE period=? AND account_id=?`,
		period, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrafficUsageRow
	for rows.Next() {
		u := TrafficUsageRow{Period: period, AccountID: accountID}
		if err := rows.Scan(&u.SessionID, &u.MachineID, &u.Down, &u.Up); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

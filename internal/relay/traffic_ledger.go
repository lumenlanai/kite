package relay

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// trafficWindowReader sums the samples in the half-open interval [start, end).
type trafficWindowReader interface {
	UsageInWindow(ctx context.Context, owner string, start, end time.Time) (int64, error)
}

// TrafficLedger records PTY and object transfers in the same owner/day totals.
type TrafficLedger interface {
	trafficWindowReader
	RecordDaily(ctx context.Context, owner string, bytes int64) error
}

// dayKeyUTC 把时刻规约到 UTC 日键；完整日聚合复用日账，非零点边界由明细判定。
func dayKeyUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// ── mysql 实现（traffic_daily，迁移 0039）─────────────────────────────────────

type mysqlTrafficLedger struct {
	pg *MySQLStore
	tx *sql.Tx
}

func (l *mysqlTrafficLedger) BindTrafficWindowTx(db *sql.DB, tx *sql.Tx) (ext.TrafficWindowReader, bool) {
	if l.pg == nil || l.pg.db != db {
		return nil, false
	}
	return &mysqlTrafficLedger{pg: l.pg, tx: tx}, true
}

// NewMysqlTrafficLedger 构建 MySQL 计费流水层（traffic_daily 表）。
func NewMysqlTrafficLedger(pg *MySQLStore) *mysqlTrafficLedger {
	return &mysqlTrafficLedger{pg: pg}
}

// RecordDaily 把字节累加进 (owner, 当天 UTC) 桶（INSERT ... ON DUPLICATE KEY UPDATE +=）。
func (l *mysqlTrafficLedger) RecordDaily(ctx context.Context, owner string, bytes int64) error {
	if owner == "" || bytes <= 0 {
		return nil
	}
	return l.recordAt(ctx, owner, bytes, time.Now().UTC())
}

func (l *mysqlTrafficLedger) recordAt(ctx context.Context, owner string, bytes int64, at time.Time) error {
	tx, err := l.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := recordTrafficAtTx(ctx, tx, owner, bytes, at); err != nil {
		return err
	}
	return tx.Commit()
}

func recordTrafficAtTx(ctx context.Context, tx *sql.Tx, owner string, bytes int64, at time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_daily (account_id,day,bytes)
 VALUES (?,?,?) ON DUPLICATE KEY UPDATE bytes=bytes+VALUES(bytes)`, owner, dayKeyUTC(at), bytes); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO traffic_entries (account_id,recorded_at,bytes) VALUES (?,?,?)`, owner, at.UTC(), bytes)
	return err
}

// Whole UTC days use the historical totals; partial boundary days use only
// timestamped entries. Unknown legacy partial-day bytes are never charged to
// a new cycle. One statement gives a consistent snapshot of both ledgers.
func (l *mysqlTrafficLedger) UsageInWindow(ctx context.Context, owner string, start, end time.Time) (int64, error) {
	if owner == "" || !start.Before(end) {
		return 0, nil
	}
	fullStart, fullEnd := trafficFullDays(start, end)
	var sum int64
	var query rowQuerier = l.pg.db
	if l.tx != nil {
		query = l.tx
	}
	err := query.QueryRowContext(ctx, `SELECT
 (SELECT COALESCE(SUM(bytes),0) FROM traffic_daily WHERE account_id=? AND day>=? AND day<?) +
 (SELECT COALESCE(SUM(bytes),0) FROM traffic_entries WHERE account_id=? AND recorded_at>=? AND recorded_at<?
 AND (recorded_at<? OR recorded_at>=?))`, owner, dayKeyUTC(fullStart), dayKeyUTC(fullEnd), owner,
		start.UTC(), end.UTC(), fullStart, fullEnd).Scan(&sum)
	return sum, err
}

func trafficFullDays(start, end time.Time) (time.Time, time.Time) {
	start, end = start.UTC(), end.UTC()
	first := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	if start.After(first) {
		first = first.AddDate(0, 0, 1)
	}
	last := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	return first, last
}

// ── 内存兜底（无 DSN / dev / 单测）────────────────────────────────────────────

// memTrafficLedger 是无持久层时的内存计费账（仿 TrafficMeter 内存回退）。
// now 可注入固定时钟：单测按不同「当天」RecordDaily 以覆盖跨天 / 边界聚合。
type memTrafficLedger struct {
	mu      sync.Mutex
	days    map[string]map[string]int64 // owner → dayKey('2006-01-02') → bytes
	entries map[string][]trafficEntry
	now     func() time.Time
}

func newMemTrafficLedger() *memTrafficLedger {
	return &memTrafficLedger{entries: map[string][]trafficEntry{}, days: map[string]map[string]int64{}, now: time.Now}
}

func (l *memTrafficLedger) RecordDaily(ctx context.Context, owner string, bytes int64) error {
	if owner == "" || bytes <= 0 {
		return nil
	}
	return l.recordAt(ctx, owner, bytes, l.now().UTC())
}

func (l *memTrafficLedger) recordAt(ctx context.Context, owner string, bytes int64, at time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.days[owner]
	if m == nil {
		m = map[string]int64{}
		l.days[owner] = m
	}
	m[dayKeyUTC(at)] += bytes
	l.entries[owner] = append(l.entries[owner], trafficEntry{at: at, bytes: bytes})
	return nil
}

func (l *memTrafficLedger) UsageInWindow(_ context.Context, owner string, start, end time.Time) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !start.Before(end) {
		return 0, nil
	}
	fullStart, fullEnd := trafficFullDays(start, end)
	var sum int64
	for day, b := range l.days[owner] {
		if day >= dayKeyUTC(fullStart) && day < dayKeyUTC(fullEnd) {
			sum += b
		}
	}
	for _, entry := range l.entries[owner] {
		if !entry.at.Before(start) && entry.at.Before(end) && (entry.at.Before(fullStart) || !entry.at.Before(fullEnd)) {
			sum += entry.bytes
		}
	}
	return sum, nil
}

type trafficEntry struct {
	at    time.Time
	bytes int64
}

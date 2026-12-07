package relay

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"go.uber.org/zap"
)

type mcpQuota struct {
	db          *sql.DB
	mu          sync.Mutex
	nextSweepGC time.Time
	swept       map[string]time.Time
}

type mcpQuotaWindow struct {
	name, kind, condition, setting string
	span                           time.Duration
	perBinding                     bool
}

var mcpQuotaWindows = [...]mcpQuotaWindow{
	{"user_minute", "minute", "window_kind='minute' AND service_id=''", "user_calls_per_min", time.Minute, false},
	{"binding_minute", "minute", "window_kind='minute' AND service_id<>''", "binding_calls_per_min", time.Minute, true},
	{"user_day", "day", "window_kind='day'", "user_calls_per_day", 24 * time.Hour, false},
}

func (v mcpLimitValues) quotaLimits() [3]int {
	return [3]int{v.UserCallsPerMin, v.BindingCallsPerMin, v.UserCallsPerDay}
}

func (q *mcpQuota) take(ctx context.Context, limits mcpLimitValues, member, serviceID string) (string, time.Duration, error) {
	for attempt := 1; attempt <= 3; attempt++ {
		window, retry, err := q.takeOnce(ctx, limits, member, serviceID)
		if err == nil {
			if window == "" {
				q.sweep(ctx, member)
			}
			return window, retry, nil
		}
		if attempt == 3 || (!isMySQLErrorNumber(err, 1213) && !isMySQLErrorNumber(err, 1205)) {
			return "", 0, mcpFailure("mcp_quota_unavailable", "")
		}
		delay, cancel := context.WithTimeout(ctx, time.Duration(attempt)*20*time.Millisecond)
		<-delay.Done()
		cancel()
		if ctx.Err() != nil {
			return "", 0, mcpFailure("mcp_quota_unavailable", "")
		}
	}
	return "", 0, mcpFailure("mcp_quota_unavailable", "")
}

func (q *mcpQuota) takeOnce(ctx context.Context, limits mcpLimitValues, member, serviceID string) (string, time.Duration, error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var now int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)`).Scan(&now); err != nil {
		return "", 0, err
	}
	maximum := limits.quotaLimits()
	type counter struct {
		service string
		start   int64
	}
	var counters [len(mcpQuotaWindows)]counter
	// Primary-key order is user minute, service minute, then user day.
	for i, w := range mcpQuotaWindows {
		if maximum[i] == 0 {
			continue
		}
		c := counter{start: now - now%w.span.Milliseconds()}
		if w.perBinding {
			c.service = serviceID
		}
		counters[i] = c
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_call_counters (member, window_kind, service_id, window_start_ms, calls)
			VALUES (?, ?, ?, ?, 1) ON DUPLICATE KEY UPDATE calls = calls + 1`, member, w.kind, c.service, c.start); err != nil {
			return "", 0, err
		}
	}
	for i, w := range mcpQuotaWindows {
		if maximum[i] == 0 {
			continue
		}
		c := counters[i]
		var calls int
		if err := tx.QueryRowContext(ctx, `SELECT calls FROM mcp_call_counters WHERE member=? AND window_kind=? AND service_id=? AND window_start_ms=?`,
			member, w.kind, c.service, c.start).Scan(&calls); err != nil {
			return "", 0, err
		}
		if calls > maximum[i] {
			return w.name, time.Duration(c.start+w.span.Milliseconds()-now) * time.Millisecond, nil
		}
	}
	return "", 0, tx.Commit()
}

func (q *mcpQuota) sweep(ctx context.Context, member string) {
	now := time.Now()
	q.mu.Lock()
	if q.swept == nil {
		q.swept = make(map[string]time.Time)
	}
	if !now.Before(q.nextSweepGC) {
		for id, next := range q.swept {
			if !now.Before(next) {
				delete(q.swept, id)
			}
		}
		q.nextSweepGC = now.Add(time.Hour)
	}
	if now.Before(q.swept[member]) {
		q.mu.Unlock()
		return
	}
	q.swept[member] = now.Add(time.Hour)
	q.mu.Unlock()
	if _, err := q.db.ExecContext(ctx, `DELETE FROM mcp_call_counters WHERE member=? AND window_start_ms <
		CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED) - 172800000
		ORDER BY window_kind, service_id, window_start_ms LIMIT 500`, member); err != nil {
		zap.L().Warn("MCP call counter sweep failed", zap.Error(err))
	}
}

// resetDisabled rechecks the window inside each batch in case another relay
// has already enabled it again.
func (q *mcpQuota) resetDisabled(ctx context.Context, w mcpQuotaWindow) error {
	for {
		result, err := q.db.ExecContext(ctx, `DELETE FROM mcp_call_counters WHERE `+w.condition+
			` AND EXISTS (SELECT 1 FROM mcp_limit_settings WHERE id=1 AND `+w.setting+`=0) LIMIT 1000`)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
	}
}

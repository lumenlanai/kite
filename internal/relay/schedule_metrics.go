package relay

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
)

var scheduleDBCalls = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_calls_total", Help: "Database driver calls by source and kind."}, []string{"source", "kind"})
var scheduleDBRows = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_rows_written_total", Help: "Rows affected by write calls."}, []string{"source"})
var scheduleProbeViolations = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_schedule_probe_violations_total", Help: "Writes or transactions rejected during a probe."}, []string{"task"})
var scheduleLeader = prometheus.NewGauge(prometheus.GaugeOpts{Name: "kite_relay_schedule_leader", Help: "Whether this relay holds the scheduler leader lock."})
var scheduleRuns = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_schedule_runs_total", Help: "Scheduled runs by outcome."}, []string{"task", "outcome"})
var scheduleDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kite_relay_schedule_run_seconds", Help: "Scheduled run duration."}, []string{"task"})
var scheduleIdleTx = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_schedule_idle_tx_total", Help: "Idle runs opening a transaction."}, []string{"task"})
var scheduleExceeded = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_schedule_budget_exceeded_total", Help: "Scheduled runs exceeding per-minute budget."}, []string{"task", "kind"})

type relayScheduleObserver struct{}

func (relayScheduleObserver) DBCall(source, kind string) {
	scheduleDBCalls.WithLabelValues(source, kind).Inc()
}
func (relayScheduleObserver) DBRows(source string, n int64) {
	scheduleDBRows.WithLabelValues(source).Add(float64(n))
}
func (relayScheduleObserver) ProbeViolation(task string) {
	scheduleProbeViolations.WithLabelValues(task).Inc()
}
func (relayScheduleObserver) Run(task, outcome string) {
	scheduleRuns.WithLabelValues(task, outcome).Inc()
}
func (relayScheduleObserver) Duration(task string, seconds float64) {
	scheduleDuration.WithLabelValues(task).Observe(seconds)
}
func (relayScheduleObserver) IdleTransaction(task string) { scheduleIdleTx.WithLabelValues(task).Inc() }
func (relayScheduleObserver) BudgetExceeded(task, kind string) {
	scheduleExceeded.WithLabelValues(task, kind).Inc()
}
func (relayScheduleObserver) Leader(held bool) {
	if held {
		scheduleLeader.Set(1)
	} else {
		scheduleLeader.Set(0)
	}
}

func init() { schedule.SetObserver(relayScheduleObserver{}) }
func scheduleCollectors() []prometheus.Collector {
	return append([]prometheus.Collector{scheduleDBCalls, scheduleDBRows, scheduleProbeViolations, scheduleLeader, scheduleRuns, scheduleDuration, scheduleIdleTx, scheduleExceeded, activeAccounts}, infCollectors()...)
}

var infDBPolicyViolations = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_policy_violations_total", Help: "db policy violations total"}, []string{"table", "rule"})

var infDBTableReads = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_table_reads_total", Help: "db table reads total"}, []string{"table", "class"})

var infDBTableRows = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_table_rows_written_total", Help: "db table rows written total"}, []string{"table"})

var infDBWriteRate = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_table_write_rate_exceeded_total", Help: "db table write rate exceeded total"}, []string{"table"})

var infCacheRequests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_cache_requests_total", Help: "cache requests total"}, []string{"entity", "result"})

var infCacheInvalidations = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_cache_invalidations_total", Help: "cache invalidations total"}, []string{"entity"})

var infCacheEntries = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_cache_entries", Help: "cache entries"}, []string{"entity"})

var infRuntimeFlush = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_runtime_flush_total", Help: "runtime flush total"}, []string{"name", "outcome"})

var infRuntimeDirty = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_runtime_dirty", Help: "runtime dirty"}, []string{"name"})

var infLedgerApply = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_ledger_apply_total", Help: "ledger apply total"}, []string{"ledger", "result"})

var infLedgerHealthy = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_ledger_backend_healthy", Help: "ledger backend healthy"}, []string{"ledger"})

var infLedgerSettle = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_ledger_settle_total", Help: "ledger settle total"}, []string{"ledger", "kind", "outcome"})

var infLedgerOldest = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_ledger_oldest_dirty_seconds", Help: "ledger oldest dirty seconds"}, []string{"ledger"})

var infScheduleRetry = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_schedule_retry_total", Help: "schedule retry total"}, []string{"name", "outcome"})

var infScheduleRenew = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_schedule_renew_total", Help: "schedule renew total"}, []string{"name", "outcome"})

var infNotifierWait = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_notifier_wait_total", Help: "notifier wait total"}, []string{"name", "outcome"})

var infDBRowsEstimate = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_db_table_rows_estimate", Help: "db table rows estimate"}, []string{"table"})

var infDBTableBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_db_table_bytes", Help: "db table bytes"}, []string{"table", "part"})

var infUsageRedisOps = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_usage_redis_ops_total", Help: "usage redis ops total"}, []string{"op", "result"})

var infUsageRedisBreaker = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_usage_redis_breaker_open", Help: "usage redis breaker open"}, []string{})

var infUsageResync = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_usage_resync_total", Help: "usage resync total"}, []string{"reason"})

var infUsageCheckpointLag = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_usage_checkpoint_lag_seconds", Help: "usage checkpoint lag seconds"}, []string{})

var infUsageSummaryWrites = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_usage_summary_writes_total", Help: "usage summary writes total"}, []string{"path", "result"})

func infCollectors() []prometheus.Collector {
	return []prometheus.Collector{infDBRepeatReads, infCacheDivergence, infDBPolicyViolations, infDBTableReads, infDBTableRows, infDBWriteRate, infCacheRequests, infCacheInvalidations, infCacheEntries, infRuntimeFlush, infRuntimeDirty, infLedgerApply, infLedgerHealthy, infLedgerSettle, infLedgerOldest, infScheduleRetry, infScheduleRenew, infNotifierWait, infDBRowsEstimate, infDBTableBytes, infUsageRedisOps, infUsageRedisBreaker, infUsageResync, infUsageCheckpointLag, infUsageSummaryWrites}
}

type relayDBPolicyObserver struct{}

func (relayDBPolicyObserver) Violation(table, rule string) {
	infDBPolicyViolations.WithLabelValues(table, rule).Inc()
}
func (relayDBPolicyObserver) Read(table string, class dbpolicy.Class) {
	infDBTableReads.WithLabelValues(table, string(class)).Inc()
}
func (relayDBPolicyObserver) Write(table string, n int64) {
	if n > 0 {
		infDBTableRows.WithLabelValues(table).Add(float64(n))
	}
}
func (relayDBPolicyObserver) WriteRateExceeded(table string) {
	infDBWriteRate.WithLabelValues(table).Inc()
}

type relayCacheObserver struct{}

func (relayCacheObserver) Request(entity, result string) {
	infCacheRequests.WithLabelValues(entity, result).Inc()
}
func (relayCacheObserver) Invalidate(entity string) {
	infCacheInvalidations.WithLabelValues(entity).Inc()
}
func (relayCacheObserver) Entries(entity string, n int) {
	infCacheEntries.WithLabelValues(entity).Set(float64(n))
}
func (relayScheduleObserver) Renew(name, outcome string) {
	infScheduleRenew.WithLabelValues(name, outcome).Inc()
}
func (relayScheduleObserver) Wait(name, outcome string) {
	infNotifierWait.WithLabelValues(name, outcome).Inc()
}

var infDBRepeatReads = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_db_repeat_reads_total", Help: "Reads from the same source after four within ten seconds."}, []string{"table", "source"})
var infCacheDivergence = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_cache_divergence_total", Help: "Sampled cache values differing from the authoritative loader."}, []string{"entity"})

func (relayDBPolicyObserver) RepeatedRead(table, source string) {
	infDBRepeatReads.WithLabelValues(table, source).Inc()
}
func (relayCacheObserver) Divergence(entity string) { infCacheDivergence.WithLabelValues(entity).Inc() }

func (relayCacheObserver) RuntimeFlush(name, outcome string) {
	infRuntimeFlush.WithLabelValues(name, outcome).Inc()
}
func (relayCacheObserver) RuntimeDirty(name string, n int) {
	infRuntimeDirty.WithLabelValues(name).Set(float64(n))
}
func (relayCacheObserver) LedgerApply(name, result string) {
	infLedgerApply.WithLabelValues(name, result).Inc()
}
func (relayCacheObserver) LedgerHealthy(name string, healthy bool) {
	v := 0.
	if healthy {
		v = 1
	}
	infLedgerHealthy.WithLabelValues(name).Set(v)
}
func (relayCacheObserver) LedgerSettle(name, kind, outcome string) {
	infLedgerSettle.WithLabelValues(name, kind, outcome).Inc()
}
func (relayCacheObserver) LedgerOldest(name string, seconds float64) {
	infLedgerOldest.WithLabelValues(name).Set(seconds)
}

func observeStorageProbeAttempt(ctx context.Context) (context.Context, func(string)) {
	const name = "sb.storage.probes.pacing"
	start := time.Now()
	return schedule.WithSource(ctx, schedule.TaskSource(name)), func(outcome string) {
		o := relayScheduleObserver{}
		o.Run(name, outcome)
		o.Duration(name, time.Since(start).Seconds())
	}
}

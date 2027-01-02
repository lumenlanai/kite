package relay

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/lumenlanai/kite/ext"
)

// metrics 是 relay 的最小可观测性指标集。
//
// 暴露面（红线，见 plan 「metrics 暴露面」）：/metrics 与 healthz/readyz 同级**公开**、置于
// account JWT 鉴权**之前**，仅暴露聚合数字、无任何租户明细 / 命令原文 / actor 身份；如需收紧由
// INTERNAL_METRICS_TOKEN env 简单 bearer 兜底（禁硬编码 token，走 config.go env 注入）。
//
// 指标分两类：
//   - **counter（事件累加）**：进程内单增，挂在现有 zap.Warn / denyCrossTenant 同处自增——
//     eventPersistFailures（落库失败，挂 session.go / audit_mysql.go）、crossTenantDenied（跨租拒绝，
//     挂 app.go denyCrossTenant）。这俩与 App 实例解耦（落库失败发生在 SessionStore / mysqlAudit
//     内部、拿不到 App），故用进程级单例：counter 只增不依赖租户态，单例语义正确。
//   - **gauge（瞬时态）**：machinesOnline / wsConnections{kind} / approvalsPending / sessionsTotal{state}
//     由 appCollector 在**抓取时**从 App 实时读出（Registry / Hub / ApprovalStore / SessionStore 已是
//     权威源），避免在每次状态变更处推更新、与现有广播逻辑零耦合。
type metrics struct {
	historyAtBackfilled        prometheus.Counter
	historyAtBackfillLastBatch prometheus.Gauge
	convV1Remaining            prometheus.Gauge
	reconcileDeferred          prometheus.Counter
	reconcileAfterHelloSkipped prometheus.Counter
	reconcileRunConflict       prometheus.Counter
	reconcileRevived           prometheus.Counter
	reconcileOrphanKilled      prometheus.Counter
	daemonTelemetryFailures    *prometheus.GaugeVec
	credentialUse              *prometheus.HistogramVec
	credentialUseGap           prometheus.Histogram
	actionTelemetryFailures    prometheus.Counter
	actionUsageDropped         *prometheus.CounterVec
	actionToolMentionHidden    prometheus.Counter
	notifyDispatchDropped      *prometheus.CounterVec
	notifyBackfillRetries      prometheus.Counter
	fleetFrames                *prometheus.CounterVec
	fleetFrameBytes            *prometheus.CounterVec
	reg                        *prometheus.Registry

	// counter：事件累加（挂现有 warn / deny 点）。
	restartAuditRecoveryFailures prometheus.Counter
	restartReceiptRejected       *prometheus.CounterVec
	belowMinRejections           *prometheus.CounterVec
	restrictedFramesDropped      prometheus.Counter
	restartExitUnconfirmed       prometheus.Counter
	eventPersistFailures         prometheus.Counter
	crossTenantDenied            prometheus.Counter
	// startOutcomeFlip 记同一 requestId 先失败后成功、或先成功后失败的翻转。
	startOutcomeFlip *prometheus.CounterVec
	// 待看记录：到期积压。
	viewDueBacklog prometheus.Gauge

	// daemonReconnects / daemonHeartbeatFailures：daemon 经心跳帧搭车上报的进程内累计计数，
	// relay 侧按机器汇总成 gauge（daemon 不开 /metrics 端口、不破零入站口，见 plan WS-2 改法 2）。
	daemonReconnects                 *prometheus.GaugeVec
	daemonHeartbeatFailures          *prometheus.GaugeVec
	terminalInboxEvents              *prometheus.CounterVec
	debugCompatCalls                 *prometheus.CounterVec
	terminalInboxApplyFails          prometheus.Counter
	turnDoneDuplicates               prometheus.Counter
	terminalInboxDead                prometheus.Counter
	terminalInboxBarrierBusyTimeouts prometheus.Counter
	terminalInboxBarrierWaits        *prometheus.CounterVec
	terminalInboxBarrierHandoffs     *prometheus.CounterVec
	terminalInboxStartedRetries      prometheus.Counter
	terminalInboxAckUnsent           prometheus.Counter
	daemonConnClosed                 *prometheus.CounterVec
	terminalInboxPending             prometheus.Gauge
	terminalInboxStale               prometheus.Gauge
	terminalInboxStored              *prometheus.GaugeVec

	// collector 是 App 派生 gauge 的抓取器（单例 registry 只注册一次）；App 重建（如单测多实例）
	// 时只换其内部 App 指针，使 /metrics 始终反映最新 App 的瞬时态。
	collectorMu sync.Mutex
	collector   *appCollector
}

var (
	globalMetrics     *metrics
	globalMetricsOnce sync.Once
)

// newMetrics 构建指标集并注册 counter / daemon gauge 到自带 registry
// （App 派生 gauge 由 appCollector 抓取时产出）。
func newMetrics() *metrics {
	reg := prometheus.NewRegistry()
	m := &metrics{
		fleetFrames: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_fleet_frames_total",
			Help: "Fleet frames enqueued to web connections, by kind.",
		}, []string{"kind"}),
		fleetFrameBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_fleet_frame_bytes_total",
			Help: "Uncompressed JSON bytes of fleet frames enqueued to web connections, by kind.",
		}, []string{"kind"}),
		historyAtBackfilled:          prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_history_at_backfilled_total", Help: "Ended tasks whose missing history_at was repaired; no tenant labels."}),
		historyAtBackfillLastBatch:   prometheus.NewGauge(prometheus.GaugeOpts{Name: "kite_relay_history_at_backfill_last_batch_rows", Help: "Candidates in the last history_at backfill batch, capped at 500; not a total backlog count."}),
		convV1Remaining:              prometheus.NewGauge(prometheus.GaugeOpts{Name: "kite_relay_conv_v1_remaining", Help: "Current v1 conversation records awaiting conversion."}),
		reconcileAfterHelloSkipped:   prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_reconcile_after_hello_skipped_total", Help: "Session lifecycle decisions skipped because dispatch followed the daemon hello."}),
		reconcileDeferred:            prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_reconcile_deferred_total", Help: "Daemon reports deferred until the current connection stabilizes."}),
		reconcileRunConflict:         prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_reconcile_run_conflict_total", Help: "Live run reported by daemon differs from the ended session's run; the reported run was stopped."}),
		reconcileRevived:             prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_reconcile_revived_total", Help: "Absent sessions recovered from a same-machine live report."}),
		reconcileOrphanKilled:        prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_reconcile_orphan_killed_total", Help: "Orphan kill commands issued during daemon reconciliation."}),
		restartReceiptRejected:       prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_restart_receipt_rejected_total", Help: "次数为 relay 拒收决定次数，可能因重投重复。No account or machine labels."}, []string{"reason"}),
		belowMinRejections:           prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_below_min_rejections_total", Help: "Restricted daemon admissions by cause and memo outcome."}, []string{"cause", "memo"}),
		restrictedFramesDropped:      prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_restricted_frames_dropped_total", Help: "Frames discarded on restricted daemon connections."}),
		restartExitUnconfirmed:       prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_restart_exit_unconfirmed_total", Help: "Prior-generation restart synthetically ended after complete covered proof excluded pending receipts and active attempts; published after reconciliation, no account or machine labels."}),
		restartAuditRecoveryFailures: prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_restart_audit_recovery_failures_total", Help: "Restart receipt audit startup scan failures; no account or machine labels."}),
		daemonTelemetryFailures:      prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "kite_relay_daemon_native_telemetry_failures", Help: "Daemon process native telemetry drops reported through heartbeat."}, []string{"machine"}),
		actionTelemetryFailures:      prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_action_telemetry_failures_total", Help: "Best-effort action telemetry failures; core events are not retried."}),
		actionUsageDropped:           prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_action_usage_dropped_total", Help: "session.usage events acknowledged without recording while action usage accounting is off."}, []string{"path"}),
		reg:                          reg,
		actionToolMentionHidden:      prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_action_tool_mention_hidden_total", Help: "Unavailable tool mentions replaced in action hints and resume text; no account labels."}),
		notifyDispatchDropped:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kite_relay_notify_dispatch_dropped_total", Help: "Notification events or deliveries dropped before sending, by reason."}, []string{"reason"}),
		notifyBackfillRetries:        prometheus.NewCounter(prometheus.CounterOpts{Name: "kite_relay_notify_backfill_retries_total", Help: "Notification backfill retry passes scheduled after a catalog or host failure."}),
		eventPersistFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_event_persist_failures_total",
			Help: "会话事件 / 审计落库失败累计次数（RDS 掉线 / 落库超时等，挂 session.go 与 audit_mysql.go 的 zap.Warn 同处）。",
		}),
		crossTenantDenied: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_cross_tenant_denied_total",
			Help: "跨租越权操控被拒累计次数（denyCrossTenant 同处自增；按操作类型分 kind 落审计见 [plan 07 B8]）。",
		}),
		startOutcomeFlip: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_start_outcome_flip_total",
			Help: "同一 requestId 的起会话结果发生翻转的次数（先失败后成功 / 先成功后失败）；成功后到的起会话错误不再广播给网页。",
		}, []string{"direction"}),
		daemonReconnects: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kite_relay_daemon_reconnects_total",
			Help: "各 daemon 经心跳帧上报的出站重连累计次数（daemon 进程内计数搭车上报，按机器维度）。",
		}, []string{"machine"}),
		daemonHeartbeatFailures: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kite_relay_daemon_heartbeat_failures_total",
			Help: "各 daemon 经心跳帧上报的心跳 / 写失败累计次数（daemon 进程内计数搭车上报，按机器维度）。",
		}, []string{"machine"}),
		terminalInboxEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_events_total",
			Help: "可靠 daemon 终态收件结果（accepted/duplicate/conflict）。",
		}, []string{"result"}),
		debugCompatCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_debug_compat_calls_total", Help: "Legacy debug GET and history merge calls; remove in v0.60.0 when the compatibility requirements in transitions T-01 are met.",
		}, []string{"path", "client"}),
		terminalInboxApplyFails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_apply_failures_total",
			Help: "已 ACK 并持久接管、但应用会话状态/通知失败后等待重试的累计次数。",
		}),
		turnDoneDuplicates: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_turn_done_duplicate_total",
			Help: "Turn terminal events suppressed by the generation uniqueness gate.",
		}),
		terminalInboxBarrierBusyTimeouts: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_barrier_busy_timeouts_total",
			Help: "session.started synchronous barrier waits that exhausted the budget and were handed off to the background worker.",
		}),
		terminalInboxBarrierWaits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_barrier_waits_total",
			Help: "session.started synchronous barrier waits, counted once per distinct wait code (predecessor, leased, lock, store, apply_retry).",
		}, []string{"reason"}),
		terminalInboxBarrierHandoffs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_barrier_handoffs_total",
			Help: "session.started barriers left to the background worker, by cause: budget exhausted or connection closed.",
		}, []string{"cause"}),
		terminalInboxStartedRetries: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_started_apply_retries_total",
			Help: "session.started applies that failed with a transient error and were released back to barrier for retry.",
		}),
		terminalInboxAckUnsent: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_ack_unsent_total",
			Help: "Background reliable-event acknowledgements that found no current daemon connection to send on; the next replay gets the durable result.",
		}),
		daemonConnClosed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kite_relay_daemon_conn_closed_total",
			Help: "Daemon connections closed while handling a reliable event, by connection-level closeReason.",
		}, []string{"reason"}),
		terminalInboxDead: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kite_relay_terminal_inbox_dead_total",
			Help: "terminal inbox 因确定性协议/数据冲突转入 dead、不再阻塞后续事件的累计次数。",
		}),
		terminalInboxPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "kite_relay_terminal_inbox_pending",
			Help: "terminal inbox 当前未应用事件数（pending + processing）。",
		}),
		terminalInboxStale: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "kite_relay_terminal_inbox_stale_pending",
			Help: "terminal inbox 超过 24h 仍未应用的事件数；保留待人工恢复/隔离，不自动删除。",
		}),
		terminalInboxStored: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kite_relay_terminal_inbox_stored",
			Help: "terminal inbox 持久行容量（applied/dead 为永久 receiver tombstone；total 用于增长告警）。",
		}, []string{"status"}),
		viewDueBacklog: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "kite_view_due_backlog",
			Help: "已到期但还没落成 expired 的待看记录数（扫描器积压）。",
		}),
	}
	for _, path := range []string{"pending_get", "history_merge"} {
		for _, client := range []string{"web", "app", "delegated", "mcp", "unknown"} {
			m.debugCompatCalls.WithLabelValues(path, client).Add(0)
		}
	}
	m.reg.MustRegister(scheduleCollectors()...)
	m.reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	m.reg.MustRegister(m.historyAtBackfilled, m.historyAtBackfillLastBatch)
	m.reg.MustRegister(phaseRejectedEvents, containerTicketIssueTotal)
	m.reg.MustRegister(m.viewDueBacklog)
	m.reg.MustRegister(m.actionToolMentionHidden)
	m.reg.MustRegister(m.notifyDispatchDropped, m.notifyBackfillRetries)
	m.reg.MustRegister(m.actionTelemetryFailures, m.actionUsageDropped)
	m.reg.MustRegister(m.daemonTelemetryFailures)
	m.reg.MustRegister(m.fleetFrames, m.fleetFrameBytes)
	m.reg.MustRegister(m.belowMinRejections, m.restrictedFramesDropped)
	m.reg.MustRegister(m.convV1Remaining)
	m.credentialUse = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kite_relay_credential_use_seconds",
		Help: "Time to use an account credential, by phase, where it is kept and outcome; no tenant labels."}, []string{"phase", "custody", "outcome"})
	m.credentialUseGap = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "kite_relay_credential_use_gap_seconds",
		Help:    "Time between two uses of the same connection; no tenant labels.",
		Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600, 14400, 86400}})
	m.reg.MustRegister(m.credentialUse, m.credentialUseGap)
	reg.MustRegister(m.reconcileAfterHelloSkipped, m.reconcileDeferred, m.reconcileRunConflict, m.reconcileRevived, m.reconcileOrphanKilled, m.restartReceiptRejected, m.restartExitUnconfirmed, m.restartAuditRecoveryFailures, m.eventPersistFailures, m.crossTenantDenied, m.daemonReconnects, m.daemonHeartbeatFailures,
		m.terminalInboxEvents, m.terminalInboxApplyFails, m.turnDoneDuplicates, m.terminalInboxDead, m.terminalInboxPending,
		m.terminalInboxStale, m.terminalInboxStored, m.terminalInboxBarrierBusyTimeouts, m.terminalInboxBarrierWaits, m.terminalInboxBarrierHandoffs,
		m.terminalInboxStartedRetries, m.terminalInboxAckUnsent, m.daemonConnClosed, m.debugCompatCalls)
	return m
}

// Metrics 返回进程级指标单例（counter 落库失败 / 跨租拒绝在 App 之外的内部组件里自增，故用单例）。
func Metrics() *metrics {
	globalMetricsOnce.Do(func() { globalMetrics = newMetrics() })
	return globalMetrics
}

// registerAppCollector 把依赖 App 实时态的 gauge collector 注册进指标 registry（NewAppWithDeps 调一次）。
// 两组 collector 共用最新 App；App 重建时只换一次指针，
// 使 /metrics 始终反映**最新** App 的瞬时态（避免 collector 钉死首个 App）。
func (m *metrics) registerAppCollector(a *App) {
	m.collectorMu.Lock()
	defer m.collectorMu.Unlock()
	if m.collector == nil {
		for _, plugin := range bundledRelayPlugins() {
			if registrar, ok := plugin.(ext.MetricsRegistrar); ok {
				registrar.RegisterMetrics(a)
			}
		}
		m.collector = newAppCollector(a)
		m.reg.MustRegister(m.collector, pluginMetricsCollector{m.collector})
		return
	}
	m.collector.setApp(a)
}

// observeDaemonStats 记一台机器经心跳帧上报的累计计数（daemon 进程内单增、relay 侧按机器存最新值）。
func (m *metrics) observeDaemonStats(machineID string, reconnects, heartbeatFailures int64) {
	if machineID == "" {
		return
	}
	m.daemonReconnects.WithLabelValues(machineID).Set(float64(reconnects))
	m.daemonHeartbeatFailures.WithLabelValues(machineID).Set(float64(heartbeatFailures))
}

// appCollector 在 Prometheus 抓取时从 App 实时读出瞬时态 gauge（机群在线数 / WS 连接数 /
// 待决审批数 / 会话状态分布），不在状态变更处主动推、与广播逻辑零耦合。
// app 指针可被 setApp 原子换（App 重建时），故读写经 mu 保护。
type appCollector struct {
	mu  sync.RWMutex
	app *App

	machinesOnline *prometheus.Desc
	wsConnections  *prometheus.Desc
	approvals      *prometheus.Desc
	sessions       *prometheus.Desc
	authzCache     *prometheus.Desc
	heldBytes      *prometheus.Desc
	heldItems      *prometheus.Desc
}

// setApp 换 collector 指向的 App（App 重建时由 registerAppCollector 调）。
func (c *appCollector) setApp(a *App) {
	c.mu.Lock()
	c.app = a
	c.mu.Unlock()
}

func newAppCollector(a *App) *appCollector {
	return &appCollector{
		app: a,
		machinesOnline: prometheus.NewDesc(
			"kite_relay_machines_online",
			"当前在线机器数（Registry.OnlineCount）。",
			nil, nil),
		wsConnections: prometheus.NewDesc(
			"kite_relay_ws_connections",
			"当前 WS 连接数，按 kind 分（daemon 出站接入 / web 订阅）。",
			[]string{"kind"}, nil),
		approvals: prometheus.NewDesc(
			"kite_relay_approvals_pending",
			"当前待决审批数（ApprovalStore.PendingCount；[plan 07 B2] 已持久化，重启回填后非零）。",
			nil, nil),
		sessions: prometheus.NewDesc(
			"kite_relay_sessions_total",
			"当前会话数，按 state 分（running 在跑 / ended 已结束）。",
			[]string{"state"}, nil),
		authzCache: prometheus.NewDesc(
			"kite_relay_authz_cache_total",
			"authn owner/scope L1 缓存命中与穿透累计（[v0.6.3 plan16 WS-2]）。"+
				"miss 即一次真实 DB 往返：PTY 热路径每帧 × 观众数 × 3 次 OwnerOf 若全 miss 会拖停 daemonReadLoop。"+
				"命中率长期偏低 → 缓存未生效 / TTL 过短，需排查。",
			[]string{"result"}, nil),
		heldBytes: prometheus.NewDesc(
			"kite_relay_held_bytes",
			"Payload bytes held in memory by kind: screens (final terminal screens), recentEvents, records (decoded session records, estimated), uploads (unfinished document uploads).",
			[]string{"kind"}, nil),
		heldItems: prometheus.NewDesc(
			"kite_relay_held_items",
			"Items held in memory by the same kinds as kite_relay_held_bytes; screens counts sessions that hold a screen.",
			[]string{"kind"}, nil),
	}
}

func (c *appCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.machinesOnline
	ch <- c.wsConnections
	ch <- c.approvals
	ch <- c.sessions
	ch <- c.authzCache
	ch <- c.heldBytes
	ch <- c.heldItems
}

func (c *appCollector) currentApp() *App {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.app
}

func (c *appCollector) Collect(ch chan<- prometheus.Metric) {
	a := c.currentApp()
	if a == nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(c.machinesOnline, prometheus.GaugeValue, float64(a.registry.OnlineCount()))
	ch <- prometheus.MustNewConstMetric(c.wsConnections, prometheus.GaugeValue, float64(a.hub.DaemonCount()), "daemon")
	ch <- prometheus.MustNewConstMetric(c.wsConnections, prometheus.GaugeValue, float64(a.hub.WebCount()), "web")
	ch <- prometheus.MustNewConstMetric(c.approvals, prometheus.GaugeValue, float64(a.approvals.PendingCount()))

	// 会话状态分布：按 Running 拆 running / ended（gauge 而非 cumulative counter——
	// sessions_total 在此语义是「当前各态会话数」，随 Done 在 running↔ended 间迁移）。
	var running, ended float64
	for _, s := range a.sessions.List() {
		if s.Running {
			running++
		} else {
			ended++
		}
	}
	ch <- prometheus.MustNewConstMetric(c.sessions, prometheus.GaugeValue, running, "running")
	ch <- prometheus.MustNewConstMetric(c.sessions, prometheus.GaugeValue, ended, "ended")

	for kind, held := range a.heldMemory() {
		ch <- prometheus.MustNewConstMetric(c.heldBytes, prometheus.GaugeValue, float64(held.Bytes), kind)
		ch <- prometheus.MustNewConstMetric(c.heldItems, prometheus.GaugeValue, float64(held.Items), kind)
	}

	// authz L1 缓存命中/穿透：仅在启用了缓存壳时上报
	// （TTL=0 逃生阀 → authn 未加壳 → 断言不中 → 不报该指标，如实反映「没有缓存层」）。
	if ca, ok := a.authn.(*cachedAuthn); ok {
		hits, misses := ca.cacheStats()
		ch <- prometheus.MustNewConstMetric(c.authzCache, prometheus.CounterValue, float64(hits), "hit")
		ch <- prometheus.MustNewConstMetric(c.authzCache, prometheus.CounterValue, float64(misses), "miss")
	}
}

// Plugin metric families depend on the installed plugins of the current App.
type pluginMetricsCollector struct{ source *appCollector }

func (pluginMetricsCollector) Describe(chan<- *prometheus.Desc) {}

func (c pluginMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	a := c.source.currentApp()
	if a == nil {
		return
	}
	for _, p := range a.plugins {
		if collector, ok := p.(interface {
			CollectMetrics(chan<- prometheus.Metric)
		}); ok {
			collector.CollectMetrics(ch)
		}
	}
}

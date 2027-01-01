package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// errWriterLeaseUnavailable：拿不到写入租约，New 已记日志并关掉连接，调用方直接退出。
var errWriterLeaseUnavailable = errors.New("relay: writer lease unavailable")

// AssembleOptions 是 New 的装配参数。调用方传入启动日志及已选插件，Stop 结束进程级信号上下文。
type AssembleOptions struct {
	Log  *zap.Logger
	Stop func()

	Plugins []ext.RelayPlugin
}

// Relay 是装配好的中继：Handler 交给 HTTP 服务，Host 是插件看到的核心服务，Close 按与装配相反的顺序收尾。
type Relay struct {
	app            *App
	log            *zap.Logger
	handler        http.Handler
	checkpointDone <-chan struct{}
	closers        []func()
	drainFailed    atomic.Bool
}

// New 装配中继：插件配置、持久层、App、回填、后台任务与路由。函数体搬自 main 原来的同一段，
// 原来的 defer 改登记到 Close，装配中途 panic 时先按相反顺序收尾再把 panic 原样抛给调用方。
func New(ctx context.Context, cfg *Config, opts AssembleOptions) (*Relay, error) {
	log, stop := opts.Log, opts.Stop
	plugins := opts.Plugins
	if plugins == nil {
		plugins = relayPluginsFor(cfg.Edition)
	}
	if err := configureRelayPlugins(cfg, plugins, os.Getenv); err != nil {
		log.Fatal("kite-relay: plugin configuration invalid", zap.Error(err))
	}
	r := &Relay{}
	assembled := false
	defer func() {
		if !assembled {
			_ = r.Close()
		}
	}()

	// 敏感数据加密 SecretBox（token / 手机号 / TOTP secret）。密钥 env 注入；非法即 fail-fast
	// （prod 缺钥已在 LoadConfig 硬门拦下，此处兜配置格式错）。空（dev）→ nil → 明文兜底。
	box, err := NewSecretBox(cfg.EncryptionKey, cfg.SecretHMACKey)
	if err != nil {
		panic("kite-relay: 构建加密 SecretBox 失败（检查 KITE_RELAY_ENCRYPTION_KEY / KITE_RELAY_SECRET_HMAC_KEY）: " + err.Error())
	}
	// 审计哈希链 HMAC 密钥。
	auditHMACKey, err := decodeOptionalKey(cfg.AuditHMACKey, "KITE_RELAY_AUDIT_HMAC_KEY")
	if err != nil {
		panic("kite-relay: 解析 KITE_RELAY_AUDIT_HMAC_KEY 失败: " + err.Error())
	}

	// 持久层：配了 DSN → 连 MySQL 并跑迁移，会话/审计/token/机群落库（relay 重启不丢）；
	// DSN 空 → 全传 nil，App 退回内存实现（本地 / 测试可跑，但**重启即丢**，plan 红线 G1）。
	var deps AppDeps
	if cfg.DBDSN != "" {
		// 池参数经 cfg 注入（禁硬编码，红线）：此前从不设池 → Go 默认 MaxIdleConns=2
		// 让每次查询都白付建连握手，在 PTY 热路径上被观众数放大成转发停摆。
		pg, err := OpenMySQLWithPool(ctx, cfg.DBDSN, log, DBPool{
			MaxOpenConns:    cfg.DBMaxOpenConns,
			MaxIdleConns:    cfg.DBMaxIdleConns,
			ConnMaxLifetime: cfg.DBConnMaxLifetime,
			ConnMaxIdleTime: cfg.DBConnMaxIdleTime,
		})
		if err != nil {
			log.Fatal("kite-relay: 连接持久层失败", zap.Error(err))
		}
		writer, err := waitLightActionWriter(ctx, pg.db, log)
		if err != nil {
			log.Error("kite-relay: writer lease unavailable", zap.Error(err))
			pg.Close()
			return nil, errWriterLeaseUnavailable
		}
		// Shutdown tail (see finishLightWriterShutdown): stop renewing, wait up to
		// 5s for in-use connections, close the pool, and delete the lease row only
		// if the pool had drained. Workers and hijacked connections are not joined,
		// so "no write path left" is never assumed; an undrained pool leaves the
		// lease to expire.
		closePG := func() {
			finishLightWriterShutdown(log, lightWriterDrainWait, writer.stopHeartbeat,
				func() int { return pg.db.Stats().InUse }, pg.Close,
				func() { releaseLightWriterLeaseAfterClose(cfg.DBDSN, writer, log) })
		}
		processDone := make(chan struct{})
		r.onClose(func() { close(processDone) })
		// 紧跟着登记：之后任何启动失败都要关库并释放写入租约。
		r.onClose(closePG)
		go writer.watchShutdown(ctx, processDone, lightWriterShutdownGrace, func(err error) {
			log.Error("kite-relay: writer lease lost, shutting down", zap.Error(err))
			stop()
		}, func(code int) {
			_ = log.Sync()
			os.Exit(code)
		})
		// 把 SecretBox / 审计哈希链密钥注入到落库实现（构造后注入，与 App 共享同一把钥）。
		mysqlAuthnRepo := NewMysqlAuthnWithBox(pg, cfg.BootstrapToken, cfg.BootstrapMachine, MachineScope{}, box)
		mysqlShareRepoRef := NewMysqlShareRepo(pg)
		mysqlShareRepoRef.box = box
		mysqlAuditRef := NewMysqlAudit(pg)
		mysqlAuditRef.auditHMACKey = auditHMACKey
		deps = AppDeps{
			SessionCommands:            &sessionCommandJournal{pg: pg},
			FileXferObjects:            &mysqlFileXferObjects{pg: pg},
			Repo:                       NewMysqlSessionRepo(pg),
			SessionRuns:                NewMysqlSessionRunRepo(pg),
			TerminalInbox:              NewMysqlTerminalEventInbox(pg),
			TerminalPushOutbox:         newMySQLTerminalPushOutbox(pg),
			TerminalFinalizationOutbox: newMySQLTerminalFinalizationOutbox(pg),
			Audit:                      mysqlAuditRef,
			// L1 进程内缓存包住 authn：PTY 热路径每帧 × 观众数 × 3 次 OwnerOf
			// 全打 MySQL 会拖停 daemonReadLoop（生产实测 Recv-Q 积压 1.4MB / 读速率 6.8KB/s）。
			// 写路径（Issue/UpdateScope/BindOwner/Revoke/Remove）在缓存层主动失效，TTL 仅兜底外部改动；
			// 撤 grant 走 shares、不经 authn，故「撤 grant 当帧断流」语义不受影响。TTL=0 → 不加壳。
			Authn:         NewCachedAuthn(mysqlAuthnRepo, cfg.AuthzCacheTTL),
			MachineRepo:   NewMysqlMachineRepo(pg),
			Purposes:      NewMysqlPurposeRepo(pg),
			LaneGit:       newMysqlLaneGitStore(pg), // 协理路 GitHub 观测（0250 agent_lane_git）
			Approval:      NewMysqlApprovalRepo(pg),
			Traffic:       NewMysqlTrafficRepo(pg),
			TrafficLedger: NewMysqlTrafficLedger(pg), // 计费流水账 traffic_daily（PTY+OSS 双写 + 周期聚合）
			Archive:       NewMysqlArchiveRepo(pg),   // 会话归档索引落库

			Shares:             mysqlShareRepoRef,                 // 机器分享 grant + 邀请落库（重启不丢授权）； 手机号加密
			Notify:             NewMysqlNotifyStore(pg),           // 站内信 / 公告落库
			NotificationStream: NewMysqlNotificationStreamLog(pg), // 通知推送流的续传日志
			AgentDecisions:     NewMysqlAgentDecisionStore(pg),    // 持久待决项：评审请求不再随等待窗消失
			AgentViews:         NewMysqlAgentViewStore(pg),        // 待看记录（独立表 agent_view_requests）：ask_to_show 的请求
			AgentEvents:        NewMysqlAgentEventLog(pg),         // wait_events 的事件日志
			AgentTasks:         NewMysqlAgentTaskStore(pg),        // 陪同行动与交接记录
			ActionDossier:      NewMysqlActionDossierStore(pg),    // [牵线 J1] 代号行动的档案：文件 / 引用 / 分路 / 待办 / 运行记录
			Onboarding:         NewMysqlOnboardingRepo(pg),        // 首登激活引导状态落库（跨设备一致）
			DebugPrefs:         NewMysqlDebugPrefsRepo(pg),        // 工具条快捷键按账号落库（每条隧道是独立子域，localStorage 存不住）
			AgentSayHi:         NewMysqlAgentSayHiRepo(pg),        // owner schedule + machine×agent 开关 + 幂等运行槽
			ActionRuntime:      NewMysqlActionRuntimeRepo(pg),     // ActionProject / WorkOrder / 原子资源租约
			Workflows:          NewMysqlWorkflowRepo(pg),          // 受控工作流行动与行动模板
			CodeProjects:       NewMysqlCodeProjectRepo(pg),       // 代码项目 × 机器 × 目录（事实层，不可关闭）
			Memories:           NewMysqlMemoryRepo(pg),            // 上下文记忆与记忆设置（可关闭，默认关）
			ActionImages:       NewMysqlActionImageRepo(pg),       // 新建行动时贴的截图，跟着行动走

			DB:          pg,
			SecretBox:   box,                                // 与 mysqlAuthn/mysqlShareRepo 共享同一把钥
			CrossAuthz:  newMysqlCrossMachineAuthz(pg, log), // 跨机四粒度授权 ②③ 落库（重启不丢）；④/①/一次性 grant 内存
			Delegations: NewMysqlDelegatedTaskStore(pg),     // 委派任务一等对象落库
		}
		log.Info("kite-relay 持久层已接入（MySQL，会话/审计/token/机群/审批落库，重启不丢）")
		if box != nil {
			log.Info("kite-relay: 敏感数据加密已启用（AES-256-GCM，[plan08 E4]）")
		} else {
			// 点名缺的变量：两把都配了 SecretBox 才启用（cryptobox.NewSecretBox），只配一把仍是明文。
			var unset []string
			for _, k := range []struct{ name, value string }{{"KITE_RELAY_ENCRYPTION_KEY", cfg.EncryptionKey}, {"KITE_RELAY_SECRET_HMAC_KEY", cfg.SecretHMACKey}} {
				if k.value == "" {
					unset = append(unset, k.name)
				}
			}
			log.Warn("kite-relay: 未配加密密钥，敏感数据明文落库（仅 dev / 非 prod 兜底，[plan08 E4]）；"+
				"按 deployments/agent-setup.md 生成并配置后重启 relay", zap.Strings("unset", unset))
		}
	} else {
		// 红线 G1：DSN 空必须显式告警「重启即丢」，不许静默假装持久化。token / owner 走内存，
		// relay 一旦重启机器即「无主」、机群清空、原 token 需重 enroll——多租隔离与韧性双失效。
		log.Warn("kite-relay 未配 KITE_RELAY_DB_DSN：会话/审计/token/机群全走内存，" + "relay 重启即丢历史与机群、原接入 token 失效需重 enroll、owner 绑定丢失致跨租隔离失守；" + "daemon.event-ack 可靠终态能力关闭并退回 legacy 语义（非持久，仅本地/测试）")
	}

	var pluginDB *sql.DB
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		pluginDB = pg.SqlDB()
	}
	for _, p := range plugins {
		if loader, ok := p.(ext.PersistentDepsPreparer); ok {
			loader.PreparePersistentDeps(cfg, pluginDB, cfg.ASRConfig(), log)
		}
	}
	// 装上的插件在这里读配置备好自己的装配依赖（公网的桌面时钟、平台语音），配置不对时照原文案退出。
	pluginDeps := ext.AppDeps{FirstParty: deps.FirstParty, AccountInternal: deps.AccountInternal}
	for _, p := range plugins {
		if loader, ok := p.(ext.PluginDepsLoader); ok {
			loader.LoadDeps(coreEnv(cfg), &pluginDeps, log)
		}
	}
	deps.FirstParty, deps.AccountInternal = pluginDeps.FirstParty, pluginDeps.AccountInternal
	if cfg.DSHContainersEnabled {
		for _, plugin := range plugins {
			if source, ok := plugin.(containerprovider.ProviderSource); ok {
				deps.ContainerProvider = source.ContainerProvider(cfg.ContainerProviderSettings(), log)
				break
			}
		}
	}
	deps.Plugins = plugins
	objects, err := newObjectStore(cfg, plugins, log)
	if err != nil {
		return nil, fmt.Errorf("object storage startup: %w", err)
	}
	deps.ObjectStore = objects
	deps.AddonContext = ctx
	app := NewAppWithDeps(cfg, log, deps)
	// Migrating operations connections runs beside startup: it never holds the
	// listener back, and rows it does not finish go to the background retry.
	go app.backfillOpsAddons(ctx)
	go app.backfillNotifyAddons(ctx)
	go app.sweepConnectOrphans(ctx)
	if err := app.probeObjectStorageAtStartup(ctx, log); err != nil {
		return nil, err
	}
	r.app, r.log = app, log

	// permessage-deflate 协商开关：daemonUpgrader 是包级 var，启动时按 cfg 置一次
	// （web 侧 upgrader 每请求构造、已直接读 cfg）。默认 on，压 daemon↔relay 终端镜像双向流量。
	daemonUpgrader.EnableCompression = cfg.WSCompression
	// 审批 Hydrate 必须**先于**会话 Hydrate——先回填待决审批，再把「有待决
	// 审批的会话」注入 SessionStore，使其 reconcile 排除这些卡审批会话（不误判幽灵 Done）。
	if deps.Approval != nil {
		if err := app.approvals.Hydrate(); err != nil {
			log.Warn("kite-relay: 从持久层回填审批 Inbox 失败", zap.Error(err))
		}
	}
	if deps.Repo != nil {
		app.sessions.SetPendingApprovalSessions(app.approvals.PendingSessionIDs())
		if err := app.sessions.Hydrate(); err != nil {
			log.Warn("kite-relay: 从持久层回填会话表失败", zap.Error(err))
			if app.terminalInbox != nil && app.terminalInbox.Durable() {
				log.Error("kite-relay: 会话回填未就绪，daemon.event-ack 已关闭；本进程仅提供 legacy 终态语义")
			}
		} else {
			if app.terminalInbox != nil && app.terminalInbox.Durable() {
				app.terminalInboxReady = true
			}
			restoreCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			app.restoreModelStops(restoreCtx)
			cancel()
		}
		// Repair a rare crash window where the authoritative session transition was
		// committed but its content-free operations projection was not.
		app.sessions.ReconcileRuns()
		// 回填失败不能让依赖完整会话清点的自动结算永久停摆：定时重试补齐（-2）。
		app.startLoops(ctx, loopPhase("main.runSessionHydrationRecovery"))
	}
	// F13：库里仍在等的待决项放回内存索引（会话卡片、等待灯、等你决定都读它），重启不丢。
	app.restorePendingDecisions(ctx)
	if err := app.dispatchNotify.load(ctx); err != nil {
		log.Warn("relay: 读取派发提醒设置失败（按默认提醒）", zap.Error(err))
	}
	// 机器等更新的起点落库：重启不清零。
	if err := app.upgradeWaiting.load(ctx); err != nil {
		log.Warn("relay: 读取机器等更新记录失败（从现在起重新计）", zap.Error(err))
	}
	// 机群注册表回填（仿 sessions.Hydrate）：重启后已知机器从 machines 表回填，online=false
	// 占位等 daemon 重连转 true。
	if deps.MachineRepo != nil {
		if err := app.registry.Hydrate(app.cfg.HeartbeatTimeout); err != nil {
			log.Warn("kite-relay: 从持久层回填机群注册表失败", zap.Error(err))
		}
		// 回填后按各机 token scope 重过滤可见 agents：离线机重启后也只显示
		// 「已装 ∩ scope」，与在线机一致（Hydrate 先以完整能力集兜底，此处补 scope 过滤）。
		app.reapplyScopesAfterHydrate()
	}
	// Restore derived cloud-host fields only after machine registry hydration.
	if app.serverInventory != nil && app.serverInventory.Available() {
		err := app.serverInventory.RestoreBindings(ctx, func(machine, server string) {
			app.registry.setCloudServerProjection(machine, server, "")
		})
		if err != nil {
			log.Warn("kite-relay: 云主机设备投影回填失败", zap.Error(err))
		}
	}

	// 机器分享授权回填：重启后非终态 grant 从 machine_shares 回填内存索引，使 machineVisibleTo /
	// effectiveScope 跨重启仍认 grantee（不丢分享授权）。内存兜底（无 DSN）Hydrate 空仓无害。
	if err := app.shares.Hydrate(ctx); err != nil {
		log.Warn("kite-relay: 从持久层回填分享授权失败", zap.Error(err))
	}
	r.onClose(func() { app.appNews.wg.Wait() })
	// Closers run last first: the child runner stops after deliveries drain.
	runnerLife, stopRunner := context.WithCancel(context.WithoutCancel(ctx))
	app.runnerLife = runnerLife
	r.onClose(stopRunner)
	r.onClose(func() { r.drainNotifications(app.notifyChannels, log, 10*time.Second) })
	r.onClose(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := app.cache.Close(closeCtx); err != nil {
			log.Error("kite-relay: cache shutdown flush failed", zap.Error(err))
		}
	})

	// The lock pool is separate from business and migration connections.
	scheduleCtx, stopSchedule := context.WithCancel(ctx)
	var leader *schedule.Leader
	var lockDB *sql.DB
	leaderDone := make(chan struct{})
	if cfg.DBDSN != "" {
		lockDB, err = sql.Open("mysql", cfg.DBDSN)
		if err != nil {
			log.Fatal("kite-relay: scheduler lock pool", zap.Error(err))
		}
		leader = schedule.NewLeader(lockDB, "kite_relay_sched_leader")
		app.botLeaderEpoch = leader.Epoch
		go func() { defer close(leaderDone); leader.Run(scheduleCtx) }()
	} else {
		close(leaderDone)
	}
	isLeader := func() bool { return leader != nil && leader.IsLeader() }
	scheduler := newRelaySchedule(app, isLeader)
	jobNames := make([]string, 0, len(app.pluginJobsSB))
	for _, job := range app.pluginJobsSB {
		jobNames = append(jobNames, job.Spec.Name)
	}
	log.Info("kite-relay: scheduler registry ready", zap.Int("tasks", len(scheduler.Snapshot())), zap.Strings("pluginJobsSB", jobNames))
	scheduler.Start(scheduleCtx)
	r.onClose(func() {
		stopSchedule()
		scheduler.Wait()
		<-leaderDone
		if lockDB != nil {
			_ = lockDB.Close()
		}
	})

	// 敏感数据加密一次性回填（启动同步，serve 前完成）：把旧明文 token / 手机号迁成加密 + hmac，
	// 抹明文。幂等（已迁行不再命中）、批 LIMIT 防长事务；无密钥 / 内存态直接 no-op。
	if err := app.backfillSecrets(ctx); err != nil {
		log.Warn("kite-relay: 敏感数据加密回填出错（不阻断启动）", zap.Error(err))
	}
	// 审计保留软校验：prod 下 <180 天不满足等保 E2，醒目 warn（不 fail，留运维显式降级逃生）。
	if cfg.IsProd() && cfg.AuditRetentionDays < 180 {
		log.Warn("kite-relay: 审计保留期 < 180 天，不满足三级等保 E2 要求（建议 KITE_RELAY_AUDIT_RETENTION_DAYS>=180）",
			zap.Int("auditRetentionDays", cfg.AuditRetentionDays))
	}
	// 三权分立软校验：同一 account 同时在 ≥2 个管理员白名单 → warn（不强制 fail，避免运维自锁）。
	if overlap := roleOverlapWarning(cfg); len(overlap) > 0 {
		log.Warn("kite-relay: 三权分立——以下 account 同时具备多个管理员角色（建议分账户分权）",
			zap.Strings("accounts", overlap))
	}
	// prod 未配 HSTS 软校验：传输层未强制 HTTPS（等保 E3 全链路 TLS）。
	if cfg.IsProd() && !cfg.HSTSManagedByProxy && cfg.HSTSMaxAge <= 0 {
		log.Warn("kite-relay: prod 未配 HSTS（KITE_RELAY_HSTS_MAX_AGE<=0），传输层未强制 HTTPS（建议 ≥31536000=1 年）")
	}
	if cfg.IsProd() && cfg.HSTSManagedByProxy {
		log.Info("kite-relay: HSTS 由受信任 TLS 终止代理统一管理；relay 不重复写头（公网 curl 回读仍是发布硬门）")
	}

	// 后台推进的根 ctx：一次受理返回之后领队的安排还要继续跑，它挂在这里而不是请求的 ctx 上；
	// SIGTERM 因此仍然传导得到那些 goroutine。
	// 必须在起任何后台 worker、接任何请求之前写入。
	app.SetBackgroundContext(ctx)
	app.startAddonRunner(ctx)
	if app.notifyForward != nil {
		forwardDone := make(chan struct{})
		go func() { defer close(forwardDone); app.notifyForward.Run(ctx) }()
		r.onClose(func() { stop(); <-forwardDone })
	}
	backfillDone := app.startSessionCategoryBackfillSB(ctx)
	r.onClose(func() { stop(); <-backfillDone })
	app.startLoops(ctx, loopPhase("main.runSessionDeliveries"))
	app.startLoops(ctx, loopPhase("main.startStaged"))
	app.startLoops(ctx, loopPhase("main.runStagedExpiry"))
	app.startLoops(ctx, loopPhase("main.runGroupWorker"))
	app.startSwitchSlots() // 会话已回填：applying 的槽落 unconfirmed，排队的留着
	app.restorePermissionSwitches()
	app.restorePermissionAsks(ctx)
	app.startLoops(ctx, loopPhase("main.runMemberNotices"))
	app.startLoops(ctx, loopPhase("main.runHandoverFallbacks"))
	app.startLoops(ctx, loopPhase("main.fpConnect.RunDaily"))
	app.startLoops(ctx, loopPhase("main.runMemberFollowups"))
	// 网页上线标记开放 fleet；关停名单兜底扫描随进程启动。
	app.startLoops(ctx, loopPhase("main.runReleaseGate"))
	app.startLoops(ctx, loopPhase("main.runUpgradeShutdownSweeper"))
	app.startLoops(ctx, loopPhase("main.runUpgradeWaiting"))
	app.updateRecoverySchedule.Kick()
	app.startLoops(ctx, loopPhase("main.runMachineOfflineRecoveries"))
	// 后台扫离线：超心跳超时的在线机器标离线（KITE-AC-F1-02）。
	app.startLoops(ctx, loopPhase("main.runJourneyRetention"))
	app.tidyRestartPending.Store(true) // 启动后的收起续做完成之前，记录里的收起状态一律按「正在收起」显示
	app.startLoops(ctx, loopPhase("main.runStaleSweeper"))
	checkpointDone := make(chan struct{})
	go func() { defer close(checkpointDone); app.registry.runLastSeenCheckpoints(ctx) }()
	r.checkpointDone = checkpointDone
	app.startLoops(ctx, loopPhase("main.runDecisionSweeper"))
	go app.recoverMCPClaims(ctx)
	app.startLoops(ctx, loopPhase("main.sweepOpsCalls"))
	// Before requests are served: plugins on several computers read their rows.
	repairCtx, repairDone := context.WithTimeout(ctx, 30*time.Second)
	app.startAddonTargets(repairCtx)
	repairDone()
	app.startLoops(ctx, loopPhase("main.runAddonIndex"))
	// daemon P0 终态可靠收件箱：只在 MySQL durable 实现下处理；内存 fallback 不宣告
	// ACK 能力也不启动 worker，避免 relay 重启后丢掉已 ACK 的事件。
	app.startTerminalInboxSchedule(ctx)
	// 移动 push 与终态状态机解耦：网关 429/5xx 只让 durable intent 重试，绝不阻塞
	// 同会话后续 session.done；重启后仍从 MySQL outbox 恢复。
	app.startLoops(ctx, loopPhase("main.runTerminalPushOutbox"))
	// 委托事件与回调 intent 同事务落库；独立 worker 负责签名、退避与 dead-letter，
	// 网络故障不会再靠调用方定时 GET 才能发现进展。
	app.startLoops(ctx, loopPhase("main.runRobinSync"))
	app.startLoops(ctx, loopPhase("main.runTerminalFinalizationOutbox"))
	// M3：续租运行中的行动资源；启动失败、PTY 终态和 lease 过期均收敛，
	// relay 重启后从持久 claim / WorkOrder 恢复，不依赖内存定时器。
	// 持久生命周期执行器与文档应用写回：启动即对账，把上一个进程没干完的活接回来。
	app.startLoops(ctx, loopPhase("main.runLifecycleWorkers"))
	app.startLoops(ctx, loopPhase("main.runActionClaimCoordinator"))
	// 受控工作流行动：启动后续跑未完成的行动；机器回来时自动接着走。
	// 领队账号额度真用尽时把项目停到 paused，服务商放开后再自动拉回 running 并唤醒领队。
	app.startLoops(ctx, loopPhase("main.runActionQuotaPauseCoordinator"))
	// 额度按公有池维护——池子自己按节奏刷新，界面只读缓存、永不触发探测。
	app.startLoops(ctx, loopPhase("main.runActionQuotaPoolRefresher"))

	// 后台流量 flush（会员计价底座）：周期把内存计量的增量 UPSERT 累加进 traffic_monthly 月表（仅 MySQL 时启用）。
	app.startLoops(ctx, loopPhase("main.runTrafficFlusher"))
	app.startLoops(ctx, loopPhase("main.runDesktopUsageFlusher"))

	// 后台保留期裁剪：仅持久层（MySQL）启用；进程内 goroutine 周期分批
	// DELETE 超期审计 / 已结束会话事件（不依赖 RDS EVENT 调度，共享 RDS 可能禁 event_scheduler）。
	// 内存 fallback 已有界（memSessionEventCap / audit cap），无需裁剪。
	if auditPruner, ok := deps.Audit.(pruner); ok {
		if eventPruner, ok := deps.Repo.(eventPruner); ok {
			app.retentionAudit, app.retentionEvents = auditPruner, eventPruner
			app.startLoops(ctx, loopPhase("main.runRetentionSweeper"))
		}
	}

	if p, ok := installedOperation[ext.InternalListener](app.plugins); ok {
		if err := p.StartInternalListener(ctx); err != nil {
			log.Fatal("storage internal config", zap.Error(err))
		}
	}
	app.startLoops(ctx, loopPhase("main.runStorageProducer"))
	app.startLoops(ctx, loopPhase("main.runStorageHistoryImporter"))

	// 统一缓存清理队列：启动即扫并周期重试文件中转与会话文件的持久登记；
	// 会话终态清理之外，兜底处理 relay 重启、purge 帧丢失和迟到 PUT，不依赖进程内索引。
	app.startLoops(ctx, loopPhase("main.runFileXferSweeper"))

	// 订阅 reconciler：周期扫描 trialing/past_due 行，到期 / 宽限耗尽自管迁 expired + 记账 +
	// 失效缓存（仿归档 sweeper）。Interval<=0 时内部直接 return（mem 兜底也安全，仅日常不持久）。
	app.startLoops(ctx, loopPhase("main.runSubscriptionReconciler"))
	// 会员快照推送：Kite 是 operative SSOT，Platform 只保存版本化只读投影供流量资格与 proration 证据校验。
	app.startLoops(ctx, loopPhase("main.runMembershipSnapshotSync"))

	// 记忆整理的节奏：设置里的「每天一次 / 闲下来的时候」在此之前
	// 有常量、有校验、有落库、有单选框，却没有任何一处读它来决定跑不跑——这个 worker 补的
	// 只有「按点触发」，提炼逻辑与手动入口共用同一段代码，单飞仍靠库上的那把 CAS 锁。
	app.startLoops(ctx, loopPhase("main.runMemoryCadenceWorker"))

	// 分享对账 sweeper：周期把到期 grant 标 expired + 断连（AC-11），sharer 会员
	// expired → active 分享 suspended + 断连、补缴恢复（AC-21）。Interval<=0 时内部直接 return。
	app.startLoops(ctx, loopPhase("main.runShareExpirySweeper"))

	// 续期 sweeper：周期扫 active/past_due 行，到期 + auto_renew=on → 生成续费订单引导扫码
	// （诚实版，过渡兜底）；付成功 → 续期、未付 → past_due（宽限）；auto_renew=off 到期 → expired。Interval<=0 关闭。
	app.startLoops(ctx, loopPhase("main.runRenewalSweeper"))

	// payment paid/refunded Redis Streams：Kite 独立 consumer group；通知落库成功后才 ACK，pending 可重放。
	app.startLoops(ctx, loopPhase("main.runBillingEventConsumers"))
	app.startLoops(ctx, loopPhase("main.runAccountDeletionConsumer"))

	// 通知留存裁剪：周期物删过期通知（已读 >90d、未读 >180d）。Interval<=0 内部 return。
	app.startLoops(ctx, loopPhase("main.runNotifyRetentionSweeper"))
	app.startLoops(ctx, loopPhase("main.runNotifyMaterialization"))

	// 待审批接入请求过期收口：周期移除到期请求 + 定向推 attach.request.resolved{expired}
	// 让 owner 各端弹卡 + 授权中心列表即时出队，治「过期请求继续占红点/继续弹」。固定 30s 粒度。

	// owner 明确 opt-in 的每日固定问候。调度器只向声明 agent.say-hi 能力的新 daemon 下发，
	// provider 调用在 daemon 上以固定安全 argv 执行；默认无策略时仅一次轻量 DB 扫描。
	app.startLoops(ctx, loopPhase("main.runAgentSayHiScheduler"))

	// platform ops-metrics 数据上报：定时 flush 后端运营事件缓冲，ctx 取消落尽退出。
	// opsReporter 为 nil（默认关 / 缺配）时 Start 直接 return，不起 goroutine。
	app.startLoops(ctx, loopPhase("main.opsReporter.Start"))
	// 用户时长心跳独立管道：定时 flush usage 缓冲，nil（未启用）直接 return。
	app.startLoops(ctx, loopPhase("main.usageReporter.Start"))
	// platform audit ingest 审计日志上报：定时 flush 审计转发缓冲，失败 requeue 不丢。
	app.startLoops(ctx, loopPhase("main.auditReporter.Start"))
	// platform exception ingest 异常上报：定时 flush 异常缓冲，fire-and-forget。
	app.startLoops(ctx, loopPhase("main.excReporter.Start"))

	if err := app.viewReviews.startProxy(ctx); err != nil {
		log.Fatal("kite-relay: screenshot proxy failed", zap.Error(err))
	}
	router := gin.New()
	// 反代信任：禁默认「信任所有代理 + 认 X-Forwarded-For」（否则客户端可伪造 ClientIP →
	// 伪造审计 source_ip / 绕过 / 滥用失败锁定）。空配置 → 信任 none（ClientIP=RemoteAddr，nginx IP 不可伪造）。
	if err := applyTrustedProxies(router, cfg.TrustedProxies); err != nil {
		log.Fatal("kite-relay: 配置信任反代失败（检查 KITE_RELAY_TRUSTED_PROXIES CIDR 格式）", zap.Error(err))
	}
	//  自定义 recovery：捕 HTTP handler panic → 上报 platform exception ingest（恒采·fatal），
	// 再走 stock 恢复语义回 500。excReporter 为 nil（未启用）时 reportPanic no-op，行为等同 gin.Recovery。
	recovery := gin.Recovery()
	if p, ok := installedOperation[ext.RecoveryProvider](app.plugins); ok {
		recovery = p.RecoveryMiddleware()
	}
	router.Use(recovery)
	app.RegisterRoutes(router)
	if err := app.listenTeamTunnelPorts(ctx); err != nil {
		log.Fatal("kite-relay: listen on team tunnel ports", zap.Error(err))
	}

	// 调试隧道边缘：套在路由树外面，按 Host 分流——命中 kite-debug-<id>.<域>
	// 的请求归隧道，其余原样交给控制台与 API。没配承载域时它是透明的。
	app.startLoops(ctx, loopPhase("main.runTunnelSweeper"))

	r.handler = app.tunnelEdge.Wrap(router)
	assembled = true
	return r, nil
}

// Handler 是中继的 HTTP 入口：调试隧道边缘套在路由树外面。
func (r *Relay) Handler() http.Handler { return r.handler }

// Host 是插件看到的核心服务。
func (r *Relay) Host() ext.Host { return r.app }

// Close 按与装配相反的顺序收尾（停后台任务、落缓存、关连接）；只跑一次。
// 通知没有发完时，全部收尾做完后返回错误。
func (r *Relay) Close() error {
	for i := len(r.closers) - 1; i >= 0; i-- {
		r.closers[i]()
	}
	r.closers = nil
	if r.drainFailed.Load() {
		return errNotifyDrainIncomplete
	}
	return nil
}

var errNotifyDrainIncomplete = errors.New("notification deliveries did not finish before shutdown")

// drainNotifications stops the dispatcher and records whether every accepted
// delivery finished.
func (r *Relay) drainNotifications(d *notifyPluginDispatcher, log *zap.Logger, wait time.Duration) {
	if d == nil {
		return
	}
	d.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := d.Drain(ctx); err != nil {
		r.drainFailed.Store(true)
		log.Warn("kite-relay: notify_drain_status=timeout inFlight="+strconv.Itoa(d.InFlight()), zap.Error(err))
		return
	}
	log.Info("kite-relay: notify_drain_status=ok inFlight=0")
}

func (r *Relay) onClose(fn func()) { r.closers = append(r.closers, fn) }

// registerOnShutdown：Shutdown 不会打断正在推送的长连接，先让委托事件推送流与插件登记的长连接各自发完 end 帧退出。
func (r *Relay) registerOnShutdown(srv *http.Server) {
	srv.RegisterOnShutdown(r.app.notificationStreams.closeAll)
	for _, fn := range r.app.pluginHooks.shutdown {
		srv.RegisterOnShutdown(fn)
	}
}

// checkpointBeforeShutdown 在关 HTTP 之前做最后一次在线时间落库。
func (r *Relay) checkpointBeforeShutdown() {
	app, log, checkpointDone := r.app, r.log, r.checkpointDone
	// Finish the periodic writer before the final checkpoint, while daemon
	// connections still populate Online. The signal context is already canceled.
	<-checkpointDone
	checkpointCtx, checkpointCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := app.registry.FlushOnlineLastSeen(checkpointCtx); err != nil {
		log.Warn("machine last-seen shutdown checkpoint failed", zap.Error(err))
	}
	checkpointCancel()
}

// flushAfterShutdown 在 HTTP 关停之后补写拒绝汇总并再排一次审计转发。
func (r *Relay) flushAfterShutdown() {
	app := r.app
	// 被接管的长连接在 Shutdown 期间还可能开新窗口，所以汇总要排在它之后补写；
	// 审计转发器收到取消信号时已做过最后一次上报，这里再排一次，让汇总行也进转发缓冲。
	app.convDenials.flushAll()
	forwardCtx, forwardCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if app.flushAudit != nil {
		app.flushAudit(forwardCtx)
	}
	forwardCancel()
}

// runStaleSweeper 周期扫描：把超心跳超时未活动的机器标离线，并对离线超 grace 仍未重连的机器收尸其
// 在跑会话（grace 收尸，详见 sweepStaleAndReap）。

func (a *App) sweepStaleAndReap() {
	a.sweepPhaseWaitReminders()
	// 结束行动时因机器离线延后收起的会话：上线了、或被收尸了就接着收起；重启后按持久名单续做（只一次）。
	a.resumeTidyAfterRestart()
	a.advanceDeferredTidies()
	timeout := a.cfg.HeartbeatTimeout
	// [fix: live-WS 护栏] WS 仍在 hub 的机器即使 app 心跳帧短暂断流（>timeout）也**不判离线/不挂起会话**——
	// WS 在 hub = daemon 进程确凿存活（pong 维持连接至 pongWait；真死会在 pongWait 内被读循环报错摘出 hub）。
	// 根治：live-WS 机因 app 帧 45s 空档被 SweepStale 误标离线 → 其在跑会话被 suspendRunningSessions 误挂起，
	// 而 Touch 只刷 LastSeen、永不复位 Online（唯 Connect 复位）、会话唯 hello reconcile 才 Resume → WS 没重连
	// 就卡「离线·重连中」直到 30min SuspendTTL 收尸（且挂起态 web 隐藏删除入口 → 用户既恢复不了也删不掉）。
	// 谓词由 hub 快照在 registry/session 锁外求值，避免 registry.mu↔hub.mu 嵌套加锁。真离线（WS 已摘出 hub /
	// 干净断开）不受影响：keepLive=false → 照常挂起收尸，「僵死会话删不掉」防线不回退。
	live := a.hub.OnlineDaemonSet()
	keepLive := func(id string) bool { _, ok := live[id]; return ok }
	dropped := a.registry.SweepStaleExcept(timeout, keepLive)
	for _, id := range dropped {
		if err := a.approvals.DropMachine(id); err != nil {
			a.log.Error("approval cleanup failed", zap.Error(err))
		}
		// 机器离线：撤该机待评审（答案已无处回流）+ 通知 web 收卡（不留幽灵卡）。
		for _, p := range a.reviews.DropMachine(id) {
			a.streamToWeb(p.Req.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
				ReqID: p.Req.ReqID, SessionID: p.Req.SessionID, Status: wire.ReviewStatusCancelled,
			})
		}
		a.log.Info("机器心跳超时标离线", zap.String("machine", id))
		a.announceFleetChange("", id)
	}
	changed := false
	// ① 离线超 grace → 在跑会话先标「挂起·可重连」而非立刻 Done（[修 #13]）：web 显「离线·重连中」而非
	//    「已结束」，daemon 回来即复活（reconcile / 重挂 session.started）。挂起以 SuspendedAt 判定，
	//    DELETE 仍可处理挂起会话，不再依赖 Running=false。
	for _, id := range a.registry.StaleOfflineMachines(timeout) {
		if keepLive(id) {
			continue // 双保险：WS 仍活 → 不挂起（正常路 SweepStaleExcept 已不标其离线，此处兜 pre-fix 残留态）
		}
		if a.suspendRunningSessions(id, "machine_offline", "客户机离线，重连中") {
			changed = true
		}
	}
	// ①' 机器离线通知外发：过 grace 确认真离线的机器（去重，每段离线只发一次）扇出到 owner
	//     配的群机器人 webhook。owner 由 authn.OwnerOf 解析（无主 / dev 逃生 → 跳过）。异步旁路、不阻断收尸。
	for _, m := range a.registry.ClaimOfflineForNotify(machineOfflineNotifyGrace) {
		owner, ok, ownerErr := lookupMachineOwner(a.authn, m.ID)
		if ownerErr != nil {
			a.log.Warn("机器离线通知暂缓：机器归属暂不可用",
				zap.String("machine", m.ID), zap.Error(ownerErr))
			a.registry.releaseOfflineNotifyClaim(m.ID, m.OfflineSince)
			continue
		}
		if ok && owner != "" {
			label := m.DisplayName
			if label == "" {
				label = m.Hostname
			}
			if label == "" {
				label = m.ID
			}
			// 锁屏推送（见 push_notify.go）在确认离线后每段只发一次，复用同一个
			// 去重口径（ClaimOfflineForNotify），与群机器人外发同源，可丢不阻断收尸。
			switch a.pushMachineOffline(owner, m.ID, label, m.OfflineSince) {
			case machineOfflineDeferred:
				a.registry.releaseOfflineNotifyClaim(m.ID, m.OfflineSince)
			case machineOfflineCreated:
				a.notifyChannels.DispatchMachineOffline(owner, m.ID, label)
			}
		}
	}
	// ② 挂起超 SuspendTTL 仍不回 → 真 Done(machine_offline) 收尸（[修 #13]），避免挂起会话无限堆积。
	if a.reapSuspendedStale() {
		changed = true
	}
	if len(dropped) > 0 || changed {
		a.broadcastFleet()
		a.broadcastApproval()
	}
	// 顺路把停在 reported、却没把「结果可以取了」说出去的 direct 委托补发一次（幂等，按分钟节流）。
	a.syncEmptyCompanionTasksThrottled()
}

// pruner / eventPruner 是裁剪能力接口（仅 mysqlAudit / mysqlSessionRepo 实现；内存实现不需裁剪）。
// 抽成接口便于 runRetentionSweeper 单测注入 fake、且 main 不直接依赖具体类型。
type pruner interface {
	Prune(retentionDays int) (int64, error)
}

type eventPruner interface {
	PruneEvents(retentionDays int) (int64, error)
}

// runRetentionSweeper 周期裁剪超期审计 / 已结束会话事件。
// 周期 / 保留天数由 config env 注入（有合理默认）；SweepInterval<=0 关闭裁剪。
// 启动时先跑一次（不等首个 tick），随后按周期跑；裁剪失败只 warn、不影响主流程。

func newLogger(cfg *Config) *zap.Logger {
	var l *zap.Logger
	var err error
	if cfg.IsProd() {
		l, err = zap.NewProduction()
	} else {
		l, err = zap.NewDevelopment()
	}
	if err != nil {
		l = zap.NewExample()
	}
	if _, ok := os.LookupEnv("KITE_RELAY_QUIET"); ok {
		l = zap.NewNop()
	}
	return l
}

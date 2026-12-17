package relay

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

const (
	sessionStateMigrationName   = "0041_session_state_events.sql"
	sessionStateIndexName       = "idx_session_events_state"
	terminalInboxMigrationName  = "0042_terminal_event_inbox.sql"
	terminalDeliveryIndexName   = "uniq_session_events_delivery"
	terminalGenerationIndexName = "idx_session_events_generation"
	terminalInboxTableName      = "terminal_event_inbox"
	terminalPushMigrationName   = "0043_terminal_push_outbox.sql"
	terminalPushTableName       = "terminal_push_outbox"
	terminalFinalMigrationName  = "0044_terminal_session_finalization.sql"
	terminalFinalTableName      = "terminal_session_finalization"
	shellCloseDedupeColumnName  = "shell_close_dedupe_key"
	shellCloseDedupeIndexName   = "uq_audit_shell_close_dedupe"
	actionSessionMigrationName  = "0058_action_session_binding.sql"
	actionProjectSessionIndex   = "idx_action_project_orchestrator_session"
	actionWorkOrderSessionIndex = "idx_work_order_session"
	actionReportsMigrationName  = "0059_action_reports_inbox.sql"
	// 的四版迁移都混了 CREATE TABLE 与 ALTER ADD COLUMN。DDL 自动提交，
	// 进程可能死在两句之间：建表那句已生效、账本还没写。重启后重跑，CREATE TABLE
	// 因为带 IF NOT EXISTS 无碍，ADD COLUMN 却会撞「列已存在」——relay 从此起不来。
	// 这几版因此走加列前先看一眼的路径（见 migrateAddingColumns）。
	actionReservationMigrationName   = "0069_action_slot_reservations.sql"
	actionPlanMigrationName          = "0070_action_plans.sql"
	actionBriefMigrationName         = "0074_action_project_brief.sql"
	delegateCallerSkillMigrationName = "0076_delegate_caller_skill.sql"
	deerlightResultsMigrationName    = "0060_deerlight_attended_results.sql"
	durableLifecycleMigrationName    = "0065_durable_lifecycle.sql"
	evidenceCollectionMigrationName  = "0066_evidence_collection_spec.sql"
	genericResultsMigrationName      = "0068_generic_structured_results.sql"
	// 同样混排：四张新表 + session_archives 三列 + action_plan_nodes 一列 +
	// 一条 CREATE INDEX。走「加列 / 建索引前先看一眼」那条路径。
	codeProjectsMigrationName = "0081_code_projects_and_memory.sql"
	// 纯加列，同样走「加列前先看一眼」那条路径。
	leadRunOptionsMigrationName = "0082_orchestrator_run_options.sql"
	// sessionDispatchMigrationName 给 sessions 加四列；DDL 自动提交，按加列迁移逐列核对。
	sessionDispatchMigrationName = "0126_session_dispatch.sql"
	// agentTasksMigrationName 建陪同行动两张表 + 给 sessions 加三列；建表与加列混排，同上。
	agentTasksMigrationName = "0127_agent_tasks.sql"
	// agentTaskRecordMigrationName 给 agent_tasks 加结束五列 + 建成员快照表；混排，同上。
	agentTaskRecordMigrationName = "0128_agent_task_record.sql"
	// actionCodenameMigrationName 给 agent_tasks / sessions / agent_decisions 加代号行动的列并建一个索引（牵线 J1）；逐句补账，同上。
	actionCodenameMigrationName = "0149_action_codename_columns.sql"
	// notifyImportDigestMigrationName 给 notify_import_payloads 加 imported_digest（增量 import）；单条 ADD COLUMN，半途退出后补账。
	notifyImportDigestMigrationName = "0142_notify_import_digest.sql"
	// lifecycleRetentionMigrationName 给 lifecycle_actions 建一个普通索引（成功回执保留期清理用）；DDL 自动提交，重入同 0149 的 CREATE INDEX：索引已在就只补账。
	lifecycleRetentionMigrationName = "0152_lifecycle_success_retention.sql"
	// actionOverviewMigrationName 建达成条件 / 待办回复 / 幂等键等表并给 agent_task_todos 加五列（行动概览改版 W1）；建表与加列混排，逐句补账。
	actionOverviewMigrationName = "0154_action_overview.sql"
	// agentTasksEndedIndexMigrationName 给在线的 agent_tasks 建一个升序索引（已结束行动按结束时间翻页，S2-2·懒加载 PR2）；CREATE INDEX 重入同 0152，DDL 带锁等待上限同 0149。
	lightActionsMigrationName         = "0190_light_actions.sql"
	lightActionWriterMigrationName    = "0195_light_action_writer_leases.sql"
	agentTasksEndedIndexMigrationName = "0188_agent_tasks_ended_index.sql"
)

var sessionStateIndexColumns = [...]string{"session_id", "type", "seq"}

// MySQLStore 封装一个 database/sql 连接池 + 上下文，供 SessionRepo / AuditSink 复用。
type MySQLStore struct {
	terminalInboxClaimMu sync.Mutex
	db                   *sql.DB
	log                  *zap.Logger
	// Migration locks use an independent connection, including with MaxOpenConns=1.
	migrationLockDB          *sql.DB
	migrationLockWaitSeconds int
	// ctx 是连接生命周期上下文（随 relay 进程；查询用各自短上下文）。
	ctx context.Context
	// ddlLockWaitSeconds > 0 时，迁移里的 DDL 在专用连接上执行并设 lock_wait_timeout，遇锁等待超时 / 死锁重试
	// （牵线 J1 的 0149：给在线的大表加列，不能无限期地等元数据锁而把别的查询一起堵住）。
	// 用原子量：同一个库对象上可以有两个并发的 migrate（0041 的并发首次迁移用例就是这么跑的），
	// 普通 int 会被 -race 判为数据竞争。
	ddlLockWaitSeconds atomic.Int32
	startup            *mysqlMigrationStartup
}

func (p *MySQLStore) SqlDB() *sql.DB { return p.db }

// 迁移 DDL 的元数据锁等待窗口。默认值（5 秒 × 12 次，退避 1–5 秒，合计约 110 秒）与 0149 / 0154 投产时一致，
// 不改默认就是原行为；发布窗口里表上有压不掉的长事务时，由发布成员按需加大（env，范围见下）。
// 窗口 ≈ 次数 × 单次等待 + 退避：超过它 relay 起不来（migrate 失败），所以宁可在发布前查长事务，也不要把它调到无限。
const (
	defaultMigrateDDLLockWaitSeconds = 5
	defaultMigrateDDLRetryAttempts   = 12
	maxMigrateDDLLockWaitSeconds     = 120
	maxMigrateDDLRetryAttempts       = 60
)

// migrateDDLLockWaitSeconds 读 KITE_RELAY_MIGRATE_DDL_LOCK_WAIT_SECONDS（单次 DDL 等元数据锁的秒数，默认 5，范围 1–120）。
func migrateDDLLockWaitSeconds() int32 {
	return int32(inRangeOrDefault(envInt("KITE_RELAY_MIGRATE_DDL_LOCK_WAIT_SECONDS", defaultMigrateDDLLockWaitSeconds), 1, maxMigrateDDLLockWaitSeconds, defaultMigrateDDLLockWaitSeconds))
}

// migrateDDLRetryAttempts 读 KITE_RELAY_MIGRATE_DDL_RETRY_ATTEMPTS（遇锁等待超时 / 死锁最多试几次，默认 12，范围 1–60）。
func migrateDDLRetryAttempts() int {
	return inRangeOrDefault(envInt("KITE_RELAY_MIGRATE_DDL_RETRY_ATTEMPTS", defaultMigrateDDLRetryAttempts), 1, maxMigrateDDLRetryAttempts, defaultMigrateDDLRetryAttempts)
}

// inRangeOrDefault 把配置值收进 [lo, hi]；不在范围内（含 0、负数）一律回默认值，不悄悄夹成边界。
func inRangeOrDefault(v, lo, hi, def int) int {
	if v < lo || v > hi {
		return def
	}
	return v
}

// ddlRetryDelay 是第 attempt 次失败后的退避（1、2、3、4、5 秒封顶）；测试里替换。
var ddlRetryDelay = func(attempt int) time.Duration { return min(time.Duration(attempt+1)*time.Second, 5*time.Second) }

// ddlExec 执行一条迁移 DDL。默认直接走连接池；设了 ddlLockWaitSeconds 就在专用连接上限时并重试。
func (p *MySQLStore) ddlExec(ctx context.Context, stmt string) (sql.Result, error) {
	lockWait := p.ddlLockWaitSeconds.Load()
	if lockWait <= 0 {
		return p.db.ExecContext(ctx, stmt)
	}
	var result sql.Result
	attempt := 0
	policy := schedule.RetryPolicy{MaxAttempts: migrateDDLRetryAttempts(), InitialInterval: time.Second, Multiplier: 1, MaxInterval: 5 * time.Second, Sleep: func(ctx context.Context, _ time.Duration) error {
		timer := time.NewTimer(ddlRetryDelay(attempt - 1))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}}
	err := schedule.Retry(ctx, "migration.ddl", policy, func(work context.Context) (bool, error) {
		attempt++
		// A fresh connection per attempt releases the pool slot before backoff.
		conn, err := p.db.Conn(work)
		if err != nil {
			return false, err
		}
		defer conn.Close()
		if _, err = conn.ExecContext(work, fmt.Sprintf("SET SESSION lock_wait_timeout=%d", lockWait)); err != nil {
			return false, err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = conn.ExecContext(cleanup, "SET SESSION lock_wait_timeout=DEFAULT")
		}()
		result, err = conn.ExecContext(work, stmt)
		var me *mysqldriver.MySQLError
		again := errors.As(err, &me) && (me.Number == 1205 || me.Number == 1213)
		if again {
			p.log.Warn("kite-relay: 迁移 DDL 遇到锁等待，稍后重试", zap.Int("attempt", attempt), zap.Error(err))
		}
		return again, err
	})
	return result, err
}

// DBPool 是 database/sql 连接池参数。
//
// 缘起：`sql.Open` 后**从未设过**任何池参数 → 吃 Go 默认值 MaxIdleConns=2 / MaxOpenConns=unlimited /
// ConnMaxLifetime=forever。生产实测（demo-node 2026-07-15 故障态）：relay→RDS **2 ESTAB + 24 TIME-WAIT、
// 20s 内新建 31 条连接** —— 空闲池只留 2 条，其余查询「建连→查一次→关闭」，每次白付 TCP 握手 + MySQL
// 认证握手（RTT 1.6ms × 数轮）。这是全 relay 所有 DB 路径共担的放大器，在每帧调 authz 的 PTY 热路径上
// 被 `观众数 × 3` 放大成转发停摆（详见 /）。
//
// 取值口径：DSN 指向**生态共享 RDS**，MaxOpen 过大会挤占其它服务的 max_connections 配额，故默认取保守值、
// 全部经 env 可调（禁硬编码，红线）。ConnMaxLifetime 有界是云 RDS 的常规要求（LB / 中间件会单方面掐老连接，
// 连接永生会撞上「invalid connection」）。
type DBPool struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// DefaultDBPool 是未显式配置时的池参数（也是测试路径的取值）。
func DefaultDBPool() DBPool {
	return DBPool{MaxOpenConns: 25, MaxIdleConns: 10, ConnMaxLifetime: 5 * time.Minute, ConnMaxIdleTime: 2 * time.Minute}
}

// apply 把池参数落到 *sql.DB。零值/负值 = 不设该项（沿用 database/sql 默认），便于 env 只覆盖单项。
func (p DBPool) apply(db *sql.DB) {
	if p.MaxOpenConns > 0 {
		db.SetMaxOpenConns(p.MaxOpenConns)
	}
	if p.MaxIdleConns > 0 {
		db.SetMaxIdleConns(p.MaxIdleConns)
	}
	if p.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(p.ConnMaxLifetime)
	}
	if p.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(p.ConnMaxIdleTime)
	}
}

// OpenMySQL 连接并跑迁移（池参数取 DefaultDBPool）。DSN 由 KITE_RELAY_DB_DSN 注入（禁硬编码，红线）。
func OpenMySQL(ctx context.Context, dsn string, log *zap.Logger) (*MySQLStore, error) {
	return OpenMySQLWithPool(ctx, dsn, log, DefaultDBPool())
}

// OpenMySQLRawWithPool 只打开、配置并 Ping MySQL；它绝不创建迁移账本、执行 migration
// 或构造 App。生产 release preflight 与 migrate-only 的 pre-DDL 守门必须走本入口，先在
// 同一 raw DB 上完成账本/全局零态证明，再由调用方显式决定是否允许 migrate。
func OpenMySQLRawWithPool(ctx context.Context, dsn string, log *zap.Logger, pool DBPool) (*MySQLStore, error) {
	var db *sql.DB
	var err error
	if !relayDBInstrumentEnabled() {
		db, err = sql.Open("mysql", dsn)
	} else {
		var cfg *mysqldriver.Config
		cfg, err = mysqldriver.ParseDSN(dsn)
		if err == nil {
			var connector driver.Connector
			connector, err = mysqldriver.NewConnector(cfg)
			if err == nil {
				db = sql.OpenDB(schedule.Instrument(connector, dbpolicy.Enforcer(relayDBPolicyMode(), relayDBPolicyObserver{})))
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	// 必须在 Ping 之前 apply：Ping 会真建首条连接，此时池上限已生效。
	pool.apply(db)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}
	if log == nil {
		log = zap.NewNop()
	}
	lockDB, err := sql.Open("mysql", dsn)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open migration lock connection: %w", err)
	}
	// A returned lock connection must be physically closed, never pooled with
	// application work or silently retained with a server-side named lock.
	lockDB.SetMaxIdleConns(0)
	return &MySQLStore{db: db, log: log, ctx: ctx, migrationLockDB: lockDB, startup: &mysqlMigrationStartup{}}, nil
}

// OpenMySQLWithPool 同 OpenMySQL，但显式指定连接池参数（main.go 走 cfg 注入的值）。
func OpenMySQLWithPool(ctx context.Context, dsn string, log *zap.Logger, pool DBPool) (*MySQLStore, error) {
	m, err := OpenMySQLRawWithPool(ctx, dsn, log, pool)
	if err != nil {
		return nil, err
	}
	if err := m.migrate(ctx); err != nil {
		m.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return m, nil
}

// Close 释放连接池。
func (p *MySQLStore) Close() {
	if p.migrationLockDB != nil {
		_ = p.migrationLockDB.Close()
	}
	if p.db != nil {
		_ = p.db.Close()
	}
}

// Ping 探活底层连接（readyz 就绪探针用）。带超时由调用方控制。
func (p *MySQLStore) Ping(ctx context.Context) error {
	return p.db.PingContext(ctx)
}

// embeddedMigrationNames 返回本二进制真正会执行的 migration 顺序。发布守门与 migrate
// 共用这一个 embedded FS 枚举，禁止另抄 0001..NN 名单造成 release 计划与执行器漂移。
//
// 序列来自 relayMigrationFiles：核心集与各插件集合并后按文件名全局排序。
func embeddedMigrationNames() ([]string, error) {
	files, err := relayMigrationFiles()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.name)
	}
	return names, nil
}

// appliedMigrationNames 只读现有账本。schema_migrations 缺失、不可读或结构漂移均直接
// 返回错误；本函数刻意不 CREATE TABLE，确保生产 pre-DDL gate 失败时数据库零变更。
func (p *MySQLStore) appliedMigrationNames(ctx context.Context) ([]string, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations without DDL: %w", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan schema_migrations: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate schema_migrations: %w", err)
	}
	sort.Strings(names)
	return names, nil
}

// migrate 跑 migrations/*.sql：按文件名升序，已跑过的（记在 schema_migrations）跳过。
// MySQL DDL 自动提交、不可回滚，故无法把建表裹进事务回滚；逐文件 Exec、成功后记版本。
// go-sql-driver/mysql 默认禁止单次 Exec 多条语句，这里把每个 .sql 按 ';' 切分逐条执行
// （不依赖 DSN multiStatements，迁移文件自带逐句分隔即可）。
func (p *MySQLStore) migrate(ctx context.Context) error {
	run := func() error {
		release, err := p.acquireMigrationLock(ctx)
		if err != nil {
			return err
		}
		defer release()
		return p.migrateSequence(ctx)
	}
	if p.startup != nil {
		return p.startup.run(run)
	}
	return run()
}

// The complete sequence, including the ledger table and startup backfills,
// runs only while migrate holds the database-specific named lock.
func (p *MySQLStore) migrateSequence(ctx context.Context) error {
	if _, err := p.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version VARCHAR(191) PRIMARY KEY,
		applied_at DATETIME(6) NOT NULL DEFAULT NOW(6)
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	files, err := relayMigrationFiles()
	if err != nil {
		return err
	}
	logApplied := func(number int, name string) {
		p.log.Info("migration applied", zap.Int("n", number), zap.Int("total", len(files)), zap.String("name", name))
	}
	// Reaching the next entry confirms the previous migration completed, including
	// special handlers that record their own ledger entries and continue early.
	var completed string
	for index, file := range files {
		name, set := file.name, file.fsys
		if completed != "" {
			logApplied(index, completed)
			completed = ""
		}
		ctx := dbpolicy.WithSchemaMigration(ctx, name)
		var exists bool
		if err := p.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=?)`, name,
		).Scan(&exists); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if !exists {
			completed = name
		}
		// Its only target is retired in 0286. Recorded schema checks must not
		// resurrect it or prevent a partially committed retirement from resuming.
		if name == leadRunOptionsMigrationName && exists {
			continue
		}

		if name == sessionPhaseMigration {
			if err := p.migrateSessionPhase(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if steps, ok := closureDDLPlan(name); ok {
			ctx = dbpolicy.WithHistoricalMigration(ctx, name)
			if err := p.migrateClosureDDL(ctx, name, steps, exists); err != nil {
				return err
			}
			if !exists {
				if _, err := p.db.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, name); err != nil {
					return fmt.Errorf("record migration %s: %w", name, err)
				}
			}
			continue
		}
		if name == sessionWaitsMigration {
			if err := p.migrateSessionWaits(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == terminalInboxEpochMigrationIN {
			if err := p.migrateTerminalInboxEpochIN(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == laneCoordinatorMigration {
			if err := p.migrateLaneCoordinator(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == restartPendingMigration {
			if err := p.migrateRestartPending(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == restartReceiptMigration {
			if err := p.migrateRestartReceipts(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == restartAuditIndexMigration {
			if err := p.migrateRestartAuditIndex(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == auditOwnerIndexesMigration {
			if err := p.migrateAuditOwnerIndexes(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == actionCriteriaRefsMigration {
			if err := p.migrateActionCriteriaRefs(ctx); err != nil {
				return err
			}
			continue
		}
		if name == actionProjectBindingsMigration {
			if err := p.migrateActionProjectBindings(ctx); err != nil {
				return err
			}
			continue
		}
		if name == "0232_machine_identity.sql" {
			if err := p.migrateMachineIdentityContract(ctx, name, exists); err != nil {
				return err
			}
			continue
		}
		if name == machinePurposesMigration {
			if err := p.migrateMachinePurposes(ctx, exists); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
			continue
		}
		if name == actionLaneContractMigration {
			if err := p.migrateActionLaneContract(ctx, exists); err != nil {
				return err
			}
			continue
		}
		if name == ntOfflineCleanupIndexMigration {
			if err := p.migrateNTOfflineCleanupIndexes(ctx, exists); err != nil {
				p.log.Warn("optional machine offline cleanup index deferred until next startup", zap.String("migration", name), zap.Error(err))
			}
			continue
		}
		// 0041 只有一条 CREATE INDEX，但 MySQL DDL 会隐式提交：进程可能在索引建成后、
		// schema_migrations 写入前退出。这里显式核对物理 schema，让这种 partial apply
		// 能安全补账；反向不一致（账本已有但索引缺失/错误）则 fail closed。
		if name == sessionStateMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateSessionStateEvents(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		// 0140 是单条 ADD INDEX（大表上原地建，耗时较长）：半途退出后重启不能因为 1061 起不来。
		if name == agentEventsSessionIndexMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateAgentEventsSessionIndex(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		// 0042 含两个 ALTER/INDEX DDL 与一个 CREATE TABLE；任一步都可能在账本写入前
		// 随进程退出而留下 partial apply。与 0041 一样逐个核对物理定义，且账本已有时
		// 对任何反向不一致 fail closed，禁止在未知 schema 上继续收 ACK。
		if name == terminalInboxMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateTerminalEventInbox(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		// 0043/0044 contain auto-committed DDL.  0044 also installs the shell.close
		// generated unique key on audit_log, so its partial states are verified/repaired
		// component-by-component before the migration ledger can advance.
		// Verify the complete physical shape both before and after ledger writes:
		// an unrecorded exact table is a recoverable crash/concurrent-apply case,
		// while a recorded missing/drifted table must fail closed.
		if name == terminalPushMigrationName || name == terminalFinalMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateTerminalOutboxTable(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		// 0065 建四张表，且 params_json 列是它落地过程中后加的。CREATE TABLE IF NOT EXISTS
		// **不会给已存在的表补列**，而账本里一旦有这一行，整个文件就被跳过——于是「跑过 0065 旧版
		// 的库」升上来之后表在、列缺，迁移报成功、relay 正常起来、healthz 全绿，直到第一次委托执行
		// 才在 Warn 日志里静默失败。这里逐个核对物理形态，账本已有却对不上时 fail closed。
		if name == durableLifecycleMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateDurableLifecycle(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		// 0138 has auto-committed table/column/index DDL; recover unrecorded partial
		// application component by component and reject recorded physical drift.
		if name == notifyForwardingMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateNotifyForwarding(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		// 0066 is a single auto-committed ALTER. A process can die after the column is added but
		// before its ledger row is written; recover that exact physical state instead of retrying
		// ALTER and failing with "duplicate column" on every subsequent start.
		if name == evidenceCollectionMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateEvidenceCollectionSpec(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		if name == genericResultsMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateGenericStructuredResults(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		if name == actionSessionMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateActionSessionBinding(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		if name == actionReportsMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateActionReportsInbox(ctx, name, string(body), exists); err != nil {
				return err
			}
			continue
		}
		if name == deerlightResultsMigrationName {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			if err := p.migrateDeerlightAttendedResults(
				ctx, name, string(body), exists,
			); err != nil {
				return err
			}
			continue
		}
		if name == "0171_action_work_records.sql" {
			present, column, err := p.inspectColumn(ctx, "agent_decisions", "intake_id")
			if err != nil {
				return err
			}
			if present && (!exactColumn(column, "varchar(64)", false) || !column.defaultVal.Valid || column.defaultVal.String != "") {
				return fmt.Errorf("migration %s: unexpected agent_decisions.intake_id schema", name)
			}
		}
		if name == "0206_dossier_object_rev.sql" || name == "0196_delivery_retention.sql" || name == "0193_session_deliveries.sql" || name == "0194_session_drafts.sql" || name == "0171_action_work_records.sql" ||
			name == actionReservationMigrationName ||
			name == actionPlanMigrationName ||
			name == "0207_storage_maintenance.sql" || name == "0210_storage_files.sql" || name == "0218_storage_snapshot_schedule.sql" || name == "0225_storage_cleanup_poll_indexes.sql" || name == "0226_terminal_inbox_claim_order.sql" || name == "0227_terminal_inbox_heads.sql" ||
			name == "0216_dsh_answer_shown.sql" || name == "0211_delivery_mention_text.sql" || name == "0212_draft_mentions.sql" || name == "0213_staged_expand_mentions.sql" || name == dshRelayMigrationName ||
			strings.HasPrefix(name, "0072_") ||
			name == actionBriefMigrationName ||
			name == delegateCallerSkillMigrationName ||
			name == codeProjectsMigrationName ||
			name == leadRunOptionsMigrationName ||
			name == sessionDispatchMigrationName ||
			name == agentTasksMigrationName ||
			name == agentTaskRecordMigrationName ||
			name == actionCodenameMigrationName ||
			name == lifecycleRetentionMigrationName ||
			name == actionOverviewMigrationName ||
			name == agentTasksEndedIndexMigrationName || name == lightActionsMigrationName || name == lightActionWriterMigrationName ||
			name == notifyImportDigestMigrationName ||
			name == "0309_audit_via.sql" ||
			name == "0321_submission_notice_origin.sql" || name == "0324_ssh_servers.sql" ||
			name == "0326_mcp_services_egress.sql" || name == "0327_mcp_bindings_credential_ref.sql" ||
			name == "0168_durable_session_and_handoff.sql" || name == "0173_account_deletion.sql" {
			body, err := fs.ReadFile(set, name)
			if err != nil {
				return fmt.Errorf("read migration %s: %w", name, err)
			}
			// 0149 给在线的 agent_tasks 加列、0154 给在线的 agent_task_todos 加列（INSTANT，只要一瞬的元数据锁）、0188 给在线的 agent_tasks 建索引（建索引本身不堵读写，只在开头与收尾要元数据锁，同样不能无限期等）：DDL 带元数据锁等待上限（默认 5 秒，KITE_RELAY_MIGRATE_DDL_LOCK_WAIT_SECONDS 可调），多试几次（退避 1–5 秒，默认最多 12 次，KITE_RELAY_MIGRATE_DDL_RETRY_ATTEMPTS 可调），不无限期堵住别的查询（照 0142）。
			if name == "0216_dsh_answer_shown.sql" || name == "0211_delivery_mention_text.sql" || name == "0212_draft_mentions.sql" || name == "0213_staged_expand_mentions.sql" || name == dshRelayMigrationName || name == "0206_dossier_object_rev.sql" || name == "0196_delivery_retention.sql" || name == "0193_session_deliveries.sql" || name == "0194_session_drafts.sql" || name == actionCodenameMigrationName || name == lifecycleRetentionMigrationName || name == actionOverviewMigrationName || name == agentTasksEndedIndexMigrationName || name == lightActionsMigrationName || name == lightActionWriterMigrationName {
				p.ddlLockWaitSeconds.Store(migrateDDLLockWaitSeconds())
			}
			if name == "0207_storage_maintenance.sql" || name == "0210_storage_files.sql" || name == "0218_storage_snapshot_schedule.sql" || name == "0225_storage_cleanup_poll_indexes.sql" || name == "0226_terminal_inbox_claim_order.sql" || name == "0227_terminal_inbox_heads.sql" {
				p.ddlLockWaitSeconds.Store(migrateDDLLockWaitSeconds()) // Bound the storage DDL independently.
			}
			if name == "0213_staged_expand_mentions.sql" && !exists {
				if err := p.migrateStagedUndoMentions(ctx); err != nil {
					p.ddlLockWaitSeconds.Store(0)
					return err
				}
			}
			migrationCtx := ctx
			if name == "0321_submission_notice_origin.sql" || name == "0324_ssh_servers.sql" {
				migrationCtx = dbpolicy.WithSchemaMigration(ctx, name)
			}
			err = p.migrateAddingColumns(migrationCtx, name, string(body), exists)
			p.ddlLockWaitSeconds.Store(0)
			if err != nil {
				return err
			}
			continue
		}
		if exists {
			continue
		}
		body, err := fs.ReadFile(set, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		// DDL 自动提交，逐句执行（按 ';' 切分，跳过空白 / 纯注释片段）。
		for _, stmt := range splitSQLStatements(string(body)) {
			if _, err := p.execSchemaMigrationStatement(ctx, name, stmt); err != nil {
				return fmt.Errorf("exec migration %s: %w", name, err)
			}
		}
		if file.after != nil {
			if err := file.after(ctx, p.db, p.log); err != nil {
				return err
			}
		}
		if _, err := p.db.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, name); err != nil {
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	}
	if completed != "" {
		logApplied(len(files), completed)
	}
	return nil
}

// execSchemaMigrationStatement keeps historical retired-object authorization
// separate from startup writes to registered tables.
func (p *MySQLStore) execSchemaMigrationStatement(ctx context.Context, name, stmt string) (sql.Result, error) {
	// The old profile-copy backfill has no consumer and its source and target
	// are both retired. Keep the immutable historical SQL, without copying data.
	if strings.HasPrefix(name, "0056_") && strings.HasPrefix(strings.TrimSpace(stmt), "INSERT INTO") {
		return driver.RowsAffected(0), nil
	}

	ctx = dbpolicy.WithSchemaMigration(ctx, name)
	return p.db.ExecContext(dbpolicy.WithHistoricalMigration(ctx, name), stmt)
}

func (p *MySQLStore) migrateDeerlightAttendedResults(
	ctx context.Context,
	migration, body string,
	recorded bool,
) error {
	present, def, err := p.inspectColumn(
		ctx, "action_work_reports", "result_json",
	)
	if err != nil {
		return fmt.Errorf("inspect migration %s result_json: %w", migration, err)
	}
	exact := present &&
		exactColumn(def, "json", true) &&
		!def.defaultVal.Valid
	if recorded {
		if !exact {
			return fmt.Errorf(
				"migration %s physical schema mismatch at action_work_reports.result_json",
				migration,
			)
		}
		return nil
	}
	if present && !exact {
		return fmt.Errorf(
			"migration %s partial schema mismatch at action_work_reports.result_json",
			migration,
		)
	}
	if !present {
		for _, stmt := range splitSQLStatements(body) {
			if _, err := p.db.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("exec migration %s: %w", migration, err)
			}
		}
	}
	if present, def, err = p.inspectColumn(
		ctx, "action_work_reports", "result_json",
	); err != nil {
		return fmt.Errorf(
			"validate migration %s action_work_reports.result_json: %w",
			migration, err,
		)
	}
	if !present || !exactColumn(def, "json", true) || def.defaultVal.Valid {
		return fmt.Errorf(
			"validate migration %s action_work_reports.result_json: physical schema mismatch",
			migration,
		)
	}
	if _, err := p.db.ExecContext(
		ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, migration,
	); err != nil {
		return fmt.Errorf("record migration %s: %w", migration, err)
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", migration))
	return nil
}

type actionReportsColumnSpec struct {
	table        string
	column       string
	columnType   string
	nullable     bool
	hasDefault   bool
	defaultValue string
}

var actionReportsColumnSpecs = [...]actionReportsColumnSpec{
	{table: "action_work_reports", column: "owner", columnType: "varchar(191)"},
	{table: "action_work_reports", column: "project_id", columnType: "varchar(64)"},
	{table: "action_work_reports", column: "work_order_id", columnType: "varchar(64)"},
	{table: "action_work_reports", column: "attempt", columnType: "int unsigned"},
	{table: "action_work_reports", column: "session_id", columnType: "varchar(64)"},
	{table: "action_work_reports", column: "schema_name", columnType: "varchar(128)"},
	{table: "action_work_reports", column: "completion_state", columnType: "varchar(32)"},
	{table: "action_work_reports", column: "summary", columnType: "text"},
	{table: "action_work_reports", column: "changes_json", columnType: "json"},
	{table: "action_work_reports", column: "evidence_refs_json", columnType: "json"},
	{table: "action_work_reports", column: "decision_requests_json", columnType: "json"},
	{table: "action_work_reports", column: "follow_ups_json", columnType: "json"},
	{table: "action_work_reports", column: "idempotency_key", columnType: "varchar(191)"},
	{table: "action_work_reports", column: "revision", columnType: "bigint unsigned"},
	{table: "action_work_reports", column: "created_at", columnType: "datetime(6)"},
	{table: "action_work_reports", column: "updated_at", columnType: "datetime(6)"},
	// 这份清单是 **0059 建表那一刻**的物理形状锚点，不是「当前表有哪些列」。
	//
	// 后来加列的迁移（0093 的 summary_total_runes、0096 的 review_decision）**不进这里**：
	// 加进来会让 0059 的校验去要求一列它根本没建过的东西，于是每一条 MySQL 用例都在
	// migrate 那一步就红——本地不带 DSN 时全绿，带上 DSN 才炸（2026-08-29 实撞，
	// 正是本仓 mysql-gated-tests-need-dsn 那条教训）。
	{table: "action_decision_inbox", column: "seq", columnType: "bigint unsigned"},
	{table: "action_decision_inbox", column: "id", columnType: "varchar(64)"},
	{table: "action_decision_inbox", column: "owner", columnType: "varchar(191)"},
	{table: "action_decision_inbox", column: "project_id", columnType: "varchar(64)"},
	{
		table: "action_decision_inbox", column: "work_order_id",
		columnType: "varchar(64)", nullable: true,
	},
	{
		table: "action_decision_inbox", column: "attempt",
		columnType: "int unsigned", hasDefault: true, defaultValue: "0",
	},
	{table: "action_decision_inbox", column: "event_type", columnType: "varchar(64)"},
	{table: "action_decision_inbox", column: "payload_json", columnType: "json"},
	{table: "action_decision_inbox", column: "idempotency_key", columnType: "varchar(191)"},
	{
		table: "action_decision_inbox", column: "acked_at",
		columnType: "datetime(6)", nullable: true,
	},
	{
		table: "action_decision_inbox", column: "acked_by_session_id",
		columnType: "varchar(64)", hasDefault: true, defaultValue: "",
	},
	{table: "action_decision_inbox", column: "created_at", columnType: "datetime(6)"},
}

func (p *MySQLStore) requireExactActionReportsSchema(
	ctx context.Context,
	migration string,
) error {
	for _, spec := range actionReportsColumnSpecs {
		present, def, err := p.inspectColumn(ctx, spec.table, spec.column)
		if err != nil {
			return fmt.Errorf(
				"validate migration %s %s.%s: %w",
				migration, spec.table, spec.column, err,
			)
		}
		if !present ||
			!exactColumn(def, spec.columnType, spec.nullable) ||
			def.defaultVal.Valid != spec.hasDefault ||
			(spec.hasDefault && def.defaultVal.String != spec.defaultValue) {
			return fmt.Errorf(
				"migration %s physical schema mismatch at %s.%s: type=%s nullable=%s default=%v",
				migration, spec.table, spec.column,
				def.columnType, def.nullable, def.defaultVal,
			)
		}
	}
	var seqExtra string
	if err := p.db.QueryRowContext(ctx,
		`SELECT EXTRA
		   FROM information_schema.columns
		  WHERE table_schema=DATABASE()
		    AND table_name='action_decision_inbox' AND column_name='seq'`,
	).Scan(&seqExtra); err != nil || !strings.EqualFold(seqExtra, "auto_increment") {
		return fmt.Errorf(
			"migration %s physical schema mismatch at action_decision_inbox.seq extra=%q: %v",
			migration, seqExtra, err,
		)
	}
	for _, index := range []struct {
		table, name string
		columns     []string
		unique      bool
	}{
		{
			table: "action_work_reports", name: "PRIMARY",
			columns: []string{"work_order_id", "attempt", "revision"}, unique: true,
		},
		{
			table: "action_work_reports", name: "uq_action_report_idempotency",
			columns: []string{"owner", "work_order_id", "attempt", "idempotency_key"},
			unique:  true,
		},
		{
			table: "action_work_reports", name: "idx_action_report_project",
			columns: []string{"owner", "project_id", "created_at"},
		},
		{
			table: "action_decision_inbox", name: "PRIMARY",
			columns: []string{"seq"}, unique: true,
		},
		{
			table: "action_decision_inbox", name: "uq_action_inbox_id",
			columns: []string{"id"}, unique: true,
		},
		{
			table: "action_decision_inbox", name: "uq_action_inbox_idempotency",
			columns: []string{"owner", "project_id", "idempotency_key"}, unique: true,
		},
		{
			table: "action_decision_inbox", name: "idx_action_inbox_project",
			columns: []string{"owner", "project_id", "seq"},
		},
		{
			table: "action_decision_inbox", name: "idx_action_inbox_unacked",
			columns: []string{"owner", "project_id", "acked_at", "seq"},
		},
	} {
		present, exact, got, err := p.inspectIndex(
			ctx, index.table, index.name, index.columns, index.unique,
		)
		if err != nil {
			return fmt.Errorf(
				"validate migration %s index %s: %w",
				migration, index.name, err,
			)
		}
		if !present || !exact {
			return fmt.Errorf(
				"migration %s physical index mismatch at %s.%s: %s",
				migration, index.table, index.name, got,
			)
		}
	}
	for _, foreignKey := range []struct {
		table, name, column, referencedTable, referencedColumn string
	}{
		{
			table: "action_work_reports", name: "fk_action_report_project",
			column: "project_id", referencedTable: "action_projects", referencedColumn: "id",
		},
		{
			table: "action_work_reports", name: "fk_action_report_work_order",
			column: "work_order_id", referencedTable: "work_orders", referencedColumn: "id",
		},
		{
			table: "action_decision_inbox", name: "fk_action_inbox_project",
			column: "project_id", referencedTable: "action_projects", referencedColumn: "id",
		},
		{
			table: "action_decision_inbox", name: "fk_action_inbox_work_order",
			column: "work_order_id", referencedTable: "work_orders", referencedColumn: "id",
		},
	} {
		var referencedTable, referencedColumn, deleteRule string
		err := p.db.QueryRowContext(ctx,
			`SELECT k.REFERENCED_TABLE_NAME, k.REFERENCED_COLUMN_NAME, r.DELETE_RULE
			   FROM information_schema.key_column_usage k
			   JOIN information_schema.referential_constraints r
			     ON r.CONSTRAINT_SCHEMA=k.CONSTRAINT_SCHEMA
			    AND r.TABLE_NAME=k.TABLE_NAME
			    AND r.CONSTRAINT_NAME=k.CONSTRAINT_NAME
			  WHERE k.CONSTRAINT_SCHEMA=DATABASE()
			    AND k.TABLE_NAME=? AND k.CONSTRAINT_NAME=? AND k.COLUMN_NAME=?`,
			foreignKey.table, foreignKey.name, foreignKey.column,
		).Scan(&referencedTable, &referencedColumn, &deleteRule)
		if err != nil ||
			referencedTable != foreignKey.referencedTable ||
			referencedColumn != foreignKey.referencedColumn ||
			!strings.EqualFold(deleteRule, "CASCADE") {
			return fmt.Errorf(
				"migration %s physical foreign key mismatch at %s.%s: ref=%s.%s delete=%s: %v",
				migration, foreignKey.table, foreignKey.name,
				referencedTable, referencedColumn, deleteRule, err,
			)
		}
	}
	return nil
}

// durableLifecycleTables 是 0065 建的四张表。缺任何一张都说明这个库的 schema 与账本对不上。
var durableLifecycleTables = [...]string{
	"lifecycle_actions",
	"artifact_refs",
	"evidence_obligations",
	"deerlight_sync_obligations",
}

// durableLifecycleColumns 是几个**曾经或将来可能被就地补上**的列。params_json 就是实例：
// 它在 0065 落地过程中后加，如果只靠 CREATE TABLE IF NOT EXISTS，老库永远等不到它。
var durableLifecycleColumns = [...]struct {
	table  string
	column string
}{
	{"lifecycle_actions", "params_json"},
	{"lifecycle_actions", "authorization_expires_at"},
	{"artifact_refs", "workspace_digest"},
	{"evidence_obligations", "verify_receipt_json"},
	{"deerlight_sync_obligations", "expected_version"},
}

func (p *MySQLStore) requireExactDurableLifecycleSchema(ctx context.Context, migration string) error {
	for _, table := range durableLifecycleTables {
		var exists bool
		if err := p.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM information_schema.tables
			   WHERE table_schema=DATABASE() AND table_name=?)`, table,
		).Scan(&exists); err != nil {
			return fmt.Errorf("validate migration %s table %s: %w", migration, table, err)
		}
		if !exists {
			return fmt.Errorf(
				"migration %s 已记账但表 %s 不存在——schema 与账本不一致，拒绝在未知 schema 上启动。"+
					"补法：新增一个 0066 迁移把缺失对象建起来，不要改 %s",
				migration, table, migration,
			)
		}
	}
	for _, spec := range durableLifecycleColumns {
		present, _, err := p.inspectColumn(ctx, spec.table, spec.column)
		if err != nil {
			return fmt.Errorf(
				"validate migration %s %s.%s: %w", migration, spec.table, spec.column, err,
			)
		}
		if !present {
			return fmt.Errorf(
				"migration %s 已记账但列 %s.%s 缺失——这正是「跑过旧版 0065 的库」的形态："+
					"CREATE TABLE IF NOT EXISTS 不补列，账本却已经记上了。"+
					"补法：新增 0066 迁移 ALTER TABLE %s ADD COLUMN %s，不要改 %s",
				migration, spec.table, spec.column, spec.table, spec.column, migration,
			)
		}
	}
	return nil
}

func (p *MySQLStore) migrateDurableLifecycle(
	ctx context.Context,
	name, body string,
	recorded bool,
) error {
	if recorded {
		return p.requireExactDurableLifecycleSchema(ctx, name)
	}
	for _, stmt := range splitSQLStatements(body) {
		if _, err := p.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	if err := p.requireExactDurableLifecycleSchema(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

func (p *MySQLStore) requireExactEvidenceCollectionSpec(ctx context.Context, migration string) error {
	present, def, err := p.inspectColumn(ctx, "evidence_obligations", "collection_json")
	if err != nil {
		return fmt.Errorf("validate migration %s evidence_obligations.collection_json: %w", migration, err)
	}
	if !present || !exactColumn(def, "json", true) || def.defaultVal.Valid {
		return fmt.Errorf(
			"migration %s physical schema mismatch at evidence_obligations.collection_json: present=%v type=%s nullable=%s default=%v",
			migration, present, def.columnType, def.nullable, def.defaultVal,
		)
	}
	return nil
}

func (p *MySQLStore) migrateEvidenceCollectionSpec(
	ctx context.Context,
	name, body string,
	recorded bool,
) error {
	present, _, err := p.inspectColumn(ctx, "evidence_obligations", "collection_json")
	if err != nil {
		return fmt.Errorf("inspect migration %s: %w", name, err)
	}
	if recorded || present {
		if err := p.requireExactEvidenceCollectionSpec(ctx, name); err != nil {
			return err
		}
		if !recorded {
			if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
				return err
			}
			p.log.Info("kite-relay: 迁移账本已从物理 schema 自愈", zap.String("version", name))
		}
		return nil
	}
	statements := splitSQLStatements(body)
	if len(statements) != 1 {
		return fmt.Errorf("migration %s must contain exactly one ALTER TABLE statement, got %d", name, len(statements))
	}
	if _, err := p.db.ExecContext(ctx, statements[0]); err != nil {
		// A concurrent relay may have completed the ALTER between our inspection and execution.
		// Accept only the exact resulting column; every other failure remains fatal.
		if validateErr := p.requireExactEvidenceCollectionSpec(ctx, name); validateErr != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	if err := p.requireExactEvidenceCollectionSpec(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	if err := p.requireExactEvidenceCollectionSpec(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

func (p *MySQLStore) requireExactGenericStructuredResults(ctx context.Context, migration string) error {
	contractPresent, contract, err := p.inspectColumn(ctx, "work_orders", "result_contract")
	if err != nil {
		return fmt.Errorf("validate migration %s work_orders.result_contract: %w", migration, err)
	}
	requiredPresent, required, err := p.inspectColumn(ctx, "work_orders", "result_required")
	if err != nil {
		return fmt.Errorf("validate migration %s work_orders.result_required: %w", migration, err)
	}
	contractExact := contractPresent && exactColumn(contract, "text", true) && !contract.defaultVal.Valid
	requiredExact := requiredPresent && exactColumn(required, "tinyint(1)", false) &&
		required.defaultVal.Valid && required.defaultVal.String == "0"
	if !contractExact || !requiredExact {
		return fmt.Errorf(
			"migration %s physical schema mismatch at generic result declaration: contract=(present=%v type=%s nullable=%s default=%v) required=(present=%v type=%s nullable=%s default=%v)",
			migration, contractPresent, contract.columnType, contract.nullable, contract.defaultVal,
			requiredPresent, required.columnType, required.nullable, required.defaultVal,
		)
	}
	return nil
}

func (p *MySQLStore) migrateGenericStructuredResults(
	ctx context.Context,
	name, body string,
	recorded bool,
) error {
	contractPresent, _, err := p.inspectColumn(ctx, "work_orders", "result_contract")
	if err != nil {
		return fmt.Errorf("inspect migration %s result_contract: %w", name, err)
	}
	requiredPresent, _, err := p.inspectColumn(ctx, "work_orders", "result_required")
	if err != nil {
		return fmt.Errorf("inspect migration %s result_required: %w", name, err)
	}
	if recorded || contractPresent || requiredPresent {
		if err := p.requireExactGenericStructuredResults(ctx, name); err != nil {
			return err
		}
		if !recorded {
			if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
				return err
			}
			p.log.Info("kite-relay: 迁移账本已从物理 schema 自愈", zap.String("version", name))
		}
		return nil
	}
	statements := splitSQLStatements(body)
	if len(statements) != 1 {
		return fmt.Errorf("migration %s must contain exactly one ALTER TABLE statement, got %d", name, len(statements))
	}
	if _, err := p.db.ExecContext(ctx, statements[0]); err != nil {
		if validateErr := p.requireExactGenericStructuredResults(ctx, name); validateErr != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	if err := p.requireExactGenericStructuredResults(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	if err := p.requireExactGenericStructuredResults(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

func (p *MySQLStore) migrateActionReportsInbox(
	ctx context.Context,
	name, body string,
	recorded bool,
) error {
	if recorded {
		return p.requireExactActionReportsSchema(ctx, name)
	}
	for _, stmt := range splitSQLStatements(body) {
		if _, err := p.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	if err := p.requireExactActionReportsSchema(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

type actionSessionColumnSpec struct {
	table        string
	column       string
	columnType   string
	nullable     bool
	hasDefault   bool
	defaultValue string
}

var actionSessionColumnSpecs = [...]actionSessionColumnSpec{
	{
		table: "sessions", column: "action_project_id",
		columnType: "varchar(64)", hasDefault: true, defaultValue: "",
	},
	{
		table: "sessions", column: "action_work_order_id",
		columnType: "varchar(64)", hasDefault: true, defaultValue: "",
	},
	{
		table: "sessions", column: "action_role",
		columnType: "varchar(16)", hasDefault: true, defaultValue: "",
	},
	{
		table: "sessions", column: "action_attempt",
		columnType: "int unsigned", hasDefault: true, defaultValue: "0",
	},
	{
		table: "action_projects", column: "orchestrator_session_id",
		columnType: "varchar(64)", hasDefault: true, defaultValue: "",
	},
	{
		table: "work_orders", column: "resource_plan_json",
		columnType: "json", nullable: true,
	},
	{
		table: "action_resource_locks", column: "last_acquired_at",
		columnType: "datetime(6)", nullable: true,
	},
	{
		table: "resource_claim_demands", column: "cooldown_seconds",
		columnType: "int unsigned", hasDefault: true, defaultValue: "0",
	},
}

func actionSessionColumnExact(def mysqlColumnDefinition, spec actionSessionColumnSpec) bool {
	return exactColumn(def, spec.columnType, spec.nullable) &&
		def.defaultVal.Valid == spec.hasDefault &&
		(!spec.hasDefault || def.defaultVal.String == spec.defaultValue)
}

func (p *MySQLStore) requireExactActionSessionSchema(
	ctx context.Context,
	migration string,
) error {
	for _, spec := range actionSessionColumnSpecs {
		present, def, err := p.inspectColumn(ctx, spec.table, spec.column)
		if err != nil {
			return fmt.Errorf(
				"validate migration %s %s.%s: %w",
				migration, spec.table, spec.column, err,
			)
		}
		if !present || !actionSessionColumnExact(def, spec) {
			return fmt.Errorf(
				"migration %s physical schema mismatch at %s.%s: type=%s nullable=%s default=%v",
				migration, spec.table, spec.column,
				def.columnType, def.nullable, def.defaultVal,
			)
		}
	}
	for _, index := range []struct {
		table, name string
		columns     []string
	}{
		{
			table: "action_projects", name: actionProjectSessionIndex,
			columns: []string{"owner", "orchestrator_session_id"},
		},
		{
			table: "work_orders", name: actionWorkOrderSessionIndex,
			columns: []string{"owner", "session_id"},
		},
	} {
		present, exact, got, err := p.inspectIndex(
			ctx, index.table, index.name, index.columns, false,
		)
		if err != nil {
			return fmt.Errorf(
				"validate migration %s index %s: %w",
				migration, index.name, err,
			)
		}
		if !present || !exact {
			return fmt.Errorf(
				"migration %s physical index mismatch at %s: %s",
				migration, index.name, got,
			)
		}
	}
	return nil
}

func (p *MySQLStore) migrateActionSessionBinding(
	ctx context.Context,
	name, body string,
	recorded bool,
) error {
	if recorded {
		return p.requireExactActionSessionSchema(ctx, name)
	}
	stmts := splitSQLStatements(body)
	const actionSessionIndexCount = 2
	if len(stmts) != len(actionSessionColumnSpecs)+actionSessionIndexCount {
		return fmt.Errorf(
			"migration %s must contain %d additive columns/indexes, got %d statements",
			name, len(actionSessionColumnSpecs)+actionSessionIndexCount, len(stmts),
		)
	}
	for i, spec := range actionSessionColumnSpecs {
		present, def, err := p.inspectColumn(ctx, spec.table, spec.column)
		if err != nil {
			return fmt.Errorf(
				"validate migration %s %s.%s: %w",
				name, spec.table, spec.column, err,
			)
		}
		if present {
			if !actionSessionColumnExact(def, spec) {
				return fmt.Errorf(
					"migration %s found incompatible partial column %s.%s",
					name, spec.table, spec.column,
				)
			}
			continue
		}
		if _, err := p.db.ExecContext(ctx, stmts[i]); err != nil &&
			!isMySQLErrorNumber(err, 1060) {
			return fmt.Errorf(
				"exec migration %s add %s.%s: %w",
				name, spec.table, spec.column, err,
			)
		}
		present, def, err = p.inspectColumn(ctx, spec.table, spec.column)
		if err != nil || !present || !actionSessionColumnExact(def, spec) {
			return fmt.Errorf(
				"migration %s concurrent/partial create is not exact at %s.%s",
				name, spec.table, spec.column,
			)
		}
	}
	for i, index := range []struct {
		table, name string
		columns     []string
	}{
		{
			table: "action_projects", name: actionProjectSessionIndex,
			columns: []string{"owner", "orchestrator_session_id"},
		},
		{
			table: "work_orders", name: actionWorkOrderSessionIndex,
			columns: []string{"owner", "session_id"},
		},
	} {
		present, exact, got, err := p.inspectIndex(
			ctx, index.table, index.name, index.columns, false,
		)
		if err != nil {
			return fmt.Errorf("validate migration %s index %s: %w", name, index.name, err)
		}
		if present {
			if !exact {
				return fmt.Errorf(
					"migration %s found incompatible partial index %s: %s",
					name, index.name, got,
				)
			}
			continue
		}
		stmt := stmts[len(actionSessionColumnSpecs)+i]
		if _, err := p.db.ExecContext(ctx, stmt); err != nil &&
			!isMySQLErrorNumber(err, 1061) {
			return fmt.Errorf("exec migration %s add index %s: %w", name, index.name, err)
		}
		present, exact, got, err = p.inspectIndex(
			ctx, index.table, index.name, index.columns, false,
		)
		if err != nil || !present || !exact {
			return fmt.Errorf(
				"migration %s concurrent/partial index is not exact at %s: %s",
				name, index.name, got,
			)
		}
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	if err := p.requireExactActionSessionSchema(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

type mysqlIndexPart struct {
	column    sql.NullString
	seq       int
	nonUnique int
	subPart   sql.NullInt64
	indexType string
}

// sessionStateIndexDefinition returns both presence and an exact definition match. The index
// created by 0041 must be a non-unique BTREE over the three complete columns in this exact order;
// accepting a prefix/unique/extra-column index could silently change correctness or write semantics.
func (p *MySQLStore) sessionStateIndexDefinition(ctx context.Context) (bool, bool, string, error) {
	rows, err := p.db.QueryContext(ctx, `
		SELECT COLUMN_NAME, SEQ_IN_INDEX, NON_UNIQUE, SUB_PART, INDEX_TYPE
		FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name='session_events' AND index_name=?
		ORDER BY SEQ_IN_INDEX`, sessionStateIndexName)
	if err != nil {
		return false, false, "", fmt.Errorf("inspect index %s: %w", sessionStateIndexName, err)
	}
	defer rows.Close()

	var parts []mysqlIndexPart
	for rows.Next() {
		var part mysqlIndexPart
		if err := rows.Scan(&part.column, &part.seq, &part.nonUnique, &part.subPart, &part.indexType); err != nil {
			return false, false, "", fmt.Errorf("inspect index %s row: %w", sessionStateIndexName, err)
		}
		parts = append(parts, part)
	}
	if err := rows.Err(); err != nil {
		return false, false, "", fmt.Errorf("inspect index %s rows: %w", sessionStateIndexName, err)
	}
	if len(parts) == 0 {
		return false, false, "missing", nil
	}

	description := make([]string, 0, len(parts))
	exact := len(parts) == len(sessionStateIndexColumns)
	for i, part := range parts {
		column := "<expression>"
		if part.column.Valid {
			column = part.column.String
		}
		subPart := "full"
		if part.subPart.Valid {
			subPart = fmt.Sprintf("prefix:%d", part.subPart.Int64)
		}
		description = append(description, fmt.Sprintf("%d:%s/%s/non_unique=%d/%s", part.seq, column, part.indexType, part.nonUnique, subPart))
		if i >= len(sessionStateIndexColumns) || !part.column.Valid || part.column.String != sessionStateIndexColumns[i] ||
			part.seq != i+1 || part.nonUnique != 1 || part.subPart.Valid || !strings.EqualFold(part.indexType, "BTREE") {
			exact = false
		}
	}
	return true, exact, strings.Join(description, ", "), nil
}

func sessionStateIndexDefinitionError(migration, got string) error {
	return fmt.Errorf("migration %s requires index %s as non-unique BTREE full columns (session_id,type,seq), got %s; refusing to continue",
		migration, sessionStateIndexName, got)
}

func isMySQLErrorNumber(err error, number uint16) bool {
	var mysqlErr *mysqldriver.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == number
}

// recordMigrationConcurrentSafe only relaxes duplicate ledger insertion. This is needed when two
// relay instances race through 0041; every caller has already verified the exact physical index.
func (p *MySQLStore) recordMigrationConcurrentSafe(ctx context.Context, name string) error {
	if _, err := p.db.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, name); err != nil {
		if !isMySQLErrorNumber(err, 1062) {
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		var exists bool
		if queryErr := p.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=?)`, name,
		).Scan(&exists); queryErr != nil {
			return fmt.Errorf("confirm concurrently recorded migration %s: %w", name, queryErr)
		}
		if !exists {
			return fmt.Errorf("record migration %s returned duplicate key but ledger row is absent", name)
		}
	}
	return nil
}

func (p *MySQLStore) requireExactSessionStateIndex(ctx context.Context, migration string) error {
	present, exact, got, err := p.sessionStateIndexDefinition(ctx)
	if err != nil {
		return fmt.Errorf("validate migration %s: %w", migration, err)
	}
	if !present || !exact {
		return sessionStateIndexDefinitionError(migration, got)
	}
	return nil
}

// recoverConcurrentSessionStateIndexCreate accepts only MySQL's duplicate-index-name error and
// only after proving that the winner created the exact 0041 definition. A same-name wrong index is
// never swallowed.
func (p *MySQLStore) recoverConcurrentSessionStateIndexCreate(ctx context.Context, migration string, createErr error) error {
	if !isMySQLErrorNumber(createErr, 1061) {
		return fmt.Errorf("exec migration %s: %w", migration, createErr)
	}
	if err := p.requireExactSessionStateIndex(ctx, migration); err != nil {
		return fmt.Errorf("exec migration %s hit duplicate index name during concurrent apply, but schema is not the required definition: %w", migration, err)
	}
	return nil
}

func (p *MySQLStore) migrateSessionStateEvents(ctx context.Context, name, body string, recorded bool) error {
	present, exact, got, err := p.sessionStateIndexDefinition(ctx)
	if err != nil {
		return fmt.Errorf("validate migration %s: %w", name, err)
	}
	if recorded {
		if !present || !exact {
			return sessionStateIndexDefinitionError(name, got)
		}
		return nil
	}
	if present {
		if !exact {
			return sessionStateIndexDefinitionError(name, got)
		}
		if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
			return err
		}
		if err := p.requireExactSessionStateIndex(ctx, name); err != nil {
			return err
		}
		p.log.Info("kite-relay: 迁移账本已从物理 schema 自愈", zap.String("version", name))
		return nil
	}

	stmts := splitSQLStatements(body)
	if len(stmts) != 1 {
		return fmt.Errorf("migration %s must contain exactly one CREATE INDEX statement, got %d", name, len(stmts))
	}
	if _, err := p.db.ExecContext(ctx, stmts[0]); err != nil {
		if recoverErr := p.recoverConcurrentSessionStateIndexCreate(ctx, name, err); recoverErr != nil {
			return recoverErr
		}
	}
	if err := p.requireExactSessionStateIndex(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	// 账本写入后再核一次，避免把任何边界竞态固化成“已迁移但 schema 缺失”。
	if err := p.requireExactSessionStateIndex(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

type mysqlColumnDefinition struct {
	name       string
	columnType string
	nullable   string
	defaultVal sql.NullString
}

func (p *MySQLStore) inspectColumn(ctx context.Context, table, column string) (bool, mysqlColumnDefinition, error) {
	var def mysqlColumnDefinition
	err := p.db.QueryRowContext(ctx, `SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT
		FROM information_schema.columns
		WHERE table_schema=DATABASE() AND table_name=? AND column_name=?`, table, column).
		Scan(&def.name, &def.columnType, &def.nullable, &def.defaultVal)
	if errors.Is(err, sql.ErrNoRows) {
		return false, mysqlColumnDefinition{}, nil
	}
	if err != nil {
		return false, mysqlColumnDefinition{}, err
	}
	return true, def, nil
}

func exactColumn(def mysqlColumnDefinition, columnType string, nullable bool) bool {
	wantNullable := "NO"
	if nullable {
		wantNullable = "YES"
	}
	return normalizeMySQLColumnType(def.columnType) == normalizeMySQLColumnType(columnType) &&
		strings.EqualFold(def.nullable, wantNullable)
}

func normalizeMySQLColumnType(columnType string) string {
	// MySQL 8.0.17 stopped reporting deprecated integer display widths while older
	// 8.0 releases (including the production-compatible 8.0.13 gate) still expose
	// BIGINT(20) / INT(10) UNSIGNED through information_schema.  A display width does
	// not change the stored value domain, so ignore it only for the five integer
	// families.  Widths on VARCHAR/CHAR/DECIMAL and signedness remain exact.
	normalized := strings.ToLower(strings.Join(strings.Fields(columnType), " "))
	for _, integerType := range []string{"tinyint", "smallint", "mediumint", "bigint", "int"} {
		prefix := integerType + "("
		if !strings.HasPrefix(normalized, prefix) {
			continue
		}
		closeAt := strings.IndexByte(normalized[len(prefix):], ')')
		if closeAt < 0 {
			return normalized
		}
		closeAt += len(prefix)
		width := normalized[len(prefix):closeAt]
		if width == "" {
			return normalized
		}
		for _, ch := range width {
			if ch < '0' || ch > '9' {
				return normalized
			}
		}
		return integerType + normalized[closeAt+1:]
	}
	return normalized
}

func (p *MySQLStore) inspectIndex(ctx context.Context, table, index string, want []string, unique bool) (bool, bool, string, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT COLUMN_NAME, SEQ_IN_INDEX, NON_UNIQUE, SUB_PART, INDEX_TYPE
		FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name=? AND index_name=? ORDER BY SEQ_IN_INDEX`, table, index)
	if err != nil {
		return false, false, "", err
	}
	defer rows.Close()
	var parts []mysqlIndexPart
	for rows.Next() {
		var part mysqlIndexPart
		if err := rows.Scan(&part.column, &part.seq, &part.nonUnique, &part.subPart, &part.indexType); err != nil {
			return false, false, "", err
		}
		parts = append(parts, part)
	}
	if err := rows.Err(); err != nil {
		return false, false, "", err
	}
	if len(parts) == 0 {
		return false, false, "missing", nil
	}
	description := make([]string, 0, len(parts))
	exact := len(parts) == len(want)
	wantNonUnique := 1
	if unique {
		wantNonUnique = 0
	}
	for i, part := range parts {
		column := "<expression>"
		if part.column.Valid {
			column = part.column.String
		}
		description = append(description, fmt.Sprintf("%d:%s/%s/non_unique=%d", part.seq, column, part.indexType, part.nonUnique))
		if i >= len(want) || !part.column.Valid || part.column.String != want[i] || part.seq != i+1 ||
			part.nonUnique != wantNonUnique || part.subPart.Valid || !strings.EqualFold(part.indexType, "BTREE") {
			exact = false
		}
	}
	return true, exact, strings.Join(description, ", "), nil
}

func terminalInboxSchemaError(migration, got string) error {
	return fmt.Errorf("migration %s requires exact terminal inbox schema, got %s; refusing to continue", migration, got)
}

func (p *MySQLStore) terminalDeliverySchema(ctx context.Context) (bool, bool, string, error) {
	present, column, err := p.inspectColumn(ctx, "session_events", "delivery_id")
	if err != nil {
		return false, false, "", err
	}
	if !present {
		return false, false, "delivery_id missing", nil
	}
	if !exactColumn(column, "varchar(191)", true) {
		return true, false, fmt.Sprintf("delivery_id %s nullable=%s", column.columnType, column.nullable), nil
	}
	indexPresent, indexExact, indexGot, err := p.inspectIndex(ctx, "session_events", terminalDeliveryIndexName,
		[]string{"session_id", "delivery_id"}, true)
	if err != nil {
		return true, false, "", err
	}
	if !indexPresent || !indexExact {
		return true, false, "delivery index " + indexGot, nil
	}
	generationPresent, generationColumn, err := p.inspectColumn(ctx, "session_events", "generation")
	if err != nil {
		return true, false, "", err
	}
	if !generationPresent || !exactColumn(generationColumn, "varchar(191)", true) {
		return true, false, fmt.Sprintf("generation present=%v type=%s nullable=%s",
			generationPresent, generationColumn.columnType, generationColumn.nullable), nil
	}
	generationIndexPresent, generationIndexExact, generationIndexGot, err := p.inspectIndex(ctx,
		"session_events", terminalGenerationIndexName, []string{"session_id", "type", "generation"}, false)
	if err != nil {
		return true, false, "", err
	}
	if !generationIndexPresent || !generationIndexExact {
		return true, false, "generation index " + generationIndexGot, nil
	}
	return true, true, "exact", nil
}

func (p *MySQLStore) terminalInboxTableSchema(ctx context.Context) (bool, bool, string, error) {
	var engine string
	err := p.db.QueryRowContext(ctx, `SELECT ENGINE FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_name=?`, terminalInboxTableName).Scan(&engine)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, "table missing", nil
	}
	if err != nil {
		return false, false, "", err
	}
	if !strings.EqualFold(engine, "InnoDB") {
		return true, false, "engine=" + engine, nil
	}
	expected := map[string]struct {
		typ          string
		nullable     bool
		defaultValue string
		hasDefault   bool
	}{
		"machine_id": {typ: "varchar(191)"}, "delivery_id": {typ: "varchar(191)"},
		"session_id": {typ: "varchar(191)"}, "session_seq": {typ: "bigint"},
		"type": {typ: "varchar(64)"}, "frame": {typ: "json"}, "payload_sha": {typ: "char(64)"},
		"status":       {typ: "varchar(16)", defaultValue: "pending", hasDefault: true},
		"attempts":     {typ: "int unsigned", defaultValue: "0", hasDefault: true},
		"available_at": {typ: "datetime(6)"}, "lease_owner": {typ: "varchar(191)", nullable: true},
		"lease_until": {typ: "datetime(6)", nullable: true}, "last_error": {typ: "text", nullable: true},
		"received_at": {typ: "datetime(6)"}, "updated_at": {typ: "datetime(6)"},
		"applied_at": {typ: "datetime(6)", nullable: true},
	}
	rows, err := p.db.QueryContext(ctx, `SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT
		FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=?`, terminalInboxTableName)
	if err != nil {
		return true, false, "", err
	}
	seen := make(map[string]bool, len(expected))
	for rows.Next() {
		var def mysqlColumnDefinition
		if err := rows.Scan(&def.name, &def.columnType, &def.nullable, &def.defaultVal); err != nil {
			_ = rows.Close()
			return true, false, "", err
		}
		if terminalInboxEpochColumnIN(def) {
			continue
		}
		want, ok := expected[def.name]
		if !ok || !exactColumn(def, want.typ, want.nullable) || def.defaultVal.Valid != want.hasDefault ||
			(want.hasDefault && def.defaultVal.String != want.defaultValue) {
			_ = rows.Close()
			return true, false, fmt.Sprintf("column %s %s nullable=%s default=%v", def.name, def.columnType, def.nullable, def.defaultVal), nil
		}
		seen[def.name] = true
	}
	if err := rows.Close(); err != nil {
		return true, false, "", err
	}
	if err := rows.Err(); err != nil {
		return true, false, "", err
	}
	if len(seen) != len(expected) {
		return true, false, fmt.Sprintf("columns=%d want=%d", len(seen), len(expected)), nil
	}
	checks := []struct {
		name    string
		columns []string
		unique  bool
	}{
		{"PRIMARY", []string{"machine_id", "delivery_id"}, true},
		{"uniq_terminal_inbox_session_seq", []string{"machine_id", "session_id", "session_seq"}, true},
		{"idx_terminal_inbox_ready", []string{"status", "available_at", "lease_until", "received_at"}, false},
		{"idx_terminal_inbox_session_status", []string{"machine_id", "session_id", "status", "session_seq"}, false},
		{"idx_terminal_inbox_stale", []string{"status", "received_at"}, false},
		{"idx_terminal_inbox_applied_retention", []string{"status", "applied_at"}, false},
		{"idx_terminal_inbox_dead_retention", []string{"status", "updated_at"}, false},
	}
	for _, check := range checks {
		present, exact, got, err := p.inspectTerminalInboxIndexIN(ctx, terminalInboxTableName, check.name, check.columns, check.unique)
		if err != nil {
			return true, false, "", err
		}
		if !present || !exact {
			return true, false, check.name + " " + got, nil
		}
	}
	return true, true, "exact", nil
}

func (p *MySQLStore) requireExactTerminalInboxSchema(ctx context.Context, migration string) error {
	_, deliveryExact, deliveryGot, err := p.terminalDeliverySchema(ctx)
	if err != nil {
		return fmt.Errorf("validate migration %s delivery schema: %w", migration, err)
	}
	_, inboxExact, inboxGot, err := p.terminalInboxTableSchema(ctx)
	if err != nil {
		return fmt.Errorf("validate migration %s inbox schema: %w", migration, err)
	}
	if !deliveryExact || !inboxExact {
		return terminalInboxSchemaError(migration, deliveryGot+"; "+inboxGot)
	}
	return nil
}

func (p *MySQLStore) migrateTerminalEventInbox(ctx context.Context, name, body string, recorded bool) error {
	if recorded {
		return p.requireExactTerminalInboxSchema(ctx, name)
	}
	stmts := splitSQLStatements(body)
	if len(stmts) != 5 {
		return fmt.Errorf("migration %s must contain two columns, two indexes and inbox table, got %d statements", name, len(stmts))
	}

	columnPresent, column, err := p.inspectColumn(ctx, "session_events", "delivery_id")
	if err != nil {
		return fmt.Errorf("validate migration %s delivery_id: %w", name, err)
	}
	if columnPresent && !exactColumn(column, "varchar(191)", true) {
		return terminalInboxSchemaError(name, fmt.Sprintf("delivery_id %s nullable=%s", column.columnType, column.nullable))
	}
	if !columnPresent {
		if _, err := p.db.ExecContext(ctx, stmts[0]); err != nil && !isMySQLErrorNumber(err, 1060) {
			return fmt.Errorf("exec migration %s add delivery_id: %w", name, err)
		}
		present, got, inspectErr := p.inspectColumn(ctx, "session_events", "delivery_id")
		if inspectErr != nil || !present || !exactColumn(got, "varchar(191)", true) {
			return terminalInboxSchemaError(name, "delivery_id concurrent/partial create is not exact")
		}
	}

	generationPresent, generationColumn, err := p.inspectColumn(ctx, "session_events", "generation")
	if err != nil {
		return fmt.Errorf("validate migration %s generation: %w", name, err)
	}
	if generationPresent && !exactColumn(generationColumn, "varchar(191)", true) {
		return terminalInboxSchemaError(name, fmt.Sprintf("generation %s nullable=%s", generationColumn.columnType, generationColumn.nullable))
	}
	if !generationPresent {
		if _, err := p.db.ExecContext(ctx, stmts[1]); err != nil && !isMySQLErrorNumber(err, 1060) {
			return fmt.Errorf("exec migration %s add generation: %w", name, err)
		}
		present, got, inspectErr := p.inspectColumn(ctx, "session_events", "generation")
		if inspectErr != nil || !present || !exactColumn(got, "varchar(191)", true) {
			return terminalInboxSchemaError(name, "generation concurrent/partial create is not exact")
		}
	}
	indexPresent, indexExact, indexGot, err := p.inspectIndex(ctx, "session_events", terminalDeliveryIndexName,
		[]string{"session_id", "delivery_id"}, true)
	if err != nil {
		return fmt.Errorf("validate migration %s delivery index: %w", name, err)
	}
	if indexPresent && !indexExact {
		return terminalInboxSchemaError(name, "delivery index "+indexGot)
	}
	if !indexPresent {
		if _, err := p.db.ExecContext(ctx, stmts[2]); err != nil && !isMySQLErrorNumber(err, 1061) {
			return fmt.Errorf("exec migration %s create delivery index: %w", name, err)
		}
		present, exact, got, inspectErr := p.inspectIndex(ctx, "session_events", terminalDeliveryIndexName,
			[]string{"session_id", "delivery_id"}, true)
		if inspectErr != nil || !present || !exact {
			return terminalInboxSchemaError(name, "delivery index concurrent/partial create "+got)
		}
	}

	generationIndexPresent, generationIndexExact, generationIndexGot, err := p.inspectIndex(ctx,
		"session_events", terminalGenerationIndexName, []string{"session_id", "type", "generation"}, false)
	if err != nil {
		return fmt.Errorf("validate migration %s generation index: %w", name, err)
	}
	if generationIndexPresent && !generationIndexExact {
		return terminalInboxSchemaError(name, "generation index "+generationIndexGot)
	}
	if !generationIndexPresent {
		if _, err := p.db.ExecContext(ctx, stmts[3]); err != nil && !isMySQLErrorNumber(err, 1061) {
			return fmt.Errorf("exec migration %s create generation index: %w", name, err)
		}
		present, exact, got, inspectErr := p.inspectIndex(ctx, "session_events", terminalGenerationIndexName,
			[]string{"session_id", "type", "generation"}, false)
		if inspectErr != nil || !present || !exact {
			return terminalInboxSchemaError(name, "generation index concurrent/partial create "+got)
		}
	}

	if _, err := p.db.ExecContext(ctx, stmts[4]); err != nil {
		return fmt.Errorf("exec migration %s create inbox: %w", name, err)
	}
	if err := p.requireExactTerminalInboxSchema(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	if err := p.requireExactTerminalInboxSchema(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

type mysqlExpectedColumn struct {
	typ          string
	nullable     bool
	defaultValue string
	hasDefault   bool
}

type mysqlExpectedIndex struct {
	name    string
	columns []string
	unique  bool
}

func terminalOutboxSchemaError(migration, got string) error {
	return fmt.Errorf("migration %s requires exact terminal outbox schema, got %s; refusing to continue", migration, got)
}

// exactTerminalOutboxTableSchema verifies every column and index, not merely the
// existence of the table.  CREATE TABLE IF NOT EXISTS otherwise turns a partial or
// manually drifted table into a silently recorded migration.
func (p *MySQLStore) exactTerminalOutboxTableSchema(ctx context.Context, table string,
	expected map[string]mysqlExpectedColumn, indexes []mysqlExpectedIndex,
) (bool, bool, string, error) {
	var engine string
	err := p.db.QueryRowContext(ctx, `SELECT ENGINE FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_name=?`, table).Scan(&engine)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, "table missing", nil
	}
	if err != nil {
		return false, false, "", err
	}
	if !strings.EqualFold(engine, "InnoDB") {
		return true, false, "engine=" + engine, nil
	}

	rows, err := p.db.QueryContext(ctx, `SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT
		FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=?`, table)
	if err != nil {
		return true, false, "", err
	}
	seen := make(map[string]bool, len(expected))
	for rows.Next() {
		var def mysqlColumnDefinition
		if err := rows.Scan(&def.name, &def.columnType, &def.nullable, &def.defaultVal); err != nil {
			_ = rows.Close()
			return true, false, "", err
		}
		want, ok := expected[def.name]
		if !ok || !exactColumn(def, want.typ, want.nullable) || def.defaultVal.Valid != want.hasDefault ||
			(want.hasDefault && def.defaultVal.String != want.defaultValue) {
			_ = rows.Close()
			return true, false, fmt.Sprintf("column %s %s nullable=%s default=%v", def.name, def.columnType, def.nullable, def.defaultVal), nil
		}
		seen[def.name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return true, false, "", err
	}
	if err := rows.Close(); err != nil {
		return true, false, "", err
	}
	if len(seen) != len(expected) {
		return true, false, fmt.Sprintf("columns=%d want=%d", len(seen), len(expected)), nil
	}

	wantIndexNames := make(map[string]bool, len(indexes))
	for _, index := range indexes {
		wantIndexNames[index.name] = true
		present, exact, got, err := p.inspectIndex(ctx, table, index.name, index.columns, index.unique)
		if err != nil {
			return true, false, "", err
		}
		if !present || !exact {
			return true, false, index.name + " " + got, nil
		}
	}
	indexRows, err := p.db.QueryContext(ctx, `SELECT DISTINCT INDEX_NAME
		FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=?`, table)
	if err != nil {
		return true, false, "", err
	}
	for indexRows.Next() {
		var name string
		if err := indexRows.Scan(&name); err != nil {
			_ = indexRows.Close()
			return true, false, "", err
		}
		if !wantIndexNames[name] {
			_ = indexRows.Close()
			return true, false, "unexpected index " + name, nil
		}
	}
	if err := indexRows.Err(); err != nil {
		_ = indexRows.Close()
		return true, false, "", err
	}
	if err := indexRows.Close(); err != nil {
		return true, false, "", err
	}
	return true, true, "exact", nil
}

func (p *MySQLStore) terminalPushTableSchema(ctx context.Context) (bool, bool, string, error) {
	columns := map[string]mysqlExpectedColumn{
		"dedupe_key": {typ: "varchar(191)"}, "event": {typ: "json"},
		"payload_sha":  {typ: "char(64)"},
		"status":       {typ: "varchar(16)", defaultValue: "pending", hasDefault: true},
		"attempts":     {typ: "int unsigned", defaultValue: "0", hasDefault: true},
		"available_at": {typ: "datetime(6)"},
		"lease_owner":  {typ: "varchar(191)", nullable: true},
		"lease_until":  {typ: "datetime(6)", nullable: true},
		"last_error":   {typ: "text", nullable: true},
		"created_at":   {typ: "datetime(6)"}, "updated_at": {typ: "datetime(6)"},
		"applied_at": {typ: "datetime(6)", nullable: true},
	}
	indexes := []mysqlExpectedIndex{
		{name: "PRIMARY", columns: []string{"dedupe_key"}, unique: true},
		{name: "idx_terminal_push_ready", columns: []string{"status", "available_at", "lease_until", "created_at"}},
		{name: "idx_terminal_push_applied", columns: []string{"status", "applied_at"}},
	}
	return p.exactTerminalOutboxTableSchema(ctx, terminalPushTableName, columns, indexes)
}

func (p *MySQLStore) terminalFinalizationTableSchema(ctx context.Context) (bool, bool, string, error) {
	columns := map[string]mysqlExpectedColumn{
		"finalization_key": {typ: "varchar(191)"}, "session_id": {typ: "varchar(191)"},
		"machine_id": {typ: "varchar(191)"},
		"code":       {typ: "varchar(191)", defaultValue: "", hasDefault: true},
		"ops_event":  {typ: "json"}, "traffic_event": {typ: "json", nullable: true},
		"shell_audit":          {typ: "json", nullable: true},
		"session_notification": {typ: "json", nullable: true},
		"payload_sha":          {typ: "char(64)"},
		"status":               {typ: "varchar(16)", defaultValue: "pending", hasDefault: true},
		"attempts":             {typ: "int unsigned", defaultValue: "0", hasDefault: true},
		"available_at":         {typ: "datetime(6)"},
		"lease_owner":          {typ: "varchar(191)", nullable: true},
		"lease_until":          {typ: "datetime(6)", nullable: true},
		"last_error":           {typ: "text", nullable: true},
		"traffic_applied_at":   {typ: "datetime(6)", nullable: true},
		"ops_applied_at":       {typ: "datetime(6)", nullable: true},
		"created_at":           {typ: "datetime(6)"}, "updated_at": {typ: "datetime(6)"},
		"applied_at": {typ: "datetime(6)", nullable: true},
	}
	indexes := []mysqlExpectedIndex{
		{name: "PRIMARY", columns: []string{"finalization_key"}, unique: true},
		{name: "idx_terminal_finalization_ready", columns: []string{"status", "available_at", "lease_until", "created_at"}},
		{name: "idx_terminal_finalization_session", columns: []string{"session_id", "created_at"}},
		{name: "idx_terminal_finalization_applied", columns: []string{"status", "applied_at"}},
	}
	return p.exactTerminalOutboxTableSchema(ctx, terminalFinalTableName, columns, indexes)
}

func normalizeMySQLGenerationExpression(expression string) string {
	// information_schema adds charset introducers and redundant parentheses depending
	// on the server/table charset.  Remove only those representation details, then
	// require an exact canonical expression so a subtly broader dedupe predicate is
	// never blessed as migration 0044.
	expression = strings.ReplaceAll(expression, "\\'", "'")
	expression = strings.ToLower(strings.ReplaceAll(expression, "`", ""))
	var out strings.Builder
	for i := 0; i < len(expression); {
		if expression[i] == '_' {
			j := i + 1
			for j < len(expression) && ((expression[j] >= 'a' && expression[j] <= 'z') ||
				(expression[j] >= '0' && expression[j] <= '9')) {
				j++
			}
			if j > i+1 && j < len(expression) && expression[j] == '\'' {
				i = j // retain the quote, discard only the _charset introducer.
				continue
			}
		}
		ch := expression[i]
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' && ch != '(' && ch != ')' {
			out.WriteByte(ch)
		}
		i++
	}
	return out.String()
}

const shellCloseDedupeCanonicalExpression = "casewhenkind='shell.close'andtarget<>''thentargetelsenullend"

func (p *MySQLStore) shellCloseAuditDedupeColumnSchema(ctx context.Context) (bool, bool, string, error) {
	var columnType, nullable, extra, expression string
	err := p.db.QueryRowContext(ctx, `SELECT COLUMN_TYPE,IS_NULLABLE,EXTRA,GENERATION_EXPRESSION
		FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='audit_log' AND column_name=?`,
		shellCloseDedupeColumnName).Scan(&columnType, &nullable, &extra, &expression)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, "generated column missing", nil
	}
	if err != nil {
		return false, false, "", err
	}
	normalizedExpression := normalizeMySQLGenerationExpression(expression)
	columnExact := strings.EqualFold(columnType, "varchar(191)") && strings.EqualFold(nullable, "YES") &&
		strings.EqualFold(strings.TrimSpace(extra), "VIRTUAL GENERATED") &&
		normalizedExpression == shellCloseDedupeCanonicalExpression
	if !columnExact {
		return true, false, fmt.Sprintf("generated column type=%s nullable=%s extra=%s expression=%s",
			columnType, nullable, extra, expression), nil
	}
	return true, true, "exact", nil
}

func (p *MySQLStore) shellCloseAuditDedupeIndexSchema(ctx context.Context) (bool, bool, string, error) {
	return p.inspectIndex(ctx, "audit_log", shellCloseDedupeIndexName,
		[]string{shellCloseDedupeColumnName}, true)

}

func (p *MySQLStore) shellCloseAuditDedupeSchema(ctx context.Context) (bool, bool, string, error) {
	columnPresent, columnExact, columnGot, err := p.shellCloseAuditDedupeColumnSchema(ctx)
	if err != nil {
		return false, false, "", err
	}
	indexPresent, indexExact, indexGot, err := p.shellCloseAuditDedupeIndexSchema(ctx)
	if err != nil {
		return false, false, "", err
	}
	present := columnPresent || indexPresent
	exact := columnPresent && columnExact && indexPresent && indexExact
	if exact {
		return true, true, "exact", nil
	}
	return present, false, "column=" + columnGot + "; index=" + indexGot, nil
}

func (p *MySQLStore) terminalOutboxTableSchema(ctx context.Context, migration string) (bool, bool, string, error) {
	switch migration {
	case terminalPushMigrationName:
		return p.terminalPushTableSchema(ctx)
	case terminalFinalMigrationName:
		tablePresent, tableExact, tableGot, err := p.terminalFinalizationTableSchema(ctx)
		if err != nil {
			return false, false, "", err
		}
		auditPresent, auditExact, auditGot, err := p.shellCloseAuditDedupeSchema(ctx)
		if err != nil {
			return false, false, "", err
		}
		present := tablePresent || auditPresent
		if tablePresent && tableExact && auditPresent && auditExact {
			return true, true, "exact", nil
		}
		return present, false, "finalization=" + tableGot + "; audit=" + auditGot, nil
	default:
		return false, false, "", fmt.Errorf("unsupported terminal outbox migration %s", migration)
	}
}

func (p *MySQLStore) requireExactTerminalOutboxSchema(ctx context.Context, migration string) error {
	present, exact, got, err := p.terminalOutboxTableSchema(ctx, migration)
	if err != nil {
		return fmt.Errorf("validate migration %s: %w", migration, err)
	}
	if !present || !exact {
		return terminalOutboxSchemaError(migration, got)
	}
	return nil
}

func (p *MySQLStore) migrateTerminalOutboxTable(ctx context.Context, name, body string, recorded bool) error {
	stmts := splitSQLStatements(body)
	wantStatements := 1
	if name == terminalFinalMigrationName {
		wantStatements = 3
	}
	if len(stmts) != wantStatements {
		return fmt.Errorf("migration %s must contain exactly %d recoverable DDL statements, got %d",
			name, wantStatements, len(stmts))
	}
	present, exact, got, err := p.terminalOutboxTableSchema(ctx, name)
	if err != nil {
		return fmt.Errorf("validate migration %s: %w", name, err)
	}
	if recorded {
		if !present || !exact {
			return terminalOutboxSchemaError(name, got)
		}
		return nil
	}
	if present && exact {
		if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
			return err
		}
		if err := p.requireExactTerminalOutboxSchema(ctx, name); err != nil {
			return err
		}
		p.log.Info("kite-relay: 迁移账本已从物理 schema 自愈", zap.String("version", name))
		return nil
	}
	if name == terminalFinalMigrationName {
		tablePresent, tableExact, tableGot, err := p.terminalFinalizationTableSchema(ctx)
		if err != nil {
			return fmt.Errorf("validate migration %s finalization table: %w", name, err)
		}
		if tablePresent && !tableExact {
			return terminalOutboxSchemaError(name, "finalization="+tableGot)
		}
		columnPresent, columnExact, columnGot, err := p.shellCloseAuditDedupeColumnSchema(ctx)
		if err != nil {
			return fmt.Errorf("validate migration %s audit dedupe column: %w", name, err)
		}
		if columnPresent && !columnExact {
			return terminalOutboxSchemaError(name, "audit column="+columnGot)
		}
		indexPresent, indexExact, indexGot, err := p.shellCloseAuditDedupeIndexSchema(ctx)
		if err != nil {
			return fmt.Errorf("validate migration %s audit dedupe index: %w", name, err)
		}
		if indexPresent && !indexExact {
			return terminalOutboxSchemaError(name, "audit index="+indexGot)
		}
		if indexPresent && !columnPresent {
			return terminalOutboxSchemaError(name, "audit index exists without generated column")
		}
		if !tablePresent {
			if _, err := p.db.ExecContext(ctx, stmts[0]); err != nil {
				return fmt.Errorf("exec migration %s finalization table: %w", name, err)
			}
		}
		if !columnPresent {
			if _, err := p.db.ExecContext(ctx, stmts[1]); err != nil {
				return fmt.Errorf("exec migration %s shell.close dedupe column: %w", name, err)
			}
		}
		if !indexPresent {
			if _, err := p.db.ExecContext(ctx, stmts[2]); err != nil {
				return fmt.Errorf("exec migration %s shell.close dedupe index: %w", name, err)
			}
		}
	} else {
		if present && !exact {
			return terminalOutboxSchemaError(name, got)
		}
		if _, err := p.db.ExecContext(ctx, stmts[0]); err != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	if err := p.requireExactTerminalOutboxSchema(ctx, name); err != nil {
		return err
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	if err := p.requireExactTerminalOutboxSchema(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}

// splitSQLStatements 把一段 SQL 按 ';' 切成单条可执行语句，丢弃空白与纯注释片段
// （迁移文件只用简单 DDL，不含字符串字面量里的分号，按 ';' 朴素切分即可）。
//
// **先逐行剥掉整行 `--` 注释、再按 ';' 切**（顺序关键）：注释文本里可能含 ';'（如 0033-0036 的
// 「逐句以 ';' 分隔」说明），若先按 ';' 切，注释会被从分号处切断——后半截（如 ` 分隔（migrate 按 '`）
// 不再以 `--` 起头 → 被当成 SQL 语句拼进后续 DDL → MySQL 语法错。先剥注释再切即根治（且防复发）。
func splitSQLStatements(body string) []string {
	// ① 逐行剥掉整行注释与空行（整行 `--`；迁移只用整行注释，不用行尾内联注释）。
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "--") {
			continue
		}
		lines = append(lines, line)
	}
	// ② 剩下的纯 SQL 再按 ';' 朴素切分。
	var out []string
	for _, raw := range strings.Split(strings.Join(lines, "\n"), ";") {
		stmt := strings.TrimSpace(raw)
		if stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// mysqlSessionRepo 是 SessionRepo 的 MySQL 实现。
type mysqlSessionRepo struct {
	pg           *MySQLStore
	residentCL   *cache.Resident
	residentMuCL sync.Mutex
}

// NewMysqlSessionRepo 构建 MySQL 会话仓。
func NewMysqlSessionRepo(pg *MySQLStore) *mysqlSessionRepo {
	return &mysqlSessionRepo{pg: pg, residentCL: standaloneResidentCL("sessions")}
}

func (r *mysqlSessionRepo) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.pg.ctx, 10*time.Second)
}

func (r *mysqlSessionRepo) SaveSession(s Session) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		if s.EndedAt == nil || s.taskEndDeferred {
			return saveSessionUsing(ctx, r.pg.db, s)
		}
		return r.saveEndedSessionCA2(ctx, s)
	})
}

type persistedTerminalTarget struct {
	wire.TerminalTarget
	terminalSessionFacts
}

type sessionSQLWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveSessionUsing(ctx context.Context, db sessionSQLWriter, s Session) error {
	normalizeSessionPhase(&s)
	var phaseFailure any
	if s.PhaseFailure != nil {
		body, err := json.Marshal(safePhaseFailure(s.PhaseFailure))
		if err != nil {
			return err
		}
		phaseFailure = string(body)
	}
	var target any
	if s.Target != nil {
		body, err := json.Marshal(persistedTerminalTarget{*s.Target, s.terminalFacts})
		if err != nil {
			return err
		}
		target = string(body)
	}
	// term_snapshot 空串落 NULL（节省 + 语义清晰：无快照 = NULL）。
	var snap any
	if s.TermSnapshot != "" {
		snap = s.TermSnapshot
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine_id, agent, vendor, workspace, title, title_source, started_by, agent_locale,
			action_project_id, action_work_order_id, action_role, action_attempt,
			purpose, started_via, tui, kind, running, phase, started_at, updated_at, ended_at, code,
			term_snapshot, term_snapshot_seq,
			dispatched_by_session, dispatched_by_credential, dispatch_ref, dispatch_goal,
			task_id, task_role, task_lane, last_notice_json,
			transport, pending_resume_request_id, pending_resume_at,
			phase_run_id, phase_legacy, phase_generation, phase_failure_json, phase_wait_started_at, phase_wait_notified_at,
			server_id, target_json, operator_session_id
		)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
			machine_id=IF(archive_machine_id<>'' AND archive_machine_id=VALUES(machine_id), machine_id, VALUES(machine_id)),
			agent=VALUES(agent),
			vendor=VALUES(vendor),
			workspace=VALUES(workspace),
			title=VALUES(title),
			title_source=VALUES(title_source),
			started_by=VALUES(started_by),
			action_project_id=VALUES(action_project_id),
			action_work_order_id=VALUES(action_work_order_id),
			action_role=VALUES(action_role),
			action_attempt=VALUES(action_attempt),
			purpose=VALUES(purpose),
			started_via=VALUES(started_via),
			tui=VALUES(tui),
			kind=VALUES(kind),
			running=VALUES(running),
			phase=VALUES(phase),
			updated_at=VALUES(updated_at),
			ended_at=VALUES(ended_at),
			code=VALUES(code),
			term_snapshot=VALUES(term_snapshot),
			term_snapshot_seq=VALUES(term_snapshot_seq),
			dispatched_by_session=VALUES(dispatched_by_session),
			dispatched_by_credential=VALUES(dispatched_by_credential),
			dispatch_ref=VALUES(dispatch_ref),
			dispatch_goal=VALUES(dispatch_goal),
			task_role=IF(task_id='',VALUES(task_role),task_role),
			task_lane=IF(task_id='',VALUES(task_lane),task_lane),
			task_id=IF(task_id='',VALUES(task_id),task_id),
			last_notice_json=VALUES(last_notice_json),
			transport=VALUES(transport),
			pending_resume_request_id=VALUES(pending_resume_request_id),
			pending_resume_at=VALUES(pending_resume_at),
			phase_run_id=VALUES(phase_run_id),
			phase_legacy=VALUES(phase_legacy),
			phase_generation=VALUES(phase_generation),
			phase_failure_json=VALUES(phase_failure_json),
			phase_wait_started_at=VALUES(phase_wait_started_at),
			phase_wait_notified_at=VALUES(phase_wait_notified_at),
			server_id=VALUES(server_id),
			target_json=VALUES(target_json),
			operator_session_id=VALUES(operator_session_id)
	`,
		s.ID, s.MachineID, s.Agent, s.Vendor, s.Workspace, s.Title, s.TitleSource, s.StartedBy, s.AgentLocale,
		s.ActionProjectID, s.ActionWorkOrderID, s.ActionRole, s.ActionAttempt,
		s.Purpose, s.StartedVia, s.TUI, s.Kind, s.Running, s.Phase, s.StartedAt, s.UpdatedAt, s.EndedAt, s.Code,
		snap, s.TermSnapshotSeq,
		s.DispatchedBySession, s.DispatchedByCredential, s.DispatchRef, s.Goal,
		s.TaskID, s.TaskRole, s.TaskLane, encodeSessionNotice(s.LastNotice),
		string(s.Transport), s.PendingResumeRequestID, pendingResumeAtColumn(s.PendingResumeAt),
		s.RunID, s.PhaseLegacy, s.PhaseGeneration, phaseFailure, s.PhaseWaitStartedAt, s.PhaseWaitNotifiedAt,
		nullableString(s.ServerID), target, nullableString(s.Operator),
	)
	return err
}

// pendingResumeAtColumn：零值落 NULL。
func pendingResumeAtColumn(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

// DeleteSession 在一个事务里删会话事件 + 会话行（无 FK 无级联，手动删两表）。
// 审计表（audit_log）不动——审计流水独立持久、不可篡改。
func (r *mysqlSessionRepo) DeleteSession(id string) error {
	return r.deleteSession(id, false)
}

func (r *mysqlSessionRepo) DeleteSessionKeepingConversation(id string) error {
	return r.deleteSession(id, true)
}

func (r *mysqlSessionRepo) deleteSession(id string, keep bool) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		tx, err := r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := deleteSessionTx(ctx, tx, id, keep); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func convArchiveAccountTx(ctx context.Context, tx *sql.Tx, s convStoredStream) (string, error) {
	var startedBy string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(started_by,'') FROM sessions WHERE id=?`, s.ID).Scan(&startedBy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return archiveAccountFor(s.Owner, Session{StartedBy: startedBy}), nil
}

func sealStreamForDelete(stream *convStoredStream) {
	if !stream.EndedAt.Valid {
		stream.EndedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	}
	stream.State, stream.Meta.Complete = convSealed, false
	if stream.Meta.EndedAt == 0 {
		stream.Meta.EndedAt = stream.EndedAt.Time.UnixMilli()
	}
}

func keepConvForDeleteTx(ctx context.Context, tx *sql.Tx, stream *convStoredStream, archived, keep bool) (bool, error) {
	unreadable := stream.State == convLive || stream.State == convBackfilling || stream.State == convDetached
	hasArchive := archived
	needsArchive := false
	if !archived && keep {
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_items WHERE session_id=?)`, stream.ID).Scan(&needsArchive)
		if err != nil {
			return false, err
		}
	}
	if needsArchive {
		account, err := convArchiveAccountTx(ctx, tx, *stream)
		if err != nil {
			return false, err
		}
		if _, err = ensureRecordOnlyArchiveTx(ctx, tx, *stream, account, wire.ConvRecordStatePending); err != nil {
			if errors.Is(err, errRecordOnlyGone) {
				return false, nil
			}
			return false, err
		}
		hasArchive = true
	}
	if hasArchive && unreadable {
		sealStreamForDelete(stream)
		if err := (mysqlConvTx{ctx: ctx, tx: tx, stream: stream}).bumpStatePending(); err != nil {
			return false, err
		}
		if err := saveConvStream(ctx, tx, *stream); err != nil {
			return false, err
		}
	}
	return hasArchive, nil
}

func convHasArchiveTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var archived bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_archives
		WHERE session_id=? AND status='archived' AND state<>'purged')`, id).Scan(&archived)
	return archived, err
}

func keepMachineConvsTx(ctx context.Context, tx *sql.Tx, lineage []string) error {
	in, args := archiveIDPlaceholders(lineage)
	ids, err := readIDList(ctx, tx, `SELECT session_id FROM conv_streams WHERE machine_id IN (`+in+`)
		AND state IN ('live','backfilling','sealed','detached') ORDER BY session_id FOR UPDATE`, args...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=?)`, id).Scan(&present); err != nil {
			return err
		}
		if !present {
			continue
		}
		stream, err := lockConvStream(ctx, tx, id)
		if err != nil {
			return err
		}
		archived, err := convHasArchiveTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err = keepConvForDeleteTx(ctx, tx, &stream, archived, true); err != nil {
			return err
		}
	}
	return nil
}

func deleteSessionTx(ctx context.Context, tx *sql.Tx, id string, keep bool) error {
	stream, err := lockConvStream(ctx, tx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		archived, err := convHasArchiveTx(ctx, tx, id)
		if err != nil {
			return err
		}
		hasArchive, err := keepConvForDeleteTx(ctx, tx, &stream, archived, keep)
		if err != nil {
			return err
		}
		if !hasArchive {
			if err := deleteConvStreamTx(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	for _, table := range []string{"session_deliveries", "session_drafts", "session_notice_refs"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE session_id=?", id); err != nil {
			return err
		}
	}
	if err := deleteStagedTx(ctx, tx, id); err != nil {
		return err
	}
	if err := deleteSessionWaitsTx(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_events WHERE session_id=?`, id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=?`, id)
	return err
}

func convArchiveSessionRunning(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var running bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND ended_at IS NULL)`, id).Scan(&running)
	return running, err
}

func (r *mysqlSessionRepo) ArchiveSession(id string, at time.Time) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		tx, err := r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET archived_at=? WHERE id=? AND archived_at IS NULL`, at, id); err != nil {
			return err
		}
		if err := deleteStagedTx(ctx, tx, id); err != nil {
			return err
		}
		if err := deleteSessionWaitsTx(ctx, tx, id); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (r *mysqlSessionRepo) DeleteArchivedSessionIfUnreferenced(id string) (bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	deleted := false
	err := r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		tx, err := r.pg.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var candidate string
		err = tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE id=? AND archived_at IS NOT NULL FOR UPDATE`, id).Scan(&candidate)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Stream row before archive rows, the order archive publishing uses.
		var streamID string
		err = tx.QueryRowContext(ctx, `SELECT session_id FROM conv_streams WHERE session_id=? FOR UPDATE`, candidate).Scan(&streamID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var archiveID string
		err = tx.QueryRowContext(ctx, `SELECT id FROM session_archives WHERE session_id=? AND status<>'deleted' AND state<>'purged' LIMIT 1 FOR UPDATE`, candidate).Scan(&archiveID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := deleteSessionTx(ctx, tx, candidate, false); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		deleted = true
		return nil
	})
	return deleted, err
}

func (r *mysqlSessionRepo) InsertArchivedSessionIfAbsent(s Session) (bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	notice := encodeSessionNotice(s.LastNotice)
	if s.archivedBackfillNotice != nil {
		notice = *s.archivedBackfillNotice
	}
	inserted := false
	err := r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		result, err := r.pg.db.ExecContext(ctx, `
			INSERT INTO sessions (id, machine_id, archive_machine_id, agent, vendor, workspace, title,
				started_by, dispatch_goal, task_id, task_role, last_notice_json, running, phase,
				started_at, ended_at, code, archived_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0,'ended',?,?,?,?,?)
			ON DUPLICATE KEY UPDATE id=id`,
			s.ID, s.MachineID, s.ArchiveMachineID, s.Agent, s.Vendor, s.Workspace, s.Title,
			s.StartedBy, s.Goal, s.TaskID, s.TaskRole, notice,
			s.StartedAt, s.EndedAt, s.Code, s.ArchivedAt, s.UpdatedAt)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		inserted = count == 1
		return err
	})
	return inserted, err
}

// PruneEvents 删除「已结束（running=0）且 ended_at 早于 retentionDays 天」会话的事件流
// 只裁已 Done 会话的事件——在跑会话的 transcript 不动（避免删活跃历史）。
// 分批 DELETE ... LIMIT 避免共享 RDS 长事务锁；返回累计删除行数。retentionDays<=0 表示「不裁剪」。
//
// 注意：只删 session_events 不删 sessions 行——会话注册表（含标题 / 结束码）保留供只读展示与 owner
// 守门，仅清理体量大的事件流。子查询圈定的过期已结束会话集走 idx_sessions_ended（0007）。
func (r *mysqlSessionRepo) PruneEvents(retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	var total int64
	for {
		ctx, cancel := context.WithTimeout(r.pg.ctx, 30*time.Second)
		res, err := r.pg.db.ExecContext(ctx, `
			DELETE FROM session_events
			WHERE session_id IN (
				SELECT id FROM sessions
				WHERE running = 0 AND ended_at IS NOT NULL
				  AND ended_at < NOW(6) - INTERVAL ? DAY
			)
			AND type NOT IN ('session.runtime_options', 'session.switch_slot', 'session.dsh_asks')
			LIMIT ?`, retentionDays, pruneBatchLimit)
		cancel()
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < pruneBatchLimit {
			break
		}
	}
	return total, nil
}

func (r *mysqlSessionRepo) SaveEvent(e StoredEvent) (bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	payload, err := json.Marshal(e.Frame)
	if err != nil {
		return false, err
	}
	var deliveryID any
	if e.DeliveryID != "" {
		deliveryID = e.DeliveryID
	}
	generation := e.Generation
	if generation == "" {
		generation = sessionEventGeneration(e.Frame)
	}
	var generationValue any
	if generation != "" {
		generationValue = generation
	}
	res, err := r.pg.db.ExecContext(ctx, `
		INSERT IGNORE INTO session_events (session_id, seq, type, payload, delivery_id, generation, at)
		VALUES (?,?,?,?,?,?,?)
	`, e.SessionID, e.Seq, string(e.Type), payload, deliveryID, generationValue, e.At)
	if err != nil {
		return false, err
	}
	// RowsAffected==0 ⇒ INSERT IGNORE 命中已存在的 (session_id, seq) 主键（撞号被吞）：返回
	// saved=false 供调用方 warn（别静默丢造历史空洞）。
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *mysqlSessionRepo) LoadEventByGeneration(sessionID string, typ wire.Type, generation string) (StoredEvent, bool, error) {
	if sessionID == "" || generation == "" {
		return StoredEvent{}, false, nil
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	var event StoredEvent
	var eventType string
	var payload []byte
	var deliveryID sql.NullString
	err := r.pg.db.QueryRowContext(ctx, `SELECT session_id, seq, type, payload, delivery_id, generation, at
		FROM session_events WHERE session_id=? AND type=? AND generation=? ORDER BY seq DESC LIMIT 1`,
		sessionID, string(typ), generation).
		Scan(&event.SessionID, &event.Seq, &eventType, &payload, &deliveryID, &event.Generation, &event.At)
	if errors.Is(err, sql.ErrNoRows) {
		// 0042 expand 阶段不在 relay 启动时全表 UPDATE。旧行仅在罕见的
		// relay-restart/legacy 重投冷路按 session+type 前缀定向 JSON fallback，命中后
		// 单行 lazy backfill；新写始终直接填 generation。
		err = r.pg.db.QueryRowContext(ctx, `SELECT session_id, seq, type, payload, delivery_id, at
			FROM session_events
			WHERE session_id=? AND type=? AND generation IS NULL
			  AND JSON_UNQUOTE(JSON_EXTRACT(payload, '$.payload.generation'))=?
			ORDER BY seq DESC LIMIT 1`, sessionID, string(typ), generation).
			Scan(&event.SessionID, &event.Seq, &eventType, &payload, &deliveryID, &event.At)
		if errors.Is(err, sql.ErrNoRows) {
			return StoredEvent{}, false, nil
		}
		if err == nil {
			event.Generation = generation
			_, _ = r.pg.db.ExecContext(ctx, `UPDATE session_events SET generation=?
				WHERE session_id=? AND seq=? AND generation IS NULL`, generation, event.SessionID, event.Seq)
		}
	}
	if err != nil {
		return StoredEvent{}, false, err
	}
	event.DeliveryID = deliveryID.String
	event.Type = wire.Type(eventType)
	if err := json.Unmarshal(payload, &event.Frame); err != nil {
		return StoredEvent{}, false, err
	}
	return event, true, nil
}

func (r *mysqlSessionRepo) LoadEventByDelivery(sessionID, deliveryID string) (StoredEvent, bool, error) {
	if deliveryID == "" {
		return StoredEvent{}, false, nil
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	var event StoredEvent
	var typ string
	var payload []byte
	err := r.pg.db.QueryRowContext(ctx, `SELECT session_id, seq, type, payload, delivery_id, at
		FROM session_events WHERE session_id=? AND delivery_id=?`, sessionID, deliveryID).
		Scan(&event.SessionID, &event.Seq, &typ, &payload, &event.DeliveryID, &event.At)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredEvent{}, false, nil
	}
	if err != nil {
		return StoredEvent{}, false, err
	}
	event.Type = wire.Type(typ)
	if err := json.Unmarshal(payload, &event.Frame); err != nil {
		return StoredEvent{}, false, err
	}
	return event, true, nil
}

func (r *mysqlSessionRepo) LoadLifecycleEventAfter(sessionID string, afterSeq int64) (StoredEvent, bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	var event StoredEvent
	var typ string
	var payload []byte
	var deliveryID sql.NullString
	err := r.pg.db.QueryRowContext(ctx, `SELECT session_id,seq,type,payload,delivery_id,at
		FROM session_events WHERE session_id=? AND seq>? AND type IN (?,?,?)
		ORDER BY seq ASC LIMIT 1`, sessionID, afterSeq, string(wire.TypeSessionStarted),
		string(wire.TypeTurnStarted), string(wire.TypeSessionDone)).
		Scan(&event.SessionID, &event.Seq, &typ, &payload, &deliveryID, &event.At)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredEvent{}, false, nil
	}
	if err != nil {
		return StoredEvent{}, false, err
	}
	event.DeliveryID = deliveryID.String
	event.Type = wire.Type(typ)
	if err := json.Unmarshal(payload, &event.Frame); err != nil {
		return StoredEvent{}, false, err
	}
	return event, true, nil
}

func (r *mysqlSessionRepo) HasSessionDoneInCurrentLifecycle(sessionID string) (bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	var exists bool
	err := r.pg.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events d
		WHERE d.session_id=? AND d.type=? AND d.seq > COALESCE((
			SELECT MAX(s.seq) FROM session_events s WHERE s.session_id=? AND s.type=?
		),0)
	)`, sessionID, string(wire.TypeSessionDone), sessionID, string(wire.TypeSessionStarted)).Scan(&exists)
	return exists, err
}

// MaxSeq 返回 session_events 里已落事件的最大 seq（空表返回 0）。 seq 水位恢复用。
func (r *mysqlSessionRepo) MaxSeq() (int64, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	var max int64
	// COALESCE 让空表返回 0 而非 NULL（Scan 到 int64 不报错）。
	if err := r.pg.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM session_events`).Scan(&max); err != nil {
		return 0, err
	}
	return max, nil
}

func (r *mysqlSessionRepo) LoadEvents(sessionID string, sinceSeq int64, limit int) ([]StoredEvent, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	q := `SELECT session_id, seq, type, payload, delivery_id, at FROM session_events
		WHERE session_id=? AND seq>? AND type NOT IN ('session.switch_slot', 'session.dsh_asks') ORDER BY seq ASC`
	args := []any{sessionID, sinceSeq}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := r.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var typ string
		var payload []byte
		var deliveryID sql.NullString
		if err := rows.Scan(&e.SessionID, &e.Seq, &typ, &payload, &deliveryID, &e.At); err != nil {
			return nil, err
		}
		e.DeliveryID = deliveryID.String
		e.Type = wire.Type(typ)
		if err := json.Unmarshal(payload, &e.Frame); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *mysqlSessionRepo) LoadEventsBefore(sessionID string, beforeSeq int64, limit int) ([]StoredEvent, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	if limit <= 0 {
		return nil, nil
	}
	q := `SELECT session_id, seq, type, payload, delivery_id, at FROM session_events WHERE session_id=? AND type NOT IN ('session.switch_slot', 'session.dsh_asks')`
	args := []any{sessionID}
	if beforeSeq > 0 {
		q += ` AND seq<?`
		args = append(args, beforeSeq)
	}
	q += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.pg.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredEvent
	for rows.Next() {
		var e StoredEvent
		var typ string
		var payload []byte
		var deliveryID sql.NullString
		if err := rows.Scan(&e.SessionID, &e.Seq, &typ, &payload, &deliveryID, &e.At); err != nil {
			return nil, err
		}
		e.DeliveryID = deliveryID.String
		e.Type = wire.Type(typ)
		if err := json.Unmarshal(payload, &e.Frame); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *mysqlSessionRepo) LoadStateEvents(sessionID string, limit, maxBytes int) ([]StoredEvent, bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	if limit <= 0 || maxBytes <= 0 {
		return nil, false, nil
	}
	rows, err := r.pg.db.QueryContext(ctx, `SELECT session_id, seq, type, payload, delivery_id, at
		FROM session_events
		WHERE session_id=? AND type IN (?,?,?)
		ORDER BY seq ASC LIMIT ?`, sessionID, wire.TypeTodoUpdate,
		wire.TypeSessionFileEvent, wire.TypeTurnDone, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]StoredEvent, 0, limit)
	totalBytes := 0
	for rows.Next() {
		var event StoredEvent
		var typ string
		var payload []byte
		var deliveryID sql.NullString
		if err := rows.Scan(&event.SessionID, &event.Seq, &typ, &payload, &deliveryID, &event.At); err != nil {
			return nil, false, err
		}
		event.DeliveryID = deliveryID.String
		if len(out) >= limit || len(payload) > maxBytes-totalBytes {
			return nil, false, nil
		}
		event.Type = wire.Type(typ)
		if err := json.Unmarshal(payload, &event.Frame); err != nil {
			return nil, false, err
		}
		out = append(out, event)
		totalBytes += len(payload)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

const archivedSessionSelect = `SELECT id, machine_id, archive_machine_id, agent, vendor, workspace, title, title_source,
	started_by, dispatch_goal, task_id, task_role, task_lane, last_notice_json, started_at, updated_at, ended_at, code, archived_at
	FROM sessions WHERE archived_at IS NOT NULL`

func scanArchivedSession(row interface{ Scan(...any) error }) (Session, error) {
	s := Session{Phase: wire.PhaseEnded}
	var notice sql.NullString
	err := row.Scan(&s.ID, &s.MachineID, &s.ArchiveMachineID, &s.Agent, &s.Vendor, &s.Workspace, &s.Title, &s.TitleSource,
		&s.StartedBy, &s.Goal, &s.TaskID, &s.TaskRole, &s.TaskLane, &notice, &s.StartedAt, &s.UpdatedAt, &s.EndedAt, &s.Code, &s.ArchivedAt)
	s.LastNotice = decodeSessionNotice(notice.String)
	return s, err
}

func (r *mysqlSessionRepo) LoadArchivedSession(id string) (Session, bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	s, err := scanArchivedSession(r.pg.db.QueryRowContext(ctx, archivedSessionSelect+` AND id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, false, nil
	}
	return s, err == nil, err
}

func (r *mysqlSessionRepo) ListArchivedSessionsByTask(taskID, after string, limit int) ([]Session, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, archivedSessionSelect+` AND task_id=? AND id>? ORDER BY id LIMIT ?`, taskID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		s, err := scanArchivedSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *mysqlSessionRepo) ListArchivedSessionIDsByTask(taskID string) ([]string, error) {
	return r.listArchivedSessionIDs(`SELECT id FROM sessions WHERE task_id=? AND archived_at IS NOT NULL`, taskID)
}

func (r *mysqlSessionRepo) ListArchivedSessionIDsByMachine(machineID string) ([]string, error) {
	return r.listArchivedSessionIDs(`SELECT id FROM sessions WHERE machine_id=? AND archived_at IS NOT NULL`, machineID)
}

func (r *mysqlSessionRepo) listArchivedSessionIDs(query, key string) ([]string, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, query, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *mysqlSessionRepo) LoadSessions() ([]Session, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT id, machine_id, archive_machine_id, agent, vendor, workspace, title, title_source, started_by,
		       action_project_id, action_work_order_id, action_role, action_attempt,
		       purpose, started_via, tui, kind, running, phase, started_at, updated_at, ended_at, code,
		       term_snapshot, term_snapshot_seq,
		       dispatched_by_session, dispatched_by_credential, dispatch_ref, dispatch_goal,
		       task_id, task_role, task_lane, last_notice_json,
		       transport, pending_resume_request_id, pending_resume_at,
		       phase_run_id, phase_legacy, phase_generation, phase_failure_json, phase_wait_started_at, phase_wait_notified_at,
		       agent_locale, auto_upgrade_resume_json, server_id, target_json, operator_session_id,
		       (SELECT payload FROM session_events options
		        WHERE options.session_id=sessions.id AND options.type='session.runtime_options'
		        ORDER BY options.seq DESC LIMIT 1),
		       (SELECT payload FROM session_events slot
		        WHERE slot.session_id=sessions.id AND slot.type='session.switch_slot'
		        ORDER BY slot.seq DESC LIMIT 1)
		FROM sessions WHERE archived_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var s Session
		var snap sql.NullString // term_snapshot 可空
		var notice sql.NullString
		var runtimeOptions, switchSlot []byte
		var transport string
		var pendingAt sql.NullTime
		var phaseFailure, autoUpgradeResumeJSON, targetJSON []byte
		var serverID, operator sql.NullString
		if err := rows.Scan(&s.ID, &s.MachineID, &s.ArchiveMachineID, &s.Agent, &s.Vendor, &s.Workspace, &s.Title, &s.TitleSource, &s.StartedBy,
			&s.ActionProjectID, &s.ActionWorkOrderID, &s.ActionRole, &s.ActionAttempt,
			&s.Purpose, &s.StartedVia, &s.TUI, &s.Kind, &s.Running, &s.Phase, &s.StartedAt, &s.UpdatedAt, &s.EndedAt, &s.Code,
			&snap, &s.TermSnapshotSeq,
			&s.DispatchedBySession, &s.DispatchedByCredential, &s.DispatchRef, &s.Goal,
			&s.TaskID, &s.TaskRole, &s.TaskLane, &notice, &transport, &s.PendingResumeRequestID, &pendingAt,
			&s.RunID, &s.PhaseLegacy, &s.PhaseGeneration, &phaseFailure, &s.PhaseWaitStartedAt, &s.PhaseWaitNotifiedAt,
			&s.AgentLocale, &autoUpgradeResumeJSON, &serverID, &targetJSON, &operator,
			&runtimeOptions, &switchSlot); err != nil {
			return nil, err
		}
		s.ServerID, s.Operator = serverID.String, operator.String
		if len(targetJSON) > 0 {
			var target *persistedTerminalTarget
			if err := json.Unmarshal(targetJSON, &target); err != nil {
				return nil, fmt.Errorf("invalid terminal target: %w", err)
			}
			if target != nil {
				s.Target = &target.TerminalTarget
				s.terminalFacts = target.terminalSessionFacts
			}
		}
		if len(phaseFailure) > 0 {
			var failure wire.TurnFailure
			if err := json.Unmarshal(phaseFailure, &failure); err != nil {
				return nil, fmt.Errorf("invalid session failure: %w", err)
			}
			s.PhaseFailure = safePhaseFailure(&failure)
		}
		if len(autoUpgradeResumeJSON) > 0 && string(autoUpgradeResumeJSON) != "null" {
			var attempt autoUpgradeResume
			if err := json.Unmarshal(autoUpgradeResumeJSON, &attempt); err != nil {
				return nil, fmt.Errorf("invalid auto upgrade resume: %w", err)
			}
			s.AutoUpgradeResume = &attempt
		}
		normalizeSessionPhase(&s)
		s.Transport = wire.SessionTransport(transport)
		if pendingAt.Valid {
			s.PendingResumeAt = pendingAt.Time
		}
		s.TermSnapshot = snap.String
		s.LastNotice = decodeSessionNotice(notice.String)
		s.RuntimeOptions = decodeRuntimeOptionsSnapshot(runtimeOptions, s.ID, s.Agent)
		s.SwitchSlot = decodeSwitchSlot(switchSlot, s.ID)
		s = applySessionModelView(s)
		out = append(out, s)
	}
	return out, rows.Err()
}

// addColumnStatement 匹配「ALTER TABLE <表> ADD COLUMN <列> …」这一种形状，
// 只覆盖本仓迁移自己写出来的写法，不做通用 SQL 解析。
var addColumnStatement = regexp.MustCompile(
	`(?is)^\s*ALTER\s+TABLE\s+` + "`?([A-Za-z0-9_]+)`?" + `\s+(.+)$`)

var addColumnClause = regexp.MustCompile(
	`(?is)\bADD\s+COLUMN\s+` + "`?([A-Za-z0-9_]+)`?")

// migrateAddingColumns 应用一版「建表 + 加列」混排的迁移，并且**加列之前先看一眼**。
//
// 🔴 DDL 在 MySQL 里自动提交，一版迁移里的每一句都是独立生效的。进程可能死在两句之间：
// 表建好了、列加了一半，账本还没写。重启后重跑这一版——CREATE TABLE 带 IF NOT EXISTS 无碍，
// ADD COLUMN 却会撞「列已存在」直接报错，于是 relay 从此起不来，而且每次重启都一样。
// 那不是一次升级失败，是一次**无法自愈**的停服。
//
// 已记账（recorded）时反向核对：账本说做过、列却不在，说明有人改过 schema——
// 这种情况 fail closed，不在未知形状上继续跑。
func (p *MySQLStore) migrateAddingColumns(
	ctx context.Context,
	migration, body string,
	recorded bool,
) error {
	ctx = dbpolicy.WithHistoricalMigration(ctx, migration)
	for _, stmt := range splitSQLStatements(body) {
		table, columns, isAddColumn := parseAddColumnStatement(stmt)
		if !isAddColumn {
			// CREATE INDEX 与 ADD COLUMN 同病：DDL 自动提交，进程可能死在建索引之后、
			// 记账之前，重跑就撞「索引已存在」，relay 从此起不来。MySQL 没有
			// CREATE INDEX IF NOT EXISTS，因此照 ADD COLUMN 那样先看一眼。
			if indexTable, indexName, indexColumns, isCreateIndex := parseCreateIndexStatement(stmt); isCreateIndex {
				present, _, _, err := p.inspectIndex(ctx, indexTable, indexName, indexColumns, false)
				if err != nil {
					return fmt.Errorf(
						"inspect migration %s index %s.%s: %w", migration, indexTable, indexName, err)
				}
				if recorded {
					if !present {
						return fmt.Errorf(
							"migration %s physical schema mismatch at %s: missing index %s",
							migration, indexTable, indexName)
					}
					continue
				}
				if present {
					// 上一次已经建好了，只是没来得及记账。跳过这一句，让账本补上即可。
					continue
				}
			} else if recorded {
				continue
			}
			if _, err := p.ddlExec(ctx, stmt); err != nil {
				return fmt.Errorf("exec migration %s: %w", migration, err)
			}
			continue
		}
		missing := make([]string, 0, len(columns))
		for _, column := range columns {
			present, _, err := p.inspectColumn(ctx, table, column)
			if err != nil {
				return fmt.Errorf("inspect migration %s %s.%s: %w", migration, table, column, err)
			}
			if !present {
				missing = append(missing, column)
			}
		}
		if recorded {
			if len(missing) > 0 {
				return fmt.Errorf(
					"migration %s physical schema mismatch at %s: missing %s",
					migration, table, strings.Join(missing, ", "),
				)
			}
			continue
		}
		if len(missing) == 0 {
			// 上一次已经加完了，只是没来得及记账。跳过这一句，让账本补上即可。
			continue
		}
		if len(missing) != len(columns) {
			// 加了一半：逐列补齐，不整句重跑（整句会撞已存在的那几列）。
			for _, column := range missing {
				clause, ok := addColumnClauseFor(stmt, column)
				if !ok {
					return fmt.Errorf(
						"migration %s cannot resume partial add-column at %s.%s",
						migration, table, column,
					)
				}
				if _, err := p.ddlExec(ctx,
					"ALTER TABLE `"+table+"` "+clause,
				); err != nil {
					return fmt.Errorf("exec migration %s %s.%s: %w", migration, table, column, err)
				}
			}
			continue
		}
		if _, err := p.ddlExec(ctx, stmt); err != nil {
			return fmt.Errorf("exec migration %s: %w", migration, err)
		}
	}
	if recorded {
		return nil
	}
	if _, err := p.db.ExecContext(ctx,
		`INSERT INTO schema_migrations(version) VALUES(?)`, migration,
	); err != nil {
		return fmt.Errorf("record migration %s: %w", migration, err)
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", migration))
	return nil
}

// createIndexStatement 匹配 `CREATE INDEX <name> ON <table> (col, col…)`。
// 只认最普通的那一种：迁移里不写函数索引、不写前缀长度，出现了就说明这条语句
// 需要人来看一眼，而不是让正则猜。
var createIndexStatement = regexp.MustCompile(
	`(?is)^\s*CREATE\s+INDEX\s+` + "`?([A-Za-z0-9_]+)`?" + `\s+ON\s+` + "`?([A-Za-z0-9_]+)`?" + `\s*\(([^)]*)\)`)

func parseCreateIndexStatement(stmt string) (table, index string, columns []string, ok bool) {
	match := createIndexStatement.FindStringSubmatch(stmt)
	if match == nil {
		return "", "", nil, false
	}
	for _, raw := range strings.Split(match[3], ",") {
		column := strings.Trim(strings.TrimSpace(raw), "`")
		if column == "" || strings.ContainsAny(column, "( )") {
			return "", "", nil, false
		}
		columns = append(columns, column)
	}
	if len(columns) == 0 {
		return "", "", nil, false
	}
	return match[2], match[1], columns, true
}

func parseAddColumnStatement(stmt string) (table string, columns []string, ok bool) {
	match := addColumnStatement.FindStringSubmatch(stmt)
	if match == nil {
		return "", nil, false
	}
	clauses := addColumnClause.FindAllStringSubmatch(match[2], -1)
	if len(clauses) == 0 {
		return "", nil, false
	}
	for _, clause := range clauses {
		columns = append(columns, clause[1])
	}
	return match[1], columns, true
}

// addColumnClauseFor 从整句里切出某一列自己那一段 ADD COLUMN 子句。
func addColumnClauseFor(stmt, column string) (string, bool) {
	locations := addColumnClause.FindAllStringSubmatchIndex(stmt, -1)
	for i, location := range locations {
		if stmt[location[2]:location[3]] != column {
			continue
		}
		end := len(stmt)
		if i+1 < len(locations) {
			end = locations[i+1][0]
		}
		clause := strings.TrimSpace(stmt[location[0]:end])
		clause = strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(clause, ";")), ",")
		return clause, clause != ""
	}
	return "", false
}

var relayDBInstrumentEnabled = func() bool { return os.Getenv("KITE_RELAY_DB_INSTRUMENT") != "off" }
var relayDBPolicyMode = func() dbpolicy.Mode { return loadInfConfig().DBPolicy }

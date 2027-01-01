// Package relay 是云鸢公网中继：机群注册、命令路由、会话 / 审批状态、web API、
// daemon 出站 WSS 接入端点（[architecture ]）。
//
// 这里直接用 zap 构造进程日志器。
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

type Composition struct {
	Name    string
	Plugins func() []ext.RelayPlugin
	Offline bool
}

type Options struct {
	Compositions              []Composition
	DefaultEdition            string
	Version                   string
	DaemonReleasePublicKeyPEM []byte
}

func Run(opts Options) {
	if err := ApplyOptions(opts); err != nil {
		panic(err)
	}
	if opts.Version != "" {
		buildVersion = opts.Version
	}
	for _, cmd := range startupCommands() {
		if cmd.Match() {
			cmd.Run()
			return
		}
	}
	jobMode, jobToken, isLightJob, jobErr := lightActionMode(os.Args[1:])
	if jobErr != nil {
		panic(jobErr)
	}
	args := os.Args[1:]
	if isLightJob {
		args = nil
	}
	runMode, err := parseRelayRunMode(args)
	if err != nil {
		panic("kite-relay: 参数无效: " + err.Error())
	}
	if err := releasePreflightGate(runMode); err != nil {
		panic("kite-relay: " + err.Error())
	}
	cfg, plugins, err := Configure("", nil)
	if err != nil {
		panic("kite-relay: 加载配置失败: " + err.Error())
	}

	//  异常上报：先于 logger 构造（Core 需引用它），用未包裹的 baseLog 作其内部日志
	// （内部失败日志走 Debug，杜绝「上报 error → 触发上报」反馈环）；再把 error/fatal fan-out Core 经 Tee 包进 log。
	baseLog := newLogger(cfg)
	log := baseLog
	var onStartupPanic func(any)
	for _, plugin := range plugins {
		if p, ok := plugin.(ext.StartupLoggerProvider); ok {
			log, onStartupPanic = p.StartupLogger(cfg.ReporterConfig(), baseLog)
		}
	}
	defer func() { _ = log.Sync() }()
	for _, name := range []string{"KITE_RELAY_DELEGATE_APPS", "KITE_RELAY_DELEGATE_SHELL_GRANTS", "KITE_RELAY_DELEGATE_RESULT_MAX_BYTES"} {
		if _, configured := os.LookupEnv(name); configured {
			log.Warn("relay: retired delegate environment settings are ignored")
			break
		}
	}
	// 临时目录自检：scratch 镜像曾经没有 /tmp，结构化结果校验因此整条断掉，
	// 而日志里只有每份结果一行 warn。部署形态的问题要在启动那一刻就喊出来。
	if err := probeTempDir(); err != nil {
		log.Error("kite-relay: 临时目录不可写；结构化结果校验将改走内存兜底（上限 16 MiB）。给镜像 /tmp 或把 TMPDIR 指到可写目录",
			zap.String("tmpdir", os.TempDir()), zap.Error(err))
	}
	// 顶层 panic 兜底上报（excReporter 构造后的 panic；更早的 LoadConfig panic 不覆盖）：上报 + 同步落尽后重新抛出，保持原崩溃行为。
	defer func() {
		if rec := recover(); rec != nil {
			if onStartupPanic != nil {
				onStartupPanic(rec)
			}
			panic(rec)
		}
	}()

	if cfg.IsProd() {
		gin.SetMode(gin.ReleaseMode)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	maintenancePool := DBPool{
		MaxOpenConns:    cfg.DBMaxOpenConns,
		MaxIdleConns:    cfg.DBMaxIdleConns,
		ConnMaxLifetime: cfg.DBConnMaxLifetime,
		ConnMaxIdleTime: cfg.DBConnMaxIdleTime,
	}
	if isLightJob {
		pg, err := OpenMySQLRawWithPool(ctx, cfg.DBDSN, log, maintenancePool)
		if err != nil {
			log.Fatal("light action job database", zap.Error(err))
		}
		defer pg.Close()
		audit := NewMysqlAudit(pg)
		audit.auditHMACKey, err = decodeOptionalKey(cfg.AuditHMACKey, "KITE_RELAY_AUDIT_HMAC_KEY")
		if err != nil {
			log.Fatal("light action audit configuration", zap.Error(err))
		}
		job := lightActionJob{db: pg.db, audit: audit.LogConfirmed}
		result, err := runLightActionMode(ctx, &job, jobMode, jobToken)
		if result != nil {
			if writeErr := json.NewEncoder(os.Stdout).Encode(result); writeErr != nil {
				log.Fatal("light action job output", zap.Error(writeErr))
			}
		}
		if err != nil {
			log.Fatal("light action job failed", zap.Error(err))
		}
		return
	}
	if runMode == relayRunModeMigrateOnly {
		production := cfg.IsProd() && !relayCaps(plugins).PlainMigrateOnly
		if err := runMigrateOnly(ctx, production, cfg.DBDSN, maintenancePool, log); err != nil {
			log.Fatal("kite-relay: migrate-only 失败", zap.Error(err))
		}
		log.Info("kite-relay: migrate-only 完成；未构造 App，未启动 HTTP 或后台 worker")
		return
	}

	r, err := New(ctx, cfg, AssembleOptions{Log: log, Stop: stop, Plugins: plugins})
	if err != nil {
		exitOnStartupError(ctx, log, err)
		return
	}
	defer func() { _ = r.Close() }()

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           r.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// Shutdown 不会打断正在推送的长连接：先让委托事件推送流各自发完 end 帧退出。
	r.registerOnShutdown(srv)

	go func() {
		log.Info("kite-relay 启动", zap.String("addr", cfg.Addr), zap.Bool("prod", r.Host().Runtime().Env().Prod))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal("kite-relay: 监听失败", zap.Error(err))
		}
	}()

	<-ctx.Done()
	log.Info("kite-relay 收到关停信号，优雅退出中")
	r.checkpointBeforeShutdown()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("kite-relay: 关停超时", zap.Error(err))
	}
	r.flushAfterShutdown()
	if err := r.Close(); err != nil {
		// A non-zero exit tells the deployment to stop and check before it goes on.
		log.Error("kite-relay: 关停未完成", zap.Error(err))
		_ = log.Sync()
		os.Exit(1)
	}
}

// exitOnStartupError 处理 New 的错误：正常停止时返回，其余失败结束进程。
func exitOnStartupError(ctx context.Context, log *zap.Logger, err error) {
	// 写入租约拿不到时 New 已记日志并关掉连接，直接返回。
	if errors.Is(err, errWriterLeaseUnavailable) {
		return
	}
	// 启动途中被要求停止，探测随 ctx 取消而出错：按正常停止退出。
	if ctx.Err() != nil {
		log.Info("kite-relay: 启动途中收到停止信号", zap.Error(err))
		return
	}
	// 其余启动失败 New 不记日志，在这里写明原因并以失败码退出。
	log.Fatal("kite-relay: 启动失败", zap.Error(err))
}

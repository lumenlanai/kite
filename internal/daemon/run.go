// Package daemon implements the Kite per-machine agent.
package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	// 内嵌 IANA 时区库：额度面板给的是「某时区的墙上时间」（如 Resets 10pm (America/Los_Angeles)），
	// daemon 要按该时区换算成 UTC 上报，浏览器再按本地时区渲染。系统未装 tzdata 的机器（典型：Windows、
	// 精简容器）没有内嵌就查不到时区、重置时间只能整体缺省，故把库烤进二进制保证各平台一致。
	_ "time/tzdata"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/deployprofile"
)

// Composition selects the plugins included in one edition.
type Composition struct {
	Name              string
	Plugins           func(daemonext.DaemonHost) []daemonext.DaemonPlugin
	Enrollment        daemonext.AccountEnrollment
	UnsupportedAppMCP func(agenttext.Locale, agenttext.P) string
	// OwnerFromRelay is for editions where the relay itself is the identity authority.
	// It resolves the owner from the relay and keeps it in memory. The default uses account credentials.
	OwnerFromRelay bool
}

// Options configure the daemon process.
type Options struct {
	Compositions      []Composition
	DefaultEdition    string
	Version, BuildRef string
	Profile           deployprofile.Profile
}

var buildOptions = Options{Version: "dev"}
var runStarted atomic.Bool

// Run starts the daemon or dispatches one of its short commands.
func Run(opts Options) {
	if !runStarted.CompareAndSwap(false, true) {
		panic("daemon: Run called twice")
	}
	if err := ApplyOptions(opts); err != nil {
		panic(err)
	}
	buildOptions = Options{Version: opts.Version, BuildRef: opts.BuildRef}
	// 子命令分发（service 安装 / 卸载、logout、version）。
	if len(os.Args) > 1 {
		if code, handled := runSubcommand(os.Args[1:]); handled {
			os.Exit(code)
		}
	}

	log := newLogger()
	zap.ReplaceGlobals(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := runDaemon(ctx, log, ensureCredentialsWithRetry)
	stop()
	_ = log.Sync()
	os.Exit(code)
}

// runDaemon exposes the credential boundary for deterministic startup tests.
func runDaemon(ctx context.Context, log *zap.Logger, credential func(context.Context, *Config, *zap.Logger) error) int {
	// 起任何子进程之前就把接入令牌从进程环境里取走（下面的启动探测会起登录 shell），之后也不写回。
	token, tokenInEnv := os.LookupEnv("KITE_DAEMON_TOKEN")
	_ = os.Unsetenv("KITE_DAEMON_TOKEN")

	releaseLock, gotLock := waitInstanceLock(ctx, log)
	if !gotLock {
		return 1
	}
	defer releaseLock()

	cfg, err := loadConfig(false)
	if err != nil {
		panic("kite-daemon: 加载配置失败: " + err.Error())
	}
	if cfg.LegacyAgentsMigrated {
		if cfg.LegacyAgentsRewriteErr != "" {
			log.Warn("旧配置迁移失败", zap.String("err", cfg.LegacyAgentsRewriteErr))
		} else {
			log.Info("已迁移旧配置")
		}
	}

	// Before credentials are loaded the relay-assigned machine ID may not exist.
	// Serialize all identities for a relay until exit, including first enrollment.
	releaseIDLock, gotIDLock := waitIdentityLock(ctx, log, "relay-wide", cfg.RelayURL)
	if !gotIDLock {
		return 1
	}
	defer releaseIDLock()

	// Cleanup happens once during real daemon startup, never from a session/test constructor.
	if removed, cleanupErr := cleanupOrphanCodexProfiles(ctx, codexHomeDir(userHome())); cleanupErr != nil {
		log.Warn("部分孤立只读配置无法确认归属，已保留", zap.Int("removed", removed), zap.Error(cleanupErr))
	} else if removed > 0 {
		log.Info("已回收孤立只读配置", zap.Int("removed", removed))
	}

	// 系统代理 opt-in：KITE_DAEMON_USE_SYSTEM_PROXY=1 时把探测到的系统代理应用到 daemon
	// 自身进程环境，使 account 设备授权 / enroll / 自更新 + relay 长连统一走同一代理（须在 ensureCredentials
	// 之前——账号设备授权就要走代理）。默认 off；用户已显式设任何 *_PROXY 时不覆盖（尊重显式配置）。
	// 只设代理出口、绝不注入 API key、不覆盖 HOME（订阅计费红线）。
	if envBool("KITE_DAEMON_USE_SYSTEM_PROXY", false) {
		if applied, server := applySystemProxyToProcess(detectSystemProxy()); applied {
			log.Info("已应用系统代理到 daemon 进程环境（KITE_DAEMON_USE_SYSTEM_PROXY）", zap.String("proxy", server))
		} else {
			log.Info("KITE_DAEMON_USE_SYSTEM_PROXY 已开，但未探测到系统代理或已显式设 *_PROXY（不覆盖）")
		}
	}

	// 进程 PATH 增补：服务态（launchd/systemd）最小 PATH 下探测/起进程双双失明
	// （macOS 真机「所有 CLI 显示未安装」）。须在能力探测（NewRelayLink）前调。
	applyPATHFix(ctx, log)

	// 进程 env 白名单增补：darwin launchd 无登录 profile，DEVELOPER_DIR/SDKROOT/
	// SSH_AUTH_SOCK 拿不到 → 会话/委派内 simctl·xcodebuild·git over SSH 失明。只补缺失、不覆盖。
	applyEnvFix(ctx, log)

	// 解析 per-machine token：keyring 优先 → env 兜底 → 设备授权自取。
	// 取凭证失败（如设备码过期）**不再 log.Fatal 退出**——那会被 systemd Restart=always
	// 拉回、每 10min 重弹新码、崩溃循环（且每次重新设备授权都可能叠一台僵尸）。改为退避重试、进程常驻，
	// 仅「本机被永久移除」或「收到停止信号（ctx 取消）」才退出。
	loadEnvFileFiltered(daemonConfPath(), true)
	if !tokenInEnv { // 文件里的令牌在两把启动锁之后才读，只进 cfg
		for key, value := range daemonEnvFile(daemonConfPath()) {
			if key == "KITE_DAEMON_TOKEN" {
				token = value
				break
			}
		}
	}
	if strings.TrimSpace(token) != "" {
		cfg.Token = token
	}
	if err := credential(ctx, cfg, log); err != nil {
		if errors.Is(err, errIdentityRetired) {
			log.Warn(errIdentityRetired.Error())
			<-ctx.Done()
			return 0
		}
		if errors.Is(err, errMachineRemovedLocal) {
			writeEnrollmentHint(log, "enroll.removed_hint")
			return 0
		}
		// 只剩 ctx 取消（SIGINT/SIGTERM）会走到这——干净退出。
		log.Info("取接入凭证中止（收到停止信号）", zap.Error(err))
		return 0
	}

	releaseLegacy, gotLegacy := waitLegacyIdentityLock(ctx, log, cfg.MachineID, cfg.RelayURL)
	if !gotLegacy {
		return 1
	}
	defer releaseLegacy()

	log.Info("kite-daemon 启动",
		zap.String("machine", cfg.MachineID),
		zap.String("relay", cfg.RelayURL),
		zap.Strings("agents", cfg.Agents),
	)

	if base, _ := configuredDaemonReleaseBase(daemonUpdateChannel()); base == "" {
		if v := strings.TrimSpace(buildOptions.Version); v == "" || v == "dev" {
			log.Warn("本程序不带更新签名公钥（多为从源码自行编译）：不会自动更新，relay 不会向本机下发升级。要自动更新，请在网页上生成接入命令，用官方程序安装。")
		} else {
			log.Warn("本程序不会自动更新（没有可用的更新通道），relay 不会向本机下发升级。要升级请在网页上重新生成接入命令并在这台电脑上执行。", zap.String("version", v))
		}
	}

	cfg.warnLegacyTUIMode(log)

	link := NewRelayLink(ctx, cfg, log)
	// 持久 TUI 重挂由首个被接纳的 hello.ack 异步触发：它要等 relay 落库
	// session.started ACK，不能在 link.Run 建立 WS 读写泵之前启动。
	// 但不可恢复记录的纯分类必须在首个 hello 前完成，让 EndedSessions 立即收口。
	link.PrepareRestoreSessions()
	// 据持久化 marker 重新武装升级避让计时（systemd 可能在避让途中重启）：陈旧 marker
	// 清掉重计时，否则设 pending，reconnect 下发 / 轮询据 marker 首次避让时刻判 cap（计时延续、重启不重置）。
	link.ArmDeferredUpgradeFromMarker()
	link.Run(ctx) // 阻塞直到 ctx 取消或身份停用
	if identityRetired() && ctx.Err() == nil {
		<-ctx.Done()
	}

	log.Info("kite-daemon 退出")
	return 0
}

// ensureCredentials 把 cfg.Token / cfg.MachineID 填好：
//   - keyring 有 token → 直接用（重启复用）。
//   - 否则 env 有 KITE_DAEMON_TOKEN → 用 env（兼容 bootstrap / 手工 token），并落 keyring。
//   - 都没有 → 跑设备授权 + relay 入册自取 token，落 keyring。
func ensureCredentials(ctx context.Context, cfg *Config, log *zap.Logger) error {
	if identityRetired() && !resetPending() {
		return errIdentityRetired
	}
	store := newKeyringStore(cfg)
	tokenFromConfig := cfg.Token != ""
	hasCode := enrollmentCodePresent()
	// Container startup always replaces the previous run's token.
	codeFirst := cfg.ContainerMode && hasCode
	token, id, err := localIdentity(cfg, store, codeFirst)
	removed := removedIdentity(id)
	if removed && !hasCode {
		return errMachineRemovedLocal
	}
	if err != nil && !removed {
		return err
	}
	if cfg.Fingerprint == "" {
		cfg.Fingerprint = stableMachineFingerprint()
	}

	verifyUnavailable := false
	if hasCode {
		replace := removed
		if !replace && token != "" {
			accepted, verifyErr := relayAcceptsIdentity(ctx, cfg, token, id)
			switch {
			case verifyErr != nil:
				// Inconclusive answer (network, 5xx, timeout): keep the existing
				// credential and the new code instead of trading one for the other.
				verifyUnavailable = true
				log.Warn(agenttext.T(agenttext.ZH, "enroll.verify_unavailable", nil))
			case !accepted:
				replace = true
			}
		}
		if replace {
			// An explicit code can recover a removed identity or replace a rejected token.
			// Preserve the machine ID in memory so the relay can reuse the existing record.
			if err := clearCredentialsForEnrollment(store); err != nil {
				return err
			}
			if err := clearRemovedMarker(); err != nil {
				return err
			}
			token, tokenFromConfig = "", false
		}
	}
	cfg.Token, cfg.MachineID = token, id
	if token != "" {
		if hasCode && !verifyUnavailable {
			cleanupEnrollmentCode(log)
		}
		clearEnrollCodeRejected()
		clearEnrollQuota()
		if cfg.MachineID == "" {
			cfg.MachineID = cfg.Hostname
		}
		// A legacy candidate can be promoted only after relay hello.ack.
		if tokenFromConfig {
			_ = store.SaveToken(token)
		}
		return nil
	}
	if !hasCode && enrollCodeRejected() {
		return errEnrollCodeRejected
	}

	// 3. 设备授权自取。
	token, machineID, refresh, err := RunDeviceEnrollment(ctx, cfg, log)
	if err != nil {
		return err
	}
	// 设备授权成功 = 合法（重新）接入：清掉可能残留的移除标记（双保险，正常路径上方已拦）。
	_ = clearRemovedMarker()
	cfg.Token = token
	if machineID != "" {
		cfg.MachineID = machineID
	}
	if cfg.MachineID == "" {
		cfg.MachineID = cfg.Hostname
	}
	if resetPending() {
		if err := store.SaveToken(token); err != nil {
			return err
		}
		if err := store.SaveMachineID(cfg.MachineID); err != nil {
			return err
		}
		if err := os.Remove(resetPendingPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// 落 keyring（无 keyring 自动回退凭证文件）：重启不再重新授权。
	if e := store.SaveToken(token); e != nil {
		log.Warn("token 持久化失败（重启需重新授权）：keyring 不可用且文件回退失败/被禁用", zap.Error(e))
	} else if credStorageDegraded() {
		log.Warn("keyring 不可用（headless 常态），凭证已回退文件存储（0600）；装 gnome-keyring/Secret Service 可恢复 keyring 存储",
			zap.String("path", credFilePath()))
	}
	if cfg.MachineID != "" {
		_ = store.SaveMachineID(cfg.MachineID)
	}
	// 持久化 refresh token：后续 per-machine token 被 relay 判废时可静默续期、
	// 免再弹交互式设备授权。失败不致命（下次 401 仍可回落交互授权），但**必须可观测**。
	if refresh != "" {
		if e := store.SaveRefreshToken(refresh); e != nil {
			log.Warn("refresh token 持久化失败 → 静默续期材料未落盘，下次 401 仍需人工授权", zap.Error(e))
		}
	} else {
		// [2026-07-17 事故第二根因] 同 relaylink.go applyNewAuth：拿不到 refresh = 静默续期形同虚设，
		// 记录缺少续期材料的情况，以便查出为什么设备仍需交互授权。
		log.Warn("首次接入未取得 refresh token → 静默续期不可用：日后 relay 判 401 时，先执行 kite-daemon logout，再执行网页上新生成的接入命令",
			zap.String("machine", cfg.MachineID))
	}
	return nil
}

// ensureCredentialsWithRetry 反复跑 ensureCredentials 直到拿到凭证：
//   - 成功 → nil；
//   - 本机被永久移除 → errMachineRemovedLocal（调用方静默停）；
//   - 收到停止信号（ctx 取消）→ ctx.Err()（调用方干净退出）；
//   - 其它失败（设备码过期 / account 暂时不可达 …）→ 指数退避后重试，**绝不退出进程**。
//
// 设备授权本身阻塞最长 deviceFlowDeadline（10min）；失败后退避再重发一轮 device_code。
// 退避期间 select ctx.Done，不 CPU 热循环。彻底消除「Fatal → systemd 重启 → 再弹码 → 再过期」的崩溃循环。
//
// 退避改**双阶梯**（见 retry_backoff.go）：此前「等网络」与「等人」共用 3s→60s 一条路径，
// 用户一旦不批准即成永动机——生产实测两台 daemon 连续 15 天轰 36 万次 400、占当日总请求 56%。
// 现按错误分类：瞬时故障（account 不可达）照旧 3s→60s 秒级自愈（语义**零改动**）；
// 等人批准（errDeviceExpired）走 1min→1h 独立阶梯。「绝不退出进程」不变，只是节奏从「等网络」改成「等人」。
var ensureCredentialsAttempt = ensureCredentials

func ensureCredentialsWithRetry(ctx context.Context, cfg *Config, log *zap.Logger) error {
	bo := newRetryBackoff()
	for {
		err := ensureCredentialsAttempt(ctx, cfg, log)
		if err == nil {
			return nil
		}
		if errors.Is(err, errMachineRemovedLocal) || errors.Is(err, errIdentityRetired) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errEnrollCodeRejected) || errors.Is(err, daemonext.ErrEnrollNotApplicable) {
			key := "enroll.awaiting_code"
			var rejected *rejectedEnrollmentCode
			if errors.Is(err, errEnrollCodeRejected) {
				key = "enroll.rejected_hint"
				errors.As(err, &rejected)
			}
			writeEnrollmentHint(log, key)
			if err := waitForEnrollmentCode(ctx, rejected); err != nil {
				return err
			}
			bo = newRetryBackoff()
			continue
		}
		var rateLimited *enrollRateLimitError
		if errors.As(err, &rateLimited) {
			log.Info(rateLimited.Error(), zap.Duration("retryAfter", rateLimited.wait))
			if err := credentialRetryWait(ctx, rateLimited.wait); err != nil {
				return err
			}
			continue
		}
		var quota *daemonext.EnrollQuotaError
		if errors.As(err, &quota) {
			if markErr := markEnrollQuota(*quota); markErr != nil {
				log.Warn("电脑名额状态无法记录", zap.Error(markErr))
			}
			log.Info(agenttext.T(agenttext.ZH, "enroll.quota_full_log", nil), zap.String("reason", quota.Reason))
			if err := credentialRetryWait(ctx, 60*time.Second); err != nil {
				return err
			}
			continue
		}
		wait, awaiting := bo.next(err)
		if awaiting {
			// 等人 ≠ 故障：措辞与节奏都不同（用 Info 不刷 Warn 屏；久等不到才升级为可操作提示）。
			if bo.shouldNotice() {
				// 接入状态诚实可见：风暴真因是「没人知道这台机在等授权」（生产那两台静静轮了 15 天）。
				// 久等不到 → 给出**明确出路**，而非继续无声重试。
				log.Warn("本机始终未完成设备授权、从未接入 —— 若已不需要本机，请执行 `kite-daemon service uninstall` 卸载；"+
					"若仍要接入，请按下方链接/机器码在网页完成授权",
					zap.Int("已等待轮次", bo.awaitRounds), zap.Duration("下次重试", wait))
			} else {
				log.Info("设备授权尚未被批准，稍后重发新的机器码",
					zap.Int("轮次", bo.awaitRounds), zap.Duration("下次重试", wait))
			}
		} else {
			log.Warn("取接入凭证失败，退避后重试（进程常驻、不崩溃循环）",
				zap.Error(err), zap.Duration("retryAfter", wait))
		}
		if err := credentialRetryWait(ctx, wait); err != nil {
			return err
		}
	}
}

var credentialRetryWait = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func waitForEnrollmentCode(ctx context.Context, rejected *rejectedEnrollmentCode) error {
	for {
		code, err := readEnrollmentCode(enrollmentCodeFilePath())
		trimmed := bytes.TrimSpace(code)
		fresh := err == nil && len(trimmed) != 0 &&
			(rejected == nil || sha256.Sum256(trimmed) != rejected.digest)
		clear(code)
		if fresh {
			return nil
		}
		if err := credentialRetryWait(ctx, time.Second); err != nil {
			return err
		}
	}
}

// daemonSelfCmd 拼一条**保证可执行**的本机命令（禁给用户不可用命令）：优先用当前进程
// 可执行文件的绝对路径（无论是否在 PATH 都能跑），取不到才回落裸 "kite-daemon"（配合 install 的 PATH 软链）。
// 路径含空格（如 macOS "Application Support"）加引号，可直接粘贴。
func daemonSelfCmd(sub string) string {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		exe = "kite-daemon"
	}
	if strings.ContainsAny(exe, " \t") {
		exe = `"` + exe + `"`
	}
	return exe + " " + sub
}

// Keep the historical help order for the cloud bridge and the core commands.
func daemonUsage(commands map[string]daemonext.Command) string {
	names := []string{"version", "status", "service", "logout", "mcp-stdio"}
	if commands["app-mcp-stdio"] != nil {
		names = append(names, "app-mcp-stdio")
	}
	names = append(names, "statusline-tap")
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		if name != "app-mcp-stdio" {
			names = append(names, name)
		}
	}
	return agenttext.T(agenttext.ZH, "daemon.usage", agenttext.P{"commands": strings.Join(append(names, "tui-event"), "|")})
}

// runSubcommand 处理非常驻子命令；返回 (退出码, 是否已处理)。
func runSubcommand(args []string) (int, bool) {
	switch args[0] {
	case "--help", "-h", "help":
		usage := daemonUsage(daemonCommandEdition().commands())
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "帮助命令不接受额外参数")
			fmt.Fprintln(os.Stderr, usage)
			return 2, true
		}
		fmt.Println(usage)
		return 0, true
	case "version", "--version", "-v":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "版本命令不接受额外参数；用法: kite-daemon version")
			return 2, true
		}
		// 展示基线版本（选项 A：不现 RC）。buildRef 非空且 != 基线时附 `(build <ref>)`：
		// ① 排查溯源；② 自更新 selfCheck 抓的是「下发目标 = buildRef」，输出须含它才能通过自检。
		if buildOptions.BuildRef != "" && buildOptions.BuildRef != buildOptions.Version {
			fmt.Printf("kite-daemon %s (build %s)\n", buildOptions.Version, buildOptions.BuildRef)
		} else {
			fmt.Println("kite-daemon", buildOptions.Version)
		}
		return 0, true
	case "status":
		return runIdentityStatus(args[1:]), true
	case "service":
		if len(args) > 1 {
			switch args[1] {
			case "run", "install", "uninstall", "start", "stop":
			default:
				fmt.Fprintln(os.Stderr, "未知服务命令；用法: kite-daemon service [install|uninstall|start|stop|run]")
				return 2, true
			}
			if len(args) > 2 && args[1] != "install" {
				fmt.Fprintln(os.Stderr, "服务命令不接受额外参数")
				return 2, true
			}
		}
		if len(args) == 2 && args[1] == "run" {
			return 0, false
		}
		if len(args) > 2 && args[1] == "run" {
			fmt.Fprintln(os.Stderr, "service run 不接受额外参数")
			return 2, true
		}
		return runServiceCommand(args[1:]), true
	case "mcp-stdio":
		// kite MCP server 的 stdio 桥：MCP 客户端（claude/codex 真 TUI）据注入配置
		// 自己 spawn 本子进程，把 stdio 与运行中 daemon 的本机 unix socket 双向对拷。真正的工具服务在 daemon 侧。
		return runMCPStdio(args[1:]), true
	case "watch-exec":
		// 托管观察的垫片：先等放行字节，再起用户命令；daemon 退出时把整组杀掉（见 watch_exec.go）。
		return runWatchExec(args[1:]), true
	case "statusline-tap":
		// claude 状态栏命令的短命旁听：记下上下文用量，再把同一份输入交给用户自己的状态栏命令。
		return runStatuslineTap(args[1:]), true
	case "wait-events":
		// 已下线：不再列在帮助里；照旧调用的立即退出并提示改用推送。
		return runWaitEvents(args[1:], os.Stdout, os.Stderr), true
	case "tui-event":
		// agent 官方 hook/notify 的短命本机桥：只向当前会话私有 0600 文件追加
		// 已归一化完成记录；任何旁路失败均 fail-open，不反向阻断 agent 正常完成。
		return runTUIEvent(args[1:]), true
	case "logout":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "退出登录不接受额外参数；用法: kite-daemon logout")
			return 2, true
		}
		store := keyringStore{}
		if cfg, err := LoadConfig(); err == nil {
			store = newKeyringStore(cfg)
		}
		if err := store.Clear(); err != nil {
			fmt.Fprintln(os.Stderr, "清空凭证失败:", err)
			return 1, true
		}
		// 一并清「已移除」标记：logout = 用户主动要求重新接入本机，否则标记会继续拦住设备授权。
		if err := clearRemovedMarker(); err != nil {
			fmt.Fprintln(os.Stderr, "清除移除标记失败:", err)
			return 1, true
		}
		fmt.Println("已清空本机凭证，下次启动将重新走设备授权。")
		return 0, true
	default:
		// 插件的子命令（生态：会话里的命令按会话身份取用户交给这个会话的密钥）。核心子命令优先。
		if args[0] == "app-mcp-stdio" {
			return (daemonPluginHost{}).BridgeCommand(args[1:], os.Stdout, os.Stderr), true
		}
		edition := daemonCommandEdition()
		commands := edition.commands()
		if command := commands[args[0]]; command != nil {
			return command(args[1:], os.Stdout, os.Stderr), true
		}
		fmt.Fprintln(os.Stderr, "未知命令或参数:", args[0])
		fmt.Fprintln(os.Stderr, daemonUsage(commands))
		return 2, true
	}
}

func newLogger() *zap.Logger {
	if _, ok := os.LookupEnv("KITE_DAEMON_QUIET"); ok {
		return zap.NewNop()
	}
	// Windows 上额外把日志落持久文件 %LOCALAPPDATA%\Kite\logs\daemon.log：
	// 自启脱离控制台后 stderr 无人接，没有这份文件就「关窗即丢、无从排查」。其它平台维持原行为（stderr）。
	if w := openDaemonLogSink(); w != nil {
		return newFileLogger(w)
	}
	return newStderrLogger()
}

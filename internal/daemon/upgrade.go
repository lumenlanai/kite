package daemon

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/internal/updatedownload"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// 自更新执行器的边界常量。
const (
	maxDaemonBinary = 128 << 20       // 单个 daemon 二进制下载上限（防超大投递）
	upgradeHTTPTO   = 5 * time.Minute // 下载超时（二进制可能几十 MB）
	selfCheckTO     = 15 * time.Second
)

// currentReleaseID 返回自更新比对用的「当前版本标识」：优先完整 daemonBuildRef（含 -rcN），
// 仅旧构建无 buildRef 时回落基线 daemonVersion。
//
// 用 buildRef 精确比较候选构建。daemonVersion 已去掉候选版后缀，
// 同一基线下由一个候选构建升级到下一个时，若用基线标识比较，SemVer 会把目标
// 候选版判作更低版本，从而错误拒绝升级。
// daemon 与 relay 都以构建标识判断候选构建的升级方向。
func currentReleaseID() string {
	if buildOptions.BuildRef != "" {
		return buildOptions.BuildRef
	}
	return buildOptions.Version
}

// newUpgradeExecutor 组装一次自更新执行器：下载源 / 验签公钥 / drain / cleanup 全接好。
//
// 安全红线全部在 run 里落地：
//   - 下载源由 daemon 的构建配置或本机 HTTPS 镜像设置决定，relay 仍只给版本号；
//   - **ed25519 验签**（编译进二进制的公钥）通过才动二进制；
//   - **版本单调防降级** + 清单 minVersion 下限。
//
// deferCheck（替换前确认门）由调用方（handleUpgrade 编排，见 upgrade_defer.go）按「是否强制路径」决定是否注入。
func (l *RelayLink) newUpgradeExecutor(exe string) *upgradeExecutor {
	channel := daemonUpdateChannel()
	base, mirror := configuredDaemonReleaseBase(channel)
	client := &http.Client{Timeout: upgradeHTTPTO}
	if mirror {
		origin, _ := url.Parse(base)
		client.CheckRedirect = release.SameOriginRedirect(origin)
	}
	return &upgradeExecutor{
		http:            client,
		releaseBase:     base,
		currentBaseline: release.Baseline(buildOptions.Version), // 基线 SemVer；正式版 target 按它判收敛（治 P0 循环）。包 Baseline 与 relay 对称、不依赖 build 脚本已剥 -rcN 的契约
		currentVer:      currentReleaseID(),                     // 完整 buildRef（含 -rcN）；RC target 按它精确比对
		pubkeys:         channel.PublicKeys,
		installPath:     exe,
		log:             l.log,
		audit:           l.upgradeAudit,
		auditDownload:   l.upgradeAuditDownload,
		sleep:           time.Sleep,
		now:             time.Now,
		exit:            func() { os.Exit(0) },
		drain:           l.drainBeforeUpgrade,        // 退出重启前先把运行中会话同步归档（先归档再强升）
		cleanup:         l.killSessionsBeforeUpgrade, // 归档后同步强制清理会话进程组，闭合孤儿窗口
	}
}

func configuredDaemonReleaseBase(channel daemonext.UpdateChannel) (base string, mirror bool) {
	if len(channel.PublicKeys) == 0 {
		return "", false
	}
	if base, ok := release.MirrorBase(os.Getenv("KITE_DAEMON_RELEASE_MIRROR")); ok {
		return base, true
	}
	return channel.ReleaseBase, false
}

// upgradeAudit 把自更新审计 / 安全告警事件记日志，并**上报 relay**。
// relay 据上报驱动机群升级状态 + 安全告警聚合（多机验签失败 → halt rollout）。emit 在断连时丢弃
// （无害：daemon 会在重连 hello 捎带 failed-versions 兜底回滚类信号）。
func (l *RelayLink) upgradeAudit(level, event, detail string) {
	l.log.Info("自更新审计",
		zap.String("level", level), zap.String("event", event), zap.String("detail", detail))
	if f, err := wire.NewFrame(wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{
		Event:  event,
		Level:  level,
		Detail: detail,
	}); err == nil {
		l.emit(f)
	}
}

func (l *RelayLink) upgradeAuditDownload(level, event, detail, mode string, bytes int64) {
	l.log.Info("自更新审计", zap.String("level", level), zap.String("event", event), zap.String("detail", detail))
	if f, err := wire.NewFrame(wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{Event: event, Level: level, Detail: detail, DownloadMode: mode, DownloadBytes: bytes}); err == nil {
		l.emit(f)
	}
}

func localLastUpdateDownload() *wire.UpdateDownload {
	dir, err := exeDir()
	if err != nil {
		return nil
	}
	d, err := selfupdate.ReadLastDownload(dir)
	if err != nil || d.Version != currentReleaseID() {
		return nil
	}
	return &wire.UpdateDownload{Version: d.Version, Mode: d.Mode, Bytes: d.Bytes}
}

// upgradeOutcome 是一次 run 的结果分类：供 RelayLink 单一在途闩据此决定
// 「保持避让重试（deferred）」还是「清 pending（其余）」。applied 因 happy path 走 os.Exit 实际不返回，
// 仅注入 exit 的单测能观测到——既有测试忽略返回值即向后兼容。
type upgradeOutcome int

const (
	outcomeSkipped       upgradeOutcome = iota // 良性跳过：无下载源 / 已收敛 / 已知坏版本 / 防降级 / 版本不符
	outcomeDeferred                            // 有活跃会话，避让（未替换二进制、未碰会话）——RelayLink 保持重试
	outcomeFailed                              // 下载 / 验签 / 替换等失败（未替换或替换失败）
	outcomeDownloadRetry                       // 下载失败或预算等待：保留 pending，由轮询复检；不可绕过落盘预算
	outcomeExpired                             // 截止时间已过
	outcomeApplied                             // 已替换并 exit（生产走 os.Exit 不返回；仅注入 exit 的单测可见）
)

// 设备状态里展示的下载等待原因：只讲用户能感知的事实。
const (
	downloadReasonUnfinished = "更新下载未完成，稍后自动再试"
	downloadReasonDailyLimit = "今天的更新下载次数已用完，稍后自动再试"
)

// upgradeExecutor 持有自更新一次执行所需依赖；依赖注入（http / 路径 / sleep / exit）便于单测
// 用 httptest + 临时目录跑完整下载→验签→替换链路、不真退进程。
type upgradeExecutor struct {
	http            *http.Client
	releaseBase     string
	currentBaseline string // daemon 基线 SemVer（剥 -rcN）；正式版 target 按它判收敛
	currentVer      string // daemon 完整 buildRef（含 -rcN）；RC target 按它精确比对 + 防降级
	pubkeys         []ed25519.PublicKey
	installPath     string
	log             *zap.Logger
	audit           func(level, event, detail string)
	auditDownload   func(level, event, detail, mode string, bytes int64)
	sleep           func(time.Duration)
	now             func() time.Time
	exit            func()
	drain           func() // 替换二进制后、exit 前调：同步归档运行中会话（[hotfix 先归档再强升]）；nil 则跳过（单测）
	cleanup         func() // drain 之后、exit 之前调：同步 SIGKILL 组杀 / 树杀本机会话进程组，闭合孤儿窗口；nil 则跳过（单测）
	// deferCheck 是替换二进制**前**的确认门：下载窗口内可能开了新 turn，孤儿诞生于
	// 替换后的 os.Exit，故替换前最后一道复检才真正防孤儿。返回 busy=true 则本次 run 避让（不替换、不碰会话，
	// 返回 outcomeDeferred）。nil = 不避让（强制路径 Force / MaxDeferSeconds=0 / cap 逃生，或单测）。
	deferCheck func() (busy bool, active []string)
	// commit 在确认门放行之后、替换二进制之前调（nil 跳过）：升级已决定落地，关掉新工作的门。
	commit          func()
	deadline        time.Time
	downloadRetryAt time.Time
	downloadRebuilt bool
}

func (e *upgradeExecutor) verifyManifestSignature(manifest, sig []byte) error {
	lastErr := release.ErrBadSignature
	for _, key := range e.pubkeys {
		lastErr = release.VerifyBytes(key, manifest, sig)
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

// run 执行一次自更新。任何一步失败都**保持当前版本运行**（不动原名二进制）、记审计，返回 outcome。
// 返回 upgradeOutcome：RelayLink 单一在途闩据此决定保持避让重试还是清 pending。
func (e *upgradeExecutor) run(cmd wire.DaemonUpgrade) upgradeOutcome {
	if e.now == nil {
		e.now = time.Now
	}
	if upgradeExpired(cmd, e.now()) {
		e.auditf("warn", "expired", "")
		return outcomeExpired
	}
	if cmd.ExpiresAt != "" && e.http != nil {
		e.deadline, _ = time.Parse(time.RFC3339Nano, cmd.ExpiresAt)
		client := *e.http
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		client.Transport = &upgradeDeadlineTransport{base: base, deadline: e.deadline}
		e.http = &client
	}
	target := cmd.TargetVersion
	log := e.log.With(zap.String("target", target), zap.String("current", e.currentVer))

	if e.releaseBase == "" {
		log.Warn("自更新：本程序没有可用的更新通道，跳过——要升级请重新执行接入命令")
		e.auditf("info", "skip-no-release-base", "no update channel")
		return outcomeSkipped
	}
	// 幂等 / 收敛：已在目标版本不折腾（[根治 2026-06-26 生产 P0]，与 relay 共用 internal/release）。
	// 正式版 target 按基线、RC target 按 buildRef 同口径判定——正式版二进制 buildRef 恒为 vX.Y.Z-rcN、
	// 永不等于 vX.Y.Z，若按 buildRef 判幂等则每次都「不幂等」→ 反复下载/替换/杀会话/重启 churn。
	// 正式版目标与基线相等时跳过升级，避免重复下发触发重启。
	if release.IsAtTarget(e.currentBaseline, e.currentVer, target) {
		log.Info("自更新：已是目标版本（收敛态），跳过")
		return outcomeSkipped
	}
	// 已知坏版本拒装：launcher 回滚时把崩溃的版本记入 failed-versions；
	// daemon 据此拒再装同一坏版本——否则 relay 见旧版会反复推同一坏版本 → 反复变砖回滚循环。
	dir := filepath.Dir(e.installPath)
	if selfupdate.IsFailedVersion(dir, target) {
		if cmd.RunID == "" || cmd.Reason != wire.UpgradeReasonUserForced {
			log.Warn("自更新：目标版本在本机已知坏版本名单，拒装（曾因崩溃回滚）")
			e.auditf("alert", "known-bad-version-skip", target)
			return outcomeSkipped
		}
		if err := selfupdate.RemoveFailedVersion(dir, target); err != nil {
			log.Warn("自更新：无法清除本人确认重试的失败版本", zap.Error(err))
			e.auditf(wire.UpgradeLevelWarn, "no-write-permission", dir)
			return outcomeFailed
		}
	}
	// 下载前先按当前版本快速挡降级（minVersion 待清单到手再补全校）。
	if err := release.CheckUpgrade(e.currentVer, target, ""); err != nil {
		log.Warn("自更新：拒绝（防降级预检）", zap.Error(err))
		e.auditf("alert", "downgrade-request", fmt.Sprintf("target=%s current=%s: %v", target, e.currentVer, err))
		return outcomeSkipped
	}

	// One persisted reservation covers manifest, signature and binary (each requested at
	// most once per run). Force and reconnect use the same budget. Verification and
	// replacement failures consume their slot too; they must not trigger download loops.
	// The one slot given back is a run whose whole binary arrived and verified but which
	// then stood aside for a busy session: nothing failed there (see the confirm gate).
	base := strings.TrimRight(e.releaseBase, "/") + "/download/" + target
	asset := daemonAssetName()
	budgetKey := base + "/" + asset
	reservedAt := e.now()
	rebuilt, err := updatedownload.ReserveWithRebuild(dir, budgetKey, reservedAt)
	e.downloadRebuilt = rebuilt
	if err != nil {
		switch {
		case errors.Is(err, updatedownload.ErrStateUnusable):
			// Cannot count, so cannot download. Same reason and event as a read-only install
			// directory; a record in a directory we cannot write is the same problem.
			log.Error("自更新：下载次数记录无法读写，不下载", zap.Error(err))
			e.auditf("warn", "no-write-permission", dir)
			return outcomeFailed
		case errors.Is(err, updatedownload.ErrDailyLimit):
			log.Info("自更新：今日下载次数已用完", zap.Error(err))
			e.reportDownloadWait(base, asset, downloadReasonDailyLimit)
		default:
			log.Info("自更新：等待下次下载机会", zap.Error(err))
			e.reportDownloadWait(base, asset, downloadReasonUnfinished)
		}
		return outcomeDownloadRetry
	}

	// 错峰：sleep random(0, DelaySeconds)，防 fleet 同时重连打爆下载源。
	if cmd.DelaySeconds > 0 {
		d := upgradeJitter(cmd.DelaySeconds)
		log.Info("自更新：错峰等待", zap.Duration("delay", d))
		if cmd.ExpiresAt != "" {
			deadline, err := time.Parse(time.RFC3339Nano, cmd.ExpiresAt)
			if err != nil {
				e.auditf("warn", "expired", "")
				return outcomeExpired
			}
			if remaining := deadline.Sub(e.now()); remaining < d {
				d = remaining
			}
		}
		if d > 0 {
			e.sleep(d)
		}
		if upgradeExpired(cmd, e.now()) {
			e.auditf("warn", "expired", "")
			return outcomeExpired
		}
	}

	// 1. 下载并验签 manifest（对**下载到的原始字节**验，不 re-marshal）。
	manifestRaw, err := e.download(base+"/manifest.json", 1<<20)
	if err != nil {
		if upgradeExpired(cmd, e.now()) {
			e.auditf("warn", "expired", "")
			return outcomeExpired
		}
		log.Error("自更新：取签名清单失败", zap.Error(err))
		e.auditf("warn", "manifest-fetch-failed", err.Error())
		e.reportDownloadWait(base, asset, downloadReasonUnfinished)
		return outcomeDownloadRetry
	}
	sig, err := e.download(base+"/manifest.json.sig", 1<<16)
	if err != nil {
		if upgradeExpired(cmd, e.now()) {
			e.auditf("warn", "expired", "")
			return outcomeExpired
		}
		log.Error("自更新：取清单签名失败", zap.Error(err))
		e.auditf("warn", "sig-fetch-failed", err.Error())
		e.reportDownloadWait(base, asset, downloadReasonUnfinished)
		return outcomeDownloadRetry
	}
	if err := e.verifyManifestSignature(manifestRaw, sig); err != nil {
		// 验签失败 = 强投毒信号（安全告警级）。
		log.Error("自更新：清单验签失败，拒装", zap.Error(err))
		e.auditf("alert", "signature-invalid", fmt.Sprintf("target=%s: %v", target, err))
		return outcomeFailed
	}
	m, err := release.ParseManifest(manifestRaw)
	if err != nil {
		log.Error("自更新：解析清单失败", zap.Error(err))
		e.auditf("warn", "manifest-parse-failed", err.Error())
		return outcomeFailed
	}
	// 清单声明的版本必须 == relay 下发的目标——防被喂「签名有效但版本对不上」的旧 / 错清单。
	if m.Version != target {
		log.Error("自更新：清单版本与下发目标不符，拒装",
			zap.String("manifestVersion", m.Version))
		e.auditf("alert", "version-mismatch", fmt.Sprintf("target=%s manifest=%s", target, m.Version))
		return outcomeFailed
	}
	// 2. 完整防降级（含签名清单 minVersion 下限）。
	if err := release.CheckUpgrade(e.currentVer, m.Version, m.MinVersion); err != nil {
		log.Warn("自更新：拒绝（防降级 / 低于 minVersion）", zap.Error(err))
		e.auditf("alert", "downgrade-request", fmt.Sprintf("target=%s min=%s current=%s: %v", m.Version, m.MinVersion, e.currentVer, err))
		return outcomeSkipped
	}

	// The manifest has been authenticated before selecting a download source.
	newPath, downloadMode, downloadBytes, result := e.fetchVerified(m, base, asset, dir, cmd.NoDelta)
	if result != outcomeApplied {
		if upgradeExpired(cmd, e.now()) {
			e.auditf("warn", "expired", "")
			return outcomeExpired
		}
		return result
	}

	// 4. chmod +x + `--version` 自检（半截 / 损坏 / 架构错的二进制在此被挡）。
	if err := os.Chmod(newPath, 0o755); err != nil {
		log.Error("自更新：chmod 新二进制失败", zap.Error(err))
		return outcomeFailed
	}
	if err := e.selfCheck(newPath, target); err != nil {
		_ = os.Remove(newPath)
		if upgradeExpired(cmd, e.now()) {
			e.auditf("warn", "expired", "")
			return outcomeExpired
		}
		log.Error("自更新：新二进制自检失败，拒装", zap.Error(err))
		reason := upgradeSelfCheckReason(err)
		e.auditf("warn", reason, err.Error())
		return outcomeFailed
	}

	// 5. 权限错位兜底：对安装目录无写权 → 如实降级，不静默失败、不假装成功。
	if !writable(dir) {
		log.Error("自更新：安装目录无写权，无法替换——请重跑 install / 迁移到用户可写目录",
			zap.String("dir", dir))
		e.auditf("warn", "no-write-permission", dir)
		return outcomeFailed
	}

	// 确认门：**替换二进制前**最后一道避让复检。下载窗口（数十 MB / 5min）内用户
	// 可能开了新 turn，孤儿诞生于替换后的 os.Exit——故替换前复检才真正防孤儿。忙 + 有 deferCheck（= 非强制
	// 路径）→ 不替换、**绝不碰会话**、如实 deferred 返回，武装重试交 RelayLink 单一在途闩 + 轮询。
	// deferCheck==nil = 强制路径（Force / MaxDeferSeconds=0 / cap 逃生）或单测：不避让、直落地。
	// 严格在此处（selfCheck / writable 通过之后、replaceInstalledBinary 之前）：任何早退绝不走到这、更不碰会话
	// （否则过 cap 的机器每次重连「杀会话却零升级进度」反复屠杀，[A.2 顺序修正]）。
	if e.deferCheck != nil {
		if busy, active := e.deferCheck(); busy {
			// 只本地 log；relay 上报（deferred-active-session，每 target 一次）由 RelayLink.armDefer 去重后发，
			// 避免确认门每次避让都刷一帧。
			log.Info("自更新：替换前确认门检出活跃会话，避让（不替换、不碰会话）", zap.Strings("active", active))
			// The whole binary is here and signed-off; nothing failed. Give the slot back so a
			// machine that is often busy neither climbs the backoff nor runs out of attempts.
			if rerr := updatedownload.Refund(dir, budgetKey, reservedAt); rerr != nil {
				log.Warn("自更新：退还下载名额失败（按已用计）", zap.Error(rerr))
			}
			return outcomeDeferred
		}
	}

	if e.commit != nil {
		e.commit()
	}

	// 6. 把当前留为 .old（回滚源，WS-5 launcher 用）、把新版落到当前位置。平台差异封装在
	//    replaceInstalledBinary：非 Windows 沿用 copy+rename（内核允许覆盖运行中 exe）；Windows 改
	//    「rename 运行中 exe 走作 .old → rename 新版进当前」（Windows 不能覆盖运行中 .exe，但能 rename 它）。
	if upgradeExpired(cmd, e.now()) {
		e.auditf("warn", "expired", "")
		return outcomeExpired
	}
	if err := selfupdate.WriteLastDownload(dir, selfupdate.LastDownload{Version: target, Mode: downloadMode, Bytes: downloadBytes}); err != nil {
		log.Warn("自更新：记录下载统计失败", zap.Error(err))
	}
	oldPath := e.installPath + selfupdate.OldSuffix
	if err := replaceInstalledBinary(e.installPath, newPath, oldPath); err != nil {
		log.Error("自更新：替换二进制失败", zap.Error(err))
		e.auditf("warn", "rename-failed", err.Error())
		return outcomeFailed
	}

	// 7. 写 update-pending 标记（记新旧版本，launcher 据此判健康 / 回滚）→ 退出触发重启。
	if err := selfupdate.WritePending(dir, selfupdate.Pending{
		RunID:       cmd.RunID,
		FromVersion: e.currentVer,
		ToVersion:   target,
		UnixSeconds: e.now().Unix(),
	}); err != nil {
		log.Warn("自更新：写 update-pending 标记失败（仍继续重启）", zap.Error(err))
	}
	log.Info("自更新：替换完成，退出触发 supervisor 拉起新版", zap.String("backup", oldPath))
	if e.auditDownload != nil {
		e.auditDownload("info", "replaced", fmt.Sprintf("%s -> %s", e.currentVer, target), downloadMode, downloadBytes)
	} else {
		e.auditf("info", "replaced", fmt.Sprintf("%s -> %s", e.currentVer, target))
	}
	// 进程退出前，先归档会话，再同步清理会话进程组。
	//   ① drain：同步归档运行中会话，保 transcript 不随退出丢失（自带超时上界，不拖死升级）。
	//   ② cleanup：同步 SIGKILL 组杀 / TerminateJobObject 树杀本机会话进程组，闭合孤儿窗口。
	// 纠正旧注释的错误断言「os.Exit 一调 PTY 随 daemon 退出被杀」——os.Exit 只关本进程 fd，PTY master 关闭发的
	// SIGHUP 只到前台进程组，非前台/独立组的孙进程收不到、会 reparent 到 init/systemd 继续存活成孤儿；必须显式
	// 同步组杀（cleanup）才闭合。顺序严格：drain → cleanup → exit。
	if e.drain != nil {
		e.drain()
	}
	if e.cleanup != nil {
		e.cleanup()
	}
	e.exit()
	return outcomeApplied // 生产走 os.Exit 不返回；仅注入 exit 的单测可见
}

func (e *upgradeExecutor) reportDownloadWait(base, asset, reason string) {
	next, err := updatedownload.NextRetry(filepath.Dir(e.installPath), base+"/"+asset, e.now())
	if err == nil && !next.IsZero() {
		e.downloadRetryAt = next.UTC()
		reason += " " + e.downloadRetryAt.Format(time.RFC3339Nano)
	}
	e.auditf(wire.UpgradeLevelWaiting, "download-retry-wait", reason)
}

func (e *upgradeExecutor) auditf(level, event, detail string) {
	if e.audit != nil {
		e.audit(level, event, detail)
	}
}

// download 取 url 全文（≤ limit），非 200 报错。
func (e *upgradeExecutor) download(url string, limit int64) ([]byte, error) {
	resp, err := e.http.Get(url) //nolint:noctx // Client.Timeout 已设上限
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// removeOtherUpdateParts deletes the partial downloads of every other target. A part
// belongs to one signed artifact (version, platform, digest); once the daemon works on
// another one, the old bytes (up to maxDaemonBinary each) would otherwise stay forever.
func removeOtherUpdateParts(dir string, keep map[string]bool, log *zap.Logger) {
	parts, err := filepath.Glob(filepath.Join(dir, "kite-update-*.part"))
	if err != nil {
		return
	}
	for _, p := range parts {
		if keep[p] {
			continue
		}
		if rerr := os.Remove(p); rerr != nil && !os.IsNotExist(rerr) {
			log.Warn("自更新：清理旧下载残留失败", zap.String("path", p), zap.Error(rerr))
		}
	}
}

// downloadToFile 流式下载到 path（≤ limit），不全读进内存。
func (e *upgradeExecutor) downloadToFile(url, path string, limit int64, digest string) (int64, error) {
	return updatedownload.Fetch(e.http, url, path, limit, digest)
}

// selfCheck 跑 `<path> version`，要求输出含目标版本串——确认新二进制能起、且确是目标版本。
func (e *upgradeExecutor) selfCheck(path, target string) error {
	timeout := selfCheckTO
	if !e.deadline.IsZero() {
		if remaining := time.Until(e.deadline); remaining < timeout {
			timeout = remaining
		}
	}
	ctx, cancel := contextWithTimeout(timeout)
	defer cancel()
	out, err := newSysCmd(ctx, path, "version").CombinedOutput() // 无窗口：自更新自检不闪黑框
	if err != nil {
		return fmt.Errorf("`%s version` 执行失败：%w（输出：%s）", path, err, strings.TrimSpace(string(out)))
	}
	if !strings.Contains(string(out), target) {
		return fmt.Errorf("自检输出不含目标版本 %q：%s", target, strings.TrimSpace(string(out)))
	}
	return nil
}

func upgradeSelfCheckReason(err error) string {
	if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
		return "too_many_open_files"
	}
	return "self-check-failed"
}

// A single absolute deadline covers each response body, including resumed downloads.
type upgradeDeadlineTransport struct {
	base     http.RoundTripper
	deadline time.Time
}
type upgradeDeadlineBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *upgradeDeadlineBody) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }
func (t *upgradeDeadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithDeadline(req.Context(), t.deadline)
	resp, err := t.base.RoundTrip(req.Clone(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &upgradeDeadlineBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

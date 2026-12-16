package wire

import "time"

// daemon 自动更新的协议定义。
// 单独成文件而非并入 events.go——隔离自更新协议、便于 WS-4 / WS-5 继续扩展。

// TypeDaemonUpgrade —— relay 通知 daemon 升级到目标版本（下行 relay→daemon，
// 不透传给 web）。
//
// 安全红线：本帧 payload **只带版本号 + 错峰延时，永不带 URL / 二进制本体**——
// daemon 据本机 GOOS/GOARCH + 编译期固定下载源自拼下载地址，relay 失陷也改不了下载源。
// 旧 daemon 不认本帧 → daemon dispatch switch 无匹配静默忽略（向后兼容、不 panic）。
const TypeDaemonUpgrade Type = "daemon.upgrade"

// CapAutoUpdate 是「本 daemon 支持 relay 下发的自更新指令」的能力标识。
// daemon 在 hello.Caps 始终声明；relay 据此判该机能否走 fleet 自更新——旧 daemon 不声明 →
// relay 不下发 daemon.upgrade 帧、该机回落手动 install（向后兼容、不打扰旧机）。
const CapAutoUpdate = "daemon.autoupdate"

// CapUpgradeStateInHeartbeat means every heartbeat replaces the installation state.
const CapUpgradeStateInHeartbeat = "daemon.upgrade.heartbeat-state.v1"

const UpgradeReasonUserForced = "user-forced"

// DaemonUpgrade 是 relay 下发的升级指令 payload（下行）。
//
// 安全红线：只携带目标版本号 + 错峰延时秒数，绝不含下载 URL / 二进制本体——
// daemon 据本机 GOOS/GOARCH + 编译期固定下载源自拼地址，下载后 sha256 + ed25519 验签才执行
// （WS-4），把「relay 失陷」从「可推任意二进制 RCE」降级为「只能在已签名版本集合里调度升降级」。
type DaemonUpgrade struct {
	NoDelta bool `json:"noDelta,omitempty"`
	// RunID identifies this owner-confirmed attempt; legacy senders omit it.
	RunID  string `json:"runId,omitempty"`
	Reason string `json:"reason,omitempty"`
	// ExpiresAt is the relay-calculated absolute UTC execution deadline.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// TargetVersion 是升级目标的版本号，可以是候选版。
	TargetVersion string `json:"targetVersion"`
	// DelaySeconds 错峰延时秒数：daemon 收到后随机 sleep 0~该值秒再拉，防同时打爆下载源。
	DelaySeconds int `json:"delaySeconds,omitempty"`

	// Force 由「立即升级」操作下发，旧 daemon 静默忽略。
	// true → daemon **跳过升级避让门**（不管有没有活跃会话）直奔升级 + 设计 B 同步强制清理，仅走 C.5
	// 短宽限（UpgradeForcedGrace）+ 诚实预告，不再等 UpgradeMaxDefer cap。授权：relay 侧 owner-scoped +
	// 一次确认 + 落审计（决策 #5，TOTP 已推迟不上二次鉴别）。
	Force bool `json:"force,omitempty"`

	// MaxDeferSeconds 覆盖避让上限，旧 daemon 忽略该字段：
	//   - nil  = 默认 cap（daemon 侧 UpgradeMaxDefer，通常 24h）；
	//   - 0    = **不避让**、短宽限（UpgradeForcedGrace）后强制落地——安全 / 强制关键更新用（决策 #4/#7：
	//            安全版 relay **必设 0**；relay 侧对 0 发同一审计 + 标 relay-forced，与 Force 按钮同等对待，
	//            不得让一个调度值静默触发 fleet-wide 无人工意图的会话强杀）；
	//   - >0   = 覆盖默认 cap（该秒数即本次避让上限）。
	// 用指针区分「未下发（nil，用默认）」与「显式下发 0（不避让）」——普通 int + omitempty 会把 0 和缺省混淆。
	MaxDeferSeconds *int `json:"maxDeferSeconds,omitempty"`

	// Cancel 显式取消在途或已避让的升级，旧 daemon 忽略该字段：
	// relay 回滚 campaign 后下发 → daemon 清 pending + 清 defer-marker + 停避让重试，避免「陈旧 marker 已过
	// cap → 某个无关新升级首次下发即无宽限强杀」。true 时 TargetVersion 标识要取消的目标族（空=清全部 pending）。
	Cancel bool `json:"cancel,omitempty"`
}

// TypeDaemonUpgradeStatus —— daemon 自更新过程 / 结果状态上报（**上行** daemon→relay）。
// relay 据此驱动机群视图升级状态 + 安全告警聚合（多机验签失败 → halt rollout）。归连接面内务区，
// 不透传 web 原文（relay 汇总后以机器快照字段 + audit 暴露）。
const TypeDaemonUpgradeStatus Type = "daemon.upgrade.status"

const UpgradeEventHealthy = "healthy"
const UpgradeShutdownCloseLimit = 20 * time.Second

// 自更新状态级别：alert 级是安全告警信号，relay 聚合多机 alert 触发 halt。
const (
	UpgradeLevelInfo    = "info"
	UpgradeLevelWarn    = "warn"
	UpgradeLevelWaiting = "waiting"
	UpgradeLevelAlert   = "alert"
)

// 自更新生命周期事件（级别为 info，通过 TypeDaemonUpgradeStatus 上报，
// 不新增协议）：relay 据此驱动机群升级状态 + 审计，可见性靠 relay 状态而非静默避让。
const (
	// UpgradeEventDeferredActiveSession —— 本机有活跃会话，升级避让（不落地、二进制未替换）。
	// 每个 distinct target 只报一次（daemon 侧 dedup），非每轮重试都报。
	UpgradeEventDeferredActiveSession = "deferred-active-session"
	UpgradeEventDeltaFallback         = "delta-fallback"
	UpgradeEventPackFallback          = "pack-fallback"
	// UpgradeEventImminent —— 避让即将到 cap，进入宽限窗（Detail=剩余秒 + 目标）。只读预告、非否决权：
	// 用户可主动提前结束会话让升级落地；claude 不可 resume，预告**不得**承诺「稍后恢复」。
	UpgradeEventImminent = "upgrade-imminent"
	// UpgradeEventForced —— 强制落地（用户 Force 按钮 / MaxDeferSeconds=0 安全版 / cap 耗尽）：短宽限后
	// 同步强制清理会话 + 替换重启。relay 标 relay-forced / user-forced 并落审计。
	UpgradeEventForced = "upgrade-forced"
)

// DaemonUpgradeStatus 是 daemon 自更新状态上报 payload（上行）。
// Event 与 daemon 升级器审计事件同名（如 replaced / signature-invalid / downgrade-request /
// artifact-mismatch / known-bad-version-skip / no-write-permission），Level 区分告警级。
type DaemonUpgradeStatus struct {
	DownloadMode  string `json:"downloadMode,omitempty"`
	DownloadBytes int64  `json:"downloadBytes,omitempty"`
	RunID         string `json:"runId,omitempty"`
	TargetVersion string `json:"targetVersion,omitempty"`
	Event         string `json:"event"`
	Level         string `json:"level,omitempty"`
	Detail        string `json:"detail,omitempty"`
}

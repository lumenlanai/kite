package relay

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	mysqldriver "github.com/go-sql-driver/mysql"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/configenv"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/lib/release"
)

func (cfg *Config) EnsureIdentityConfiguration(config ext.IdentityConfiguration) {
	if cfg.identityConfig == nil {
		cfg.identityConfig = config
	}
}

func (cfg *Config) IdentityConfiguration() ext.IdentityConfiguration {
	if cfg == nil {
		return nil
	}
	return cfg.identityConfig
}

func (cfg *Config) DeploymentSettings() ext.DeploymentSettings { return cfg.deployment }

func (cfg *Config) ContainerProviderSettings() containerprovider.Configuration {
	return containerprovider.Configuration{
		ECIRAMRole: cfg.ECIRAMRole, ECIACRInstanceID: cfg.ECIACRInstanceID, ECIRegion: cfg.ECIRegion,
		ECISecurityGroupID: cfg.ECISecurityGroupID, ECIEgress: cfg.ECIEgress, ContainerRegistry: cfg.ContainerRegistry,
		ECIAPIEndpoints: cfg.ECIAPIEndpoints, ContainerImages: cfg.ContainerImages, ECIVSwitchIDs: cfg.ECIVSwitchIDs,
	}
}

func (cfg *Config) deploymentConfiguration() ext.DeploymentConfiguration {
	return ext.DeploymentConfiguration{
		Environment: cfg.Env,
		Identity:    cfg.identityConfig,
		Settings:    cfg.deployment,
		Tunnel: ext.TunnelConfiguration{
			Domain: cfg.TunnelDomain, Mode: cfg.TunnelMode, Host: cfg.TunnelHost, Scheme: cfg.TunnelScheme,
			FirstPort: cfg.TunnelPorts.first, LastPort: cfg.TunnelPorts.last, PortsPerMember: cfg.TunnelPortsPerMember,
		},
	}
}

func (cfg *Config) applyDeploymentConfiguration(deployment ext.DeploymentConfiguration) {
	cfg.identityConfig, cfg.deployment = deployment.Identity, deployment.Settings
	tunnel := deployment.Tunnel
	cfg.TunnelDomain, cfg.TunnelMode, cfg.TunnelHost, cfg.TunnelScheme = tunnel.Domain, tunnel.Mode, tunnel.Host, tunnel.Scheme
	cfg.TunnelPorts, cfg.TunnelPortsPerMember = tunnelPortRange{tunnel.FirstPort, tunnel.LastPort}, tunnel.PortsPerMember
	if deployment.DisableDevelopmentAccess {
		cfg.DevAllowAnyOrigin, cfg.DevAllowNoWebAuth = false, false
	}
}

func (cfg *Config) SecretServiceConfig() ext.SecretServiceConfig {
	if cfg != nil {
		if provider, ok := cfg.identityConfig.(ext.SecretServiceConfigSource); ok {
			return provider.SecretServiceConfig()
		}
	}
	return ext.SecretServiceConfig{}
}

func (cfg *Config) ReporterConfig() ext.ReporterConfig {
	if cfg != nil {
		if provider, ok := cfg.identityConfig.(ext.ReporterConfigSource); ok {
			settings := provider.ReporterConfig()
			settings.Release = cfg.DaemonVersion
			settings.Environment = cfg.Env
			return settings
		}
	}
	return ext.ReporterConfig{}
}

func (cfg *Config) PushGatewayConfig() *ext.PushGatewayConfig {
	if cfg == nil {
		return nil
	}
	var settings ext.PushGatewayConfig
	if provider, ok := cfg.identityConfig.(ext.PushGatewayConfigSource); ok {
		settings = provider.PushGatewayConfig()
	}
	settings.Prod = cfg.IsProd()
	return &settings
}

type tunnelPortRange struct{ first, last int }

// Config 是 relay 的运行时配置。全部从环境变量加载，**禁硬编码**域名 / 名单
// 生产模式（KITE_RELAY_ENV=prod）缺少关键配置时启动失败。
type Config struct {
	groupObjects         objectStorageConfig
	identityConfig       ext.IdentityConfiguration
	Edition              string
	deployment           ext.DeploymentSettings
	pluginConfigKeys     map[string][]string
	addonIndexURL        string
	addonDir             string
	addonPreloadDir      string
	addonPreloadWarning  string
	addonRunnerMode      string
	addonRunnerURL       string
	addonRunnerTokenFile string
	notifyOutboundPaused bool

	CreatorUploadHosts         []string
	CreatorOwnEnabled          bool
	CreatorRegion              string
	DSHContainersEnabled       bool
	ContainerPowerDisabled     bool
	ContainerAIBaseURL         string
	ECIRAMRole                 string
	ECIAPIEndpoints            map[string]string
	ECIACRInstanceID           string
	ContainerRegistry          string
	ContainerImages            map[string]string
	ECIRegion                  string
	ECIEgress                  string
	ECISecurityGroupID         string
	ECIVSwitchIDs              []string
	HostedRunInputHosts        []string
	HostedRunClients           []string
	ContainerPricePoints       int
	CloudServersEnabled        bool
	SSHEgressCIDRs             string
	CloudServerDenyCIDRs       []netip.Prefix
	SSHServerDenyCIDRs         []netip.Prefix
	Inf                        InfConfig
	ModelStopCodexTransientMax int
	ModelStopRetryBase         time.Duration
	ModelStopRetryMaxDelay     time.Duration
	ModelStopWatchedWindow     time.Duration
	ModelStopBreakerWindow     time.Duration
	ModelStopBreakerThreshold  int
	ModelStopBreakerCooldown   time.Duration
	Env                        string // "prod" | "" (dev)
	Addr                       string // 监听地址，默认 0.0.0.0:8789（资源清册取值）

	// WSCompression 是否对 WS 连接开启 permessage-deflate 写压缩。**默认 on**：终端 ANSI
	// 输出高度可压（满屏空格 + 重复转义序列），压缩率常 80-90%，BestSpeed 级别 CPU 开销小——直接砍 relay→web
	// 出向流量（阿里云计费大头）。协商成才生效（浏览器原生支持；daemon 侧拨号器同开）。env 逃生口可关。
	WSCompression bool
	FleetDelta    bool // 允许网页协商拆分机群快照，默认开启。

	// TermInflightMax 是终端镜像端到端流控的 per-(conn,session) 在途字节上限。
	// web 声明 termAck=1 且某会话已回首个 term.ack 后，该会话「已发未 ack」超此即跳过入队（丢新帧→
	// seq 缺口→web resync 自愈），从端到端上界住弱链路的内核缓冲膨胀（回显秒级卡死 + 10s 写超时杀连
	// 接的根因）。弱链路陈旧度 ≈ 上限/链路速率。默认 48KB；≤0 关闭（逃生口，回全量转发）。
	TermInflightMax int

	// KnowledgeBodyHosts 是知识页读文档大正文（bodyUrl）时放行的存储域名（逗号分隔，如对象存储的下载域名）。
	// 文档应用自己的地址总是放行；其余一概不连，防 relay 被借去访问内网（汇流 DK 评审）。
	KnowledgeBodyHosts []string

	// WebOrigins 是允许跨域的 web 控制台 Origin 白名单（逗号分隔）。
	// 红线：任何环境都不对空白名单反射任意 Origin。
	WebOrigins []string

	// HeartbeatTimeout 心跳超时：daemon 超过此时长无心跳 / 无消息即标离线。
	HeartbeatTimeout time.Duration

	// SuspendTTL 会话挂起可重连窗口（[修 #13]）：daemon 离线超 HeartbeatTimeout（grace）时，其名下在跑会话
	// 先标「挂起·可重连」（不立刻 Done），web 显「离线·重连中」；超过 SuspendTTL 仍不回才真 Done(machine_offline)。
	// 把「45s 抖动就显已结束」和「真的很久回不来才收」拆开。经 KITE_RELAY_SESSION_SUSPEND_TTL 注入。
	SuspendTTL         time.Duration
	LaneReconnectGrace time.Duration
	DebugProbeTimeout  time.Duration
	DebugProbeGrace    time.Duration
	DebugProbeFailures int

	// InstallBaseURL 是接入新电脑的安装命令基址，例如 https://kite.example.com。
	// 用于拼 `curl -fsSL <base>/install | sh`，**从 env 注入，不硬编码**。
	InstallBaseURL string
	DefaultLocale  string

	// DaemonReleaseBase 是 daemon 二进制的 GitHub Release 基址
	//例如 https://example.com/releases。安装脚本据此拼接下载 URL。
	// **从 env 注入，禁硬编码**。空 → 渲染出的脚本会提示「联系管理员」。
	DaemonReleaseBase string
	// InstallPublicKey, when set, replaces the built-in key for first-install checks only.
	InstallPublicKey ed25519.PublicKey

	// DaemonVersion 是 install 脚本要 pin 的 daemon 版本（如 / -rc2）。
	// 空 → 脚本走 Release `latest/download`（仅指向最新「正式」Release；RC-only 阶段无正式版
	// 会 404，须 pin 到 RC tag）。资产文件名版本无关，版本经 URL 路径（tag / latest 别名）体现。
	// 本字段同时是 **fleet 自更新的目标版本**：daemon 连上报当前版本，relay
	// 比对它落后即下发 daemon.upgrade。
	DaemonVersion       string
	DaemonManualVersion string
	DaemonMinVersion    string

	// DaemonAutoupdate 是 fleet 自更新总开关（KITE_RELAY_DAEMON_AUTOUPDATE）。
	// **默认关**（红线：签名链路全绿前默认关、仅自控内测机手动开）。开后 relay 才会在
	// daemon 版本落后 DaemonVersion 时下发升级帧。
	DaemonAutoupdate bool
	UpdateDelta      bool
	AgentStore       bool
	// MachineEnrollTickets 是「接入新电脑的授权进等你决定」总开关（KITE_RELAY_MACHINE_ENROLL_TICKETS，默认开）。
	// 关掉：两件工具回 machine_enroll_unavailable，电脑端提交一律按凭证无效处理、改走机器码。
	MachineEnrollTickets bool

	// ReleaseMaintenance 是 切换期的全局准入闸。开启时仅保留公开探针、
	// 安装面与 daemon websocket；Web /v1 全拒绝，任何 session.started 在进程创建
	// 栅栏前得到确定性拒绝，定时问候调度也暂停。
	ReleaseMaintenance bool

	// DaemonUpgradeHaltThreshold 是 fleet 自更新 halt-on-error 阈值（
	// KITE_RELAY_DAEMON_UPGRADE_HALT_THRESHOLD）：同一目标版本被 ≥ 该台数不同机器报失败（验签失败 /
	// 回滚 / sha256 不符）→ 自动暂停向其余机推该版本 + 告警。默认 2（单机偶发不 halt、多机同败=强信号）。
	DaemonUpgradeHaltThreshold int

	StorageBucketAlias    string
	StorageInternalAddr   string
	StorageInternalOrigin string

	StorageHistoryImportEnabled bool

	// BootstrapToken 可选：启动时预置的一枚 per-machine token（便于本地 / 测试拉起 daemon）。
	// 生产应通过 onboard API 签发并落库，不依赖此项。
	BootstrapToken   string
	BootstrapMachine string

	// DevAllowAnyOrigin 仅 !prod 时可开：放开 web Origin 校验（本地调试）。生产强制忽略。
	DevAllowAnyOrigin bool

	// DevAllowNoWebAuth 仅 !prod 且未配 AccountJWKSURL 时可开：web 接入不验 account JWT，
	// actor 退回 X-Kite-User header（本地 / 测试逃生）。生产强制关闭。
	DevAllowNoWebAuth bool

	// DBDSN 是会话历史 / 审计持久层（MySQL）连接串。
	// 例如 user:password@tcp(db.example.com:3306)/kite_dev?charset=utf8mb4&parseTime=true&loc=UTC。
	// **从 env 注入，禁硬编码**（红线）。空 → relay 退回内存实现（会话/审计不持久，重启即丢）。
	//
	// `loc=UTC`，不是 `loc=Local`：relay 一律写 UTC、
	// 一律回带 Z 的 ISO 时刻，时区呈现全部归前端（服务端没有账号时区这个概念）。
	// `loc=Local` 会让**存进去的字节取决于 relay 那一侧的时区**——今天靠「scratch 镜像
	// 不带 tzdata、time.Local 回落 UTC」兜着，那是一层碰巧成立的保护：
	// 换个基础镜像、或哪天为别的原因装上 tzdata 并设了 TZ，历史时间戳会整体平移，
	// 而代码门、视觉门、真机门验的都不是「同一行数据换个时区读出来还是不是同一个瞬时」。
	DBDSN string

	// ── DB 连接池──
	// 此前 sql.Open 后从未设池参数 → Go 默认 MaxIdleConns=2，生产实测 relay→RDS 2 ESTAB/24 TIME-WAIT、
	// 20s 新建 31 条连接：每次查询白付 TCP+MySQL 认证握手，在每帧调 authz 的 PTY 热路径上被观众数放大成
	// 转发停摆。DSN 指向**生态共享 RDS**，MaxOpen 过大会挤占其它服务的 max_connections，
	// 故默认保守；各项 ≤0 = 不设该项、沿用 database/sql 默认。
	DBMaxOpenConns    int
	DBMaxIdleConns    int
	DBConnMaxLifetime time.Duration
	DBConnMaxIdleTime time.Duration

	// AuthzCacheTTL 是 authn owner/scope 的 L1 进程内缓存 TTL。
	// PTY 热路径每帧 × 观众数 × 3 次 OwnerOf 全打 MySQL 会拖停 daemonReadLoop（生产实测：
	// Recv-Q 积压 1.4MB、读速率 6.8KB/s，而 CPU idle 65% —— 卡在等 DB 而非算力）。
	// 写路径在缓存层主动失效，本 TTL 只兜底「绕过本实例的外部改动」（直接改 DB / 未来多实例），
	// 故取短。**0 = 关闭缓存**（逃生阀，退回每次穿透）。
	AuthzCacheTTL time.Duration

	// MetricsToken 可选：/metrics 端点的 bearer token。
	// 空 → /metrics 公开可读（仅聚合数字、无租户明细，与 healthz/readyz 同级）；非空 → 要求
	// `Authorization: Bearer <token>` 命中才放行，收紧暴露面。**从 env 注入，禁硬编码 token**（红线）。
	MetricsToken string

	// ── 保留期裁剪──
	// 共享 RDS 长跑膨胀，relay 进程内起定期 goroutine 裁剪超期审计 / 事件（不依赖 RDS EVENT 调度）。
	// 天数是「有默认的可调参数」（非硬编码业务域名类配置，红线不涉），env 可覆盖。<=0 表示关闭该项裁剪。
	// AuditRetentionDays 审计流水保留天数（默认 90 天）；超期 audit_log 行被分批删。
	AuditRetentionDays int
	// EventRetentionDays 已结束会话事件流保留天数（默认 30 天）；只裁已 Done 会话、不动在跑会话。
	EventRetentionDays int
	// RetentionSweepInterval 裁剪 goroutine 周期（默认 6h）；<=0 关闭裁剪 goroutine。
	RetentionSweepInterval time.Duration

	// ── enroll/onboard/blob 限流──
	// relay = RCE 边界，三个写端点须 per-actor 限速防滥用（批量铸 token / 灌 blob 打满内存）。
	// 速率参数有合理默认（别误伤批量装机），env 可覆盖。各 limit<=0 表示该端点不限流（逃生）。
	// EnrollRatePerMin enroll/onboard 每分钟允许次数（按 actor / IP 维度，默认 30）。
	EnrollRatePerMin int
	// EnrollBurst enroll/onboard 突发桶容量（默认 10）。
	EnrollBurst int
	// BlobRatePerMin blob 上传每分钟允许次数（按 actor 维度，默认 60）。
	BlobRatePerMin int
	// BlobBurst blob 上传突发桶容量（默认 20）。
	BlobBurst int
	// BlobActorWindowBytes 单 actor 滑动窗口内 blob 暂存总字节上限（默认 64MB，与 maxBlobBytes 单张
	// 上限互补防 4MB×N 打满内存）；<=0 关闭字节配额。
	BlobActorWindowBytes int64
	// PresignedFileRatePerMin / Burst 是 OSS 直传逻辑传输的独立 per-owner 次数桶。
	// 默认 60 次/分钟、突发 20；perMin<=0 关闭。直传字节不占 relay blob 窗口。
	PresignedFileRatePerMin int
	PresignedFileBurst      int

	// ── 会话归档──
	// SessionArchiveEnable 是否启用会话归档收档端点（默认 true）；关时 POST /v1/sessions/archive 返 403、
	// 不落 OSS / 不写索引（与 daemon 侧开关双闸，任一关即不归档）。
	SessionArchiveEnable bool
	ConvStoreOff         bool
	// HistoryBackfillEnable 是否让旧归档补算会话记录（默认 true）；
	// KITE_RELAY_HISTORY_BACKFILL=0 可关。关掉只停后台补算，不影响新记录。
	HistoryBackfillEnable bool
	// ArchivedSessionBackfillTasks names the actions eligible for archived session row backfill.
	ArchivedSessionBackfillTasks []string
	// SessionArchiveLocalDir 本地文件后端目录：未配 OSS 凭据时落本地，供全链路自验（AC-4/AC-7）。
	// 空 + 无 OSS 凭据 → Noop 后端（链路通但不持久）。OSS 凭据齐全时优先 OSS、忽略本字段。
	SessionArchiveLocalDir string
	// 对象存储客户端读取 endpoint、bucket、ak 和 sk，配置齐全时启用对象存储后端、
	// 否则回落 local/Noop。CustomDomain 可选（配齐则读类签名走它，须勾「允许空 Referer」防 503）。
	OSSEndpoint     string
	OSSBucket       string
	OSSAccessKeyID  string
	OSSAccessSecret string
	OSSCustomDomain string

	// SessionStartPerMinute 是账号级起会话频率上限（每分钟最多 N 个，所有档位适用）；非正数退回默认。
	SessionStartPerMinute int
	// ZombieTokenGrace 僵尸 machine token 回收宽限期（默认 30 天）；<=0 关闭回收。按已装服务给出的节奏回收：
	// 领了 token 但从未进入活跃机群（registry 无该 id）、且签发超过此宽限的机器，标 revoked 释放配额。
	// 修复 daemon 重装换 machine_id / E2E 残留产生的孤儿 token 永久占名额（见 token_gc.go reclaimZombieTokens）。
	ZombieTokenGrace time.Duration

	// ── 机器分享──
	// WebAppBaseURL 是网页控制台对外基址，例如 https://kite.example.com，用于拼接邀请链接
	// `<base>/invite/<token>`。**从 env 注入，禁硬编码**；空 → 邀请链接回相对路径（前端自拼源）。
	WebAppBaseURL       string
	mcpServicesOff      bool
	opsOff              bool
	mcpMachineEgress    string
	mcpPrivateUpstreams map[string]bool
	mcpPrivateAllowlist []netip.Prefix
	// DevicePairBaseURL optionally routes device QR links through the public site.
	DevicePairBaseURL string
	// MailFetchStaleAfter：邮箱收信「偶发失败」容忍多久才算「收信异常」（默认 30 分钟，汇流 UXP · MX #1）。
	// 邮件应用一轮收信失败就记一次 error（含 Gmail IMAP 偶发超时）；它自己会退避重试，大多几分钟内恢复。
	// 只有失败类型不是「临时性」（如授权失效），或距上次成功已超过这个时长，邮件页才挂「收信异常」，
	// 否则只轻提示「正在自动重试」。30 分钟约是邮件应用退避重试几轮的时长，也是新邮件晚到用户才会在意的量级。
	MailFetchStaleAfter time.Duration

	// ── 调试隧道──
	//
	// TunnelDomain 是隧道子域的承载域。例如配置 debug.example.com 后，隧道地址形如
	// kite-debug-<id>.debug.example.com。该值由环境变量提供，留空时关闭隧道，
	// API 如实回 tunnel.unconfigured，而不是签发一个打不开的地址。
	//
	// 隧道必须是承载域的一级子域。通配证书 *.debug.example.com 只覆盖一层，更深的层级会证书失配。
	ShotURL                              string
	ShotProxyListen                      string
	TunnelDomain                         string
	TunnelMode, TunnelHost, TunnelScheme string
	TunnelPorts                          tunnelPortRange
	TunnelPortsPerMember                 int
	// TunnelTTL 是一条隧道的有效期，到期自动关（默认 2h）。
	TunnelTTL time.Duration
	// TunnelSweepInterval 是到期隧道的清扫周期（默认 30s）；<=0 关掉该 goroutine。
	TunnelSweepInterval time.Duration
	// TunnelBlockedPorts 是在「非特权端口」之外还要额外拦掉的端口集合（env 逗号分隔）。
	// 特权端口（<1024）恒拒，不需要写进来。
	TunnelBlockedPorts map[int]bool
	// DebugAskAckWait 是 agent 申请后等在线网页回执的窗口；0 = 默认 2 秒。测试里调短。
	DebugAskAckWait time.Duration

	// ShareInviteTTL 邀请链接有效期（默认 7d，走配置）。
	ShareInviteTTL time.Duration
	// ShareExpirySweepInterval 分享对账 sweeper 周期（默认 10m）：到期 grant 标 expired + 断连、会员耦合
	// suspend/resume（仿归档 sweeper）。<=0 关闭该 goroutine。
	ShareExpirySweepInterval time.Duration
	// SharePendingCap 单分享者 pending 邀请封顶（默认 50，防垃圾农场）；<=0 不封顶。
	SharePendingCap int
	// 分享发起端点 per-actor 限流（付费门控 + 去重 + 限频三防线之一）。各 <=0 关闭该道。
	ShareRatePerMin int // 发起分享 / 重发邀请每分钟允许次数（按 actor，默认 20）
	ShareBurst      int // 突发桶容量（默认 8）

	// ── 站内信 / 通知中心──
	// AdminAccounts 是运营 admin 的 account id 白名单（逗号分隔；POST /v1/admin/announcements、
	// /v1/admin/notifications 鉴权阈值）。**运行时数据、禁硬编码**（红线）。空 → 仅 dev 逃生身份（!prod）可发。
	AdminAccounts []string
	// TeamPOVOperators are account subjects that receive and manage team POV applications.
	TeamPOVOperators []string
	// NotifyReadRetentionDays 已读通知保留天数（默认 90）：read_at 早于此即被留存 job 物删。
	NotifyReadRetentionDays int
	// NotifyUnreadRetentionDays 未读通知保留天数（默认 180）：created_at 早于此（仍未读）即被物删（避无限堆积）。
	NotifyUnreadRetentionDays int
	// NotifyRetentionSweepInterval 通知留存裁剪周期（默认 12h）；<=0 关闭裁剪 goroutine。
	NotifyRetentionSweepInterval time.Duration

	// ── 三级等保核心（全 env 注入，密钥不入库 / 不入日志 / 不硬编码）──
	// EncryptionKey 敏感数据加密密钥（E4，KITE_RELAY_ENCRYPTION_KEY，base64(32B)，AES-256-GCM；prod+DB 必填）。
	EncryptionKey string
	// SecretHMACKey 确定性查找 pepper（E4，KITE_RELAY_SECRET_HMAC_KEY，base64(32B)；与 enc 钥物理分离；prod+DB 必填）。
	SecretHMACKey string
	// AuditHMACKey 审计哈希链 HMAC 密钥（E12，KITE_RELAY_AUDIT_HMAC_KEY，base64(32B)；独立于查找钥；prod+DB 必填）。
	AuditHMACKey string

	// OpPasswordRequired 高危动作是否强制操作密码二次确认（，
	// KITE_RELAY_OP_PASSWORD_REQUIRED，prod 默认 true / dev false）。false → requireOpPassword 恒放行。
	OpPasswordRequired bool
	// OpPasswordTTL 操作密码放行 grant 有效期（KITE_RELAY_OP_PASSWORD_TTL，默认 5m）。
	OpPasswordTTL time.Duration

	// DemoActors 是 KITE_RELAY_DEMO_ACTORS 中用逗号分隔的演示账号 sub 白名单。
	// 命中即启用 R6 演示守门（demo.go）：只读+可聊，拒 shell/机器变更/文件写等高危面。空 = 无演示租户。
	DemoActors []string
	// DeviceConfirmCards 是 KITE_DEVICE_CONFIRM_CARDS：应用里可以直接同意的卡类（ps,mr,mg,sc,rlc,rlr,en）。
	DeviceConfirmCards []string

	// ConnectApps 生态互联应用登记表（KITE_RELAY_CONNECT_APPS，JSON 数组；空 = 本部署未开生态互联）。
	// 未登记的 appId 一律拒绝——否则任意站点都能把用户导到云鸢授权页冒充生态应用。
	// 形状与语义；红线：禁硬编码进源码。
	ConnectApps ext.ConnectionRegistry

	// WebVersion / WebMinVersion 是线上网页的当前版本与最低兼容版本（KITE_RELAY_WEB_VERSION /
	// KITE_RELAY_WEB_MIN_VERSION，形如；发布流程写入）。
	// 网页连接建立时经 web.version 帧下发；已打开的旧标签页据此提示刷新。空 = 不下发、网页不提示。
	ReleaseGateFile string
	WebVersion      string
	WebMinVersion   string

	release releaseSettings

	// AuthzOnceTTL 授权中心「允许这次」一次性 grant 存活窗口（
	// KITE_RELAY_AUTHZ_ONCE_TTL，默认 5m）：批准一个待授权事件后装的单次消费 grant TTL，agent 重试即消费。
	AuthzOnceTTL time.Duration
	// RemoteParkWindow 跨机撞授权门后 park 等审批窗口（KITE_RELAY_REMOTE_PARK_WINDOW，
	// 默认 defaultRemoteParkWindow=90s）：撞门挂起本次请求最多此时长等用户批准，超时回可重试。接 env 便于运维
	// 按各家 agent 的 MCP 工具调用超时对齐（须 < daemon remoteApprovalBudget 以保 daemon 收到终态回执）。
	RemoteParkWindow time.Duration

	// AuthLockoutThreshold 失败 N 次锁定阈值（E6，KITE_RELAY_AUTH_LOCKOUT_THRESHOLD，默认 5；<=0 关闭）。
	AuthLockoutThreshold int
	// AuthLockoutWindow 失败累计窗口（E6，KITE_RELAY_AUTH_LOCKOUT_WINDOW，默认 15m）。
	AuthLockoutWindow time.Duration
	// AuthLockoutCooldown 锁定冷却时长（E6，KITE_RELAY_AUTH_LOCKOUT_COOLDOWN，默认 15m）。
	AuthLockoutCooldown time.Duration

	// 三权分立（E7）：系统 / 审计 / 安全管理员分账户白名单（CSV）。同一 account 不应同时在三表（启动 warn）。
	SystemAdmins   []string // KITE_RELAY_SYSTEM_ADMINS（兼容既有 AdminAccounts，二者并集）
	AuditAdmins    []string // KITE_RELAY_AUDIT_ADMINS（审计查询 / 导出 / 链校验）
	SecurityAdmins []string // KITE_RELAY_SECURITY_ADMINS（step-up 策略 / 锁定阈值 / 密钥轮换等安全配置）

	// ── 审计告警 + 上传白名单（全 env 注入，webhook / 名单禁硬编码）──
	// AuditAlertKinds E11 触发告警的高信号 kind 集（CSV，KITE_RELAY_AUDIT_ALERT_KINDS）；空 → 内置默认集
	// （machine.remove / token.revoke / daemon.upgrade / shell.open / auth.lockout / role.denied / entitlement.denied）。
	AuditAlertKinds []string
	// AuditAlertWebhook E11 告警 webhook URL（KITE_RELAY_AUDIT_ALERT_WEBHOOK）；空 → zap.Warn 兜底（不外发）。
	// **从 env 注入，禁硬编码 URL**（红线）。命中高信号 kind 时异步 POST、失败仅 warn 不阻断主流程。
	AuditAlertWebhook string
	// UploadVoiceMIME E14 语音上传 MIME 白名单（CSV，KITE_RELAY_UPLOAD_VOICE_MIME）；默认 audio/webm,ogg,mp4,wav。
	UploadVoiceMIME []string
	// UploadVoiceMaxBytes E14 语音上传大小上限（KITE_RELAY_UPLOAD_VOICE_MAX_BYTES，默认 8MB）。
	UploadVoiceMaxBytes int64
	// HSTSMaxAge HSTS max-age 秒（E3，KITE_RELAY_HSTS_MAX_AGE，dev 默认 0 关 / prod 配）；>0 时写 Strict-Transport-Security。
	HSTSMaxAge int
	// HSTSManagedByProxy 表示受信任 TLS 终止代理统一写 HSTS（KITE_RELAY_HSTS_MANAGED_BY_PROXY）。
	// true 时 relay 不写头，避免 nginx + 应用重复；公网回读仍是发布硬门，不能只凭此开关宣称生效。
	HSTSManagedByProxy bool
	// TLSProfile 国密预留位（E3，KITE_RELAY_TLS_PROFILE，standard|gm，默认 standard）；本 plan 仅声明、实切属 M6 密评。
	TLSProfile string
	// TrustedProxies 信任的反代 CIDR / IP 列表（KITE_RELAY_TRUSTED_PROXIES，CSV）。空 → 信任 none：
	// gin ClientIP 退化为 RemoteAddr（= nginx 回环 IP，不可伪造），不采信客户端 X-Forwarded-For（防伪造审计 source_ip /
	// 绕过或滥用失败锁定）。配了则只信这些 hop（如 nginx 容器网段）解析真客户端 IP。**禁硬编码、env 注入**（红线）。
	TrustedProxies []string

	// ── 语音 ASR（单向听写，仿 blob 旁路）──
	// ASRProvider 选供应商：noop（默认，未配 → /v1/asr 返 503 诚实降级）/ stub（dev/测试，返确定性占位
	// 文本供 curl 自验全链路）/ whisper-self（OpenAI 兼容 /audio/transcriptions）/ aibroker。aliyun/xfyun/tencent 不再支持，启动即报错。
	ASRProvider string
	// ASREndpoint ASR 服务地址（whisper-self 用，如 http://whisper:9000）。空 → 该 provider 不可用。
	ASREndpoint string
	// ASRModel 模型名（whisper-self 的 model 字段，如 whisper-1 / large-v3）。
	ASRModel string
	// ASR 凭据（whisper bearer）。
	// **运行时凭证、禁硬编码、环境注入**；与发布凭证物理分离（独立 .env，不入仓）。
	ASRAccessKey string
	// ASRLang 默认识别语种（请求未带 lang 时用，默认 "zh"）。
	ASRLang string
	// ASRRetainAudio 是否保留上传音频（默认 false）：false → 转写后即丢、绝不入库（红线，design-spec）；
	// true → 仅在合规留证场景由运维显式开（音频写 ASRAudioDir，best-effort）。转写文本无论开关都可入审计。
	ASRRetainAudio bool
	// ASRAudioDir 留音频目录（仅 ASRRetainAudio=true 生效）；空 → 即便 retain=true 也不落盘（无处可写 → 仍丢，诚实）。
	ASRAudioDir string
	// ASRMaxAudioBytes 单次上传音频上限（默认 8MB；一分钟 opus 远小于此，mp4/webm 留余量）。MaxBytesReader 据此 413。
	ASRMaxAudioBytes int64
	// ASR 写端点 per-actor 限流（relay = RCE 边界 + 调外部 ASR 有成本，防灌）。各 <=0 关闭该道。
	ASRRatePerMin int // 每分钟允许次数（按 actor，默认 20）
	ASRBurst      int // 突发桶容量（默认 8）

	// ── ai-broker 语音 ASR（ASRProvider=aibroker 时用）──
	// AIBrokerBaseURL 是 ASR broker 的内网基址，例如 http://broker.example.com:8000。
	// 空 → aibroker-asr provider 回落 noop（/v1/asr 返 503 诚实降级）。红线：env 注入不硬编码。
	AIBrokerBaseURL string
	// AIBrokerProduct 是 broker 请求头中的计费和审计产品名。默认为 kite，空值会被 broker 拒绝。
	AIBrokerProduct string
	// AIBrokerFeature 是 broker 请求头中的计费和审计维度，采用 <domain>:<action> 格式，默认为 voice:asr。
	AIBrokerFeature string

	// ── 桌面语音助手设备问答由账号服务平台回答（K5；约定 CONTRACT-VOICE-OBO）──
	// 默认全空 = 关：问答仍只交给电脑上的语音助手设备。地址走内网；私钥由主持在发布时生成与下发，成员不接触；
	// VoiceClientKey 是 Ed25519 私钥（PKCS#8 PEM 正文，或装着它的私有文件路径）。
}

func (cfg *Config) ASRConfig() ext.ASRConfig {
	return ext.ASRConfig{
		Provider:      cfg.ASRProvider,
		Endpoint:      cfg.ASREndpoint,
		Model:         cfg.ASRModel,
		AccessKey:     cfg.ASRAccessKey,
		BrokerURL:     cfg.AIBrokerBaseURL,
		BrokerProduct: cfg.AIBrokerProduct,
		BrokerFeature: cfg.AIBrokerFeature,
		RatePerMinute: cfg.ASRRatePerMin,
		Burst:         cfg.ASRBurst,
		MaxAudioBytes: cfg.ASRMaxAudioBytes,
		Language:      cfg.ASRLang,
		RetainAudio:   cfg.ASRRetainAudio,
		AudioDir:      cfg.ASRAudioDir,
	}
}

func (c *Config) IsProd() bool {
	return strings.EqualFold(strings.TrimSpace(c.Env), "prod")
}

func warnRetiredActionUsageConfig(log *zap.Logger) {
	// This name is only checked for a migration warning and is not a supported config key.
	const retiredTelemetryEnv = "KITE_RELAY_ACTION_USAGE_TELEMETRY"
	if _, set := os.LookupEnv(retiredTelemetryEnv); set {
		log.Warn("relay: " + retiredTelemetryEnv + " 已停用，改用 KITE_RELAY_ACTION_USAGE_SUMMARY")
	}
}

// LoadConfig 从环境变量构建 Config 并做生产硬门校验。edition 由组合根在此之前定下（relayEdition），
// 生产必填项里只属于某一版的那几项按它的能力判断。
// daemonMinVersionFloor is the lowest value KITE_RELAY_DAEMON_MIN_VERSION may take: the
// first release whose daemons announce wire.CapUpgradeStateInHeartbeat and report install
// state in every heartbeat. The update executor no longer keeps the wait that older daemons
// needed (holding the update while a conversation was active); retiring that wait is only
// safe because every admitted daemon is at least this release.
const daemonMinVersionFloor = "v0.49.0"

// loadInstallPublicKey reads the key a site that builds the computer programs itself
// signs them with. A file that cannot be used stops the relay rather than falling back
// to the built-in key.
func loadInstallPublicKey(path string) (ed25519.PublicKey, error) {
	if path = strings.TrimSpace(path); path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	var key ed25519.PublicKey
	if err == nil {
		key, err = release.ParsePublicKeyPEM(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("KITE_RELAY_INSTALL_PUBLIC_KEY_FILE %q must be a readable Ed25519 public key in PEM form: %w", path, err)
	}
	return key, nil
}

func LoadConfig(edition ext.Edition) (*Config, error) {
	// Retired names must fail before any other startup validation, including when
	// the replacement is also configured. Never echo configuration values.
	for _, suffix := range []string{"REQUIRED", "TTL"} {
		old := "KITE_RELAY_STEPUP_" + suffix
		if os.Getenv(old) != "" {
			return nil, fmt.Errorf("%s is retired; rename it to KITE_RELAY_OP_PASSWORD_%s", old, suffix)
		}
	}
	relayEnv := env("KITE_RELAY_ENV", "")
	// 领队调用的基准预算可由运维覆盖。它按思考深度伸缩，
	// leadTimeoutForEffort；这里只调基准，各档的相对关系不变。生产上撞到「深思被砍在半途」
	// 时要能当场放宽，而不是等一次发版——2026-08-22 那次就是因为它写死在代码里，改不了。
	if base := envDuration("KITE_RELAY_LEAD_TIMEOUT_BASE", headlessLeadTimeout); base > 0 {
		headlessLeadTimeout = base
	}
	cfg := &Config{
		groupObjects: objectStorageConfig{
			localDir:   env("KITE_RELAY_OBJECT_LOCAL_DIR", ""),
			endpoint:   env("KITE_RELAY_OBJECT_S3_ENDPOINT", ""),
			bucket:     env("KITE_RELAY_OBJECT_S3_BUCKET", ""),
			region:     env("KITE_RELAY_OBJECT_S3_REGION", ""),
			accessKey:  env("KITE_RELAY_OBJECT_S3_ACCESS_KEY_ID", ""),
			secret:     env("KITE_RELAY_OBJECT_S3_SECRET_ACCESS_KEY", ""),
			secretFile: env("KITE_RELAY_OBJECT_S3_SECRET_ACCESS_KEY_FILE", ""),
			pathStyle:  envBool("KITE_RELAY_OBJECT_S3_PATH_STYLE", false),
		},
		Edition:                    edition.Name,
		DSHContainersEnabled:       envBool("KITE_RELAY_DSH_CONTAINERS", true),
		ContainerPowerDisabled:     !envBool("KITE_RELAY_CONTAINER_POWER", true),
		ContainerAIBaseURL:         strings.TrimSpace(env("KITE_RELAY_CONTAINER_AI_BASE_URL", "")),
		ECIRAMRole:                 strings.TrimSpace(env("KITE_RELAY_ECI_RAM_ROLE", "")),
		ECIAPIEndpoints:            parseECIEndpoints(env("KITE_RELAY_ECI_API_ENDPOINTS", "")),
		ECIACRInstanceID:           strings.TrimSpace(env("KITE_RELAY_ECI_ACR_INSTANCE_ID", "")),
		ContainerRegistry:          strings.TrimSpace(env("KITE_RELAY_CONTAINER_REGISTRY", "")),
		ContainerImages:            parseContainerImages(env("KITE_RELAY_CONTAINER_IMAGES", "")),
		CreatorUploadHosts:         splitCSV(env("LUMI_UPLOAD_HOSTS", "")),
		CreatorOwnEnabled:          envBool("KITE_RELAY_CREATE_OWN_ENABLED", false),
		CreatorRegion:              strings.TrimSpace(env("KITE_RELAY_REGION", "cn")),
		ECIRegion:                  strings.TrimSpace(env("KITE_RELAY_ECI_REGION", "cn-hangzhou")),
		ECIEgress:                  strings.TrimSpace(env("KITE_RELAY_ECI_EGRESS", "eip")),
		ECISecurityGroupID:         strings.TrimSpace(env("KITE_RELAY_ECI_SECURITY_GROUP_ID", "")),
		ECIVSwitchIDs:              splitCSV(env("KITE_RELAY_ECI_VSWITCH_IDS", "")),
		HostedRunInputHosts:        splitCSV(env("KITE_RELAY_HOSTED_RUN_INPUT_HOSTS", "")),
		HostedRunClients:           splitCSV(env("KITE_RELAY_HOSTED_RUN_CLIENTS", "")),
		ContainerPricePoints:       envInt("KITE_RELAY_CONTAINER_PRICE_POINTS", 2),
		CloudServersEnabled:        envBool("KITE_RELAY_CLOUD_SERVERS", true),
		SSHEgressCIDRs:             env("KITE_RELAY_SSH_EGRESS_CIDRS", ""),
		Inf:                        loadInfConfig(),
		Env:                        relayEnv,
		Addr:                       env("KITE_RELAY_ADDR", "0.0.0.0:8789"),
		WebOrigins:                 splitCSV(env("KITE_RELAY_WEB_ORIGINS", "")),
		KnowledgeBodyHosts:         splitCSV(env("KITE_RELAY_KNOWLEDGE_BODY_HOSTS", "")),
		DeviceConfirmCards:         splitCSV(env("KITE_DEVICE_CONFIRM_CARDS", "")),
		ModelStopCodexTransientMax: envInt("KITE_RELAY_MODEL_STOP_CODEX_TRANSIENT_MAX", 1),
		ModelStopRetryBase:         envDuration("KITE_RELAY_MODEL_STOP_RETRY_BASE", time.Minute),
		ModelStopRetryMaxDelay:     envDuration("KITE_RELAY_MODEL_STOP_RETRY_MAX_DELAY", 10*time.Minute),
		ModelStopWatchedWindow:     envDuration("KITE_RELAY_MODEL_STOP_WATCHED_WINDOW", 15*time.Minute),
		ModelStopBreakerWindow:     envDuration("KITE_RELAY_MODEL_STOP_BREAKER_WINDOW", 30*time.Minute),
		ModelStopBreakerThreshold:  envInt("KITE_RELAY_MODEL_STOP_BREAKER_THRESHOLD", 2),
		ModelStopBreakerCooldown:   envDuration("KITE_RELAY_MODEL_STOP_BREAKER_COOLDOWN", 30*time.Minute),
		HeartbeatTimeout:           envDuration("KITE_RELAY_HEARTBEAT_TIMEOUT", 45*time.Second),
		SuspendTTL:                 envDuration("KITE_RELAY_SESSION_SUSPEND_TTL", 30*time.Minute),
		LaneReconnectGrace:         envDuration("KITE_RELAY_LANE_RECONNECT_GRACE", 10*time.Minute),
		DebugProbeTimeout:          envDuration("KITE_RELAY_DEBUG_PROBE_TIMEOUT", 20*time.Second),
		DebugProbeGrace:            envDuration("KITE_RELAY_DEBUG_PROBE_GRACE", 60*time.Second),
		DebugProbeFailures:         envInt("KITE_RELAY_DEBUG_PROBE_FAILURES", 3),
		InstallBaseURL:             strings.TrimRight(env("KITE_RELAY_INSTALL_BASE_URL", ""), "/"),
		DefaultLocale:              string(teamDeploymentLocale(env("KITE_RELAY_DEFAULT_LOCALE", ""))),
		DaemonReleaseBase:          strings.TrimRight(env("KITE_RELAY_DAEMON_RELEASE_BASE", ""), "/"),
		DaemonVersion:              strings.TrimSpace(env("KITE_RELAY_DAEMON_VERSION", "")),
		DaemonManualVersion:        strings.TrimSpace(env("KITE_RELAY_DAEMON_MANUAL_VERSION", "")),
		DaemonMinVersion:           strings.TrimSpace(env("KITE_RELAY_DAEMON_MIN_VERSION", "")),
		DaemonAutoupdate:           envBool("KITE_RELAY_DAEMON_AUTOUPDATE", false),
		UpdateDelta:                envBool("KITE_RELAY_UPDATE_DELTA", true),
		AgentStore:                 envBool("KITE_RELAY_AGENT_STORE", true),
		MachineEnrollTickets:       envBool("KITE_RELAY_MACHINE_ENROLL_TICKETS", true),
		ReleaseMaintenance:         envBool("KITE_RELAY_RELEASE_MAINTENANCE", false),

		WSCompression:   envBool("KITE_RELAY_WS_COMPRESSION", true),
		FleetDelta:      envBool("KITE_RELAY_FLEET_DELTA", true),
		TermInflightMax: envInt("KITE_RELAY_TERM_INFLIGHT_MAX", 48*1024),

		DaemonUpgradeHaltThreshold: envInt("KITE_RELAY_DAEMON_UPGRADE_HALT_THRESHOLD", 2),
		StorageBucketAlias:         env("KITE_RELAY_STORAGE_BUCKET_ALIAS", "private"),
		StorageInternalAddr:        env("KITE_RELAY_STORAGE_INTERNAL_ADDR", ""),
		StorageInternalOrigin:      env("KITE_RELAY_STORAGE_INTERNAL_ORIGIN", ""),
		BootstrapToken:             env("KITE_RELAY_BOOTSTRAP_TOKEN", ""),
		BootstrapMachine:           env("KITE_RELAY_BOOTSTRAP_MACHINE", ""),
		DevAllowAnyOrigin:          envBool("KITE_RELAY_DEV_ALLOW_ANY_ORIGIN", false),
		DevAllowNoWebAuth:          envBool("KITE_RELAY_DEV_ALLOW_NO_WEB_AUTH", false),
		DBDSN:                      strings.TrimSpace(env("KITE_RELAY_DB_DSN", "")),
		DBMaxOpenConns:             envInt("KITE_RELAY_DB_MAX_OPEN_CONNS", DefaultDBPool().MaxOpenConns),
		DBMaxIdleConns:             envInt("KITE_RELAY_DB_MAX_IDLE_CONNS", DefaultDBPool().MaxIdleConns),
		DBConnMaxLifetime:          envDuration("KITE_RELAY_DB_CONN_MAX_LIFETIME", DefaultDBPool().ConnMaxLifetime),
		DBConnMaxIdleTime:          envDuration("KITE_RELAY_DB_CONN_MAX_IDLE_TIME", DefaultDBPool().ConnMaxIdleTime),
		AuthzCacheTTL:              envDuration("KITE_RELAY_AUTHZ_CACHE_TTL", 5*time.Second),
		MetricsToken:               strings.TrimSpace(env("INTERNAL_METRICS_TOKEN", "")),

		// 审计保留默认 90→180（等保 ≥180 天）；与归档档期解耦（runRetentionSweeper 只裁 audit_log）。
		AuditRetentionDays:     envInt("KITE_RELAY_AUDIT_RETENTION_DAYS", 180),
		EventRetentionDays:     envInt("KITE_RELAY_EVENT_RETENTION_DAYS", 30),
		RetentionSweepInterval: envDuration("KITE_RELAY_RETENTION_SWEEP_INTERVAL", 6*time.Hour),

		EnrollRatePerMin:        envInt("KITE_RELAY_ENROLL_RATE_PER_MIN", 30),
		EnrollBurst:             envInt("KITE_RELAY_ENROLL_BURST", 10),
		BlobRatePerMin:          envInt("KITE_RELAY_BLOB_RATE_PER_MIN", 60),
		BlobBurst:               envInt("KITE_RELAY_BLOB_BURST", 20),
		BlobActorWindowBytes:    envInt64("KITE_RELAY_BLOB_ACTOR_WINDOW_BYTES", 64<<20),
		PresignedFileRatePerMin: envInt("KITE_RELAY_PRESIGNED_FILE_RATE_PER_MIN", 60),
		PresignedFileBurst:      envInt("KITE_RELAY_PRESIGNED_FILE_BURST", 20),

		SessionArchiveEnable:   envBool("KITE_RELAY_SESSION_ARCHIVE_ENABLE", true),
		ConvStoreOff:           strings.EqualFold(strings.TrimSpace(env("KITE_RELAY_CONV_STORE", "")), "off"),
		HistoryBackfillEnable:  envBool("KITE_RELAY_HISTORY_BACKFILL", true),
		SessionArchiveLocalDir: strings.TrimSpace(env("KITE_RELAY_SESSION_ARCHIVE_LOCAL_DIR", "")),
		OSSEndpoint:            strings.TrimSpace(env("LUMENLAN_OSS_ENDPOINT", "")),
		OSSBucket:              strings.TrimSpace(env("LUMENLAN_OSS_BUCKET", "")),
		OSSAccessKeyID:         strings.TrimSpace(env("LUMENLAN_OSS_ACCESS_KEY_ID", "")),
		OSSAccessSecret:        strings.TrimSpace(env("LUMENLAN_OSS_ACCESS_KEY_SECRET", "")),
		OSSCustomDomain:        strings.TrimSpace(env("LUMENLAN_OSS_CUSTOM_DOMAIN", "")),

		ArchivedSessionBackfillTasks: splitCSV(env("KITE_RELAY_ARCHIVED_SESSION_BACKFILL_TASKS", "")),

		SessionStartPerMinute: envInt("KITE_RELAY_SESSION_START_PER_MINUTE", sessionStartPerMinuteDefault),

		ZombieTokenGrace: envDuration("KITE_RELAY_ZOMBIE_TOKEN_GRACE", 30*24*time.Hour),

		WebAppBaseURL:            strings.TrimRight(strings.TrimSpace(env("KITE_RELAY_WEB_APP_BASE_URL", "")), "/"),
		DevicePairBaseURL:        strings.TrimRight(env("KITE_RELAY_DEVICE_PAIR_BASE_URL", ""), "/"),
		ShotURL:                  strings.TrimSpace(env("KITE_RELAY_SHOT_URL", "")),
		ShotProxyListen:          strings.TrimSpace(env("KITE_RELAY_SHOT_PROXY_LISTEN", "")),
		TunnelDomain:             strings.Trim(strings.TrimSpace(env("KITE_RELAY_TUNNEL_DOMAIN", "")), "."),
		MailFetchStaleAfter:      envDuration("KITE_RELAY_MAIL_FETCH_STALE_AFTER", defaultMailFetchStaleAfter),
		TunnelTTL:                envDuration("KITE_RELAY_TUNNEL_TTL", 2*time.Hour),
		TunnelSweepInterval:      envDuration("KITE_RELAY_TUNNEL_SWEEP_INTERVAL", 30*time.Second),
		TunnelBlockedPorts:       parsePortSet(env("KITE_RELAY_TUNNEL_BLOCKED_PORTS", "")),
		ShareInviteTTL:           envDuration("KITE_RELAY_SHARE_INVITE_TTL", 7*24*time.Hour),
		ShareExpirySweepInterval: envDuration("KITE_RELAY_SHARE_EXPIRY_SWEEP_INTERVAL", 10*time.Minute),
		SharePendingCap:          envInt("KITE_RELAY_SHARE_PENDING_CAP", 50),
		ShareRatePerMin:          envInt("KITE_RELAY_SHARE_RATE_PER_MIN", 20),
		ShareBurst:               envInt("KITE_RELAY_SHARE_BURST", 8),

		AdminAccounts:                splitCSV(env("KITE_RELAY_ADMIN_ACCOUNTS", "")),
		TeamPOVOperators:             splitCSV(env("KITE_TEAM_POV_OPERATORS", "")),
		NotifyReadRetentionDays:      envInt("KITE_RELAY_NOTIFY_READ_RETENTION_DAYS", 90),
		NotifyUnreadRetentionDays:    envInt("KITE_RELAY_NOTIFY_UNREAD_RETENTION_DAYS", 180),
		NotifyRetentionSweepInterval: envDuration("KITE_RELAY_NOTIFY_RETENTION_SWEEP_INTERVAL", 12*time.Hour),

		// ── 三级等保核心──

		// step-up：prod 默认强制、dev 默认不强制（便于本地）。
		//  操作密码门：prod 默认强制、dev 默认关（本地不挡）；grant 有效期默认 5m。
		OpPasswordRequired: envBool("KITE_RELAY_OP_PASSWORD_REQUIRED", strings.EqualFold(strings.TrimSpace(env("KITE_RELAY_ENV", "")), "prod")),
		OpPasswordTTL:      envDuration("KITE_RELAY_OP_PASSWORD_TTL", 5*time.Minute),
		AuthzOnceTTL:       envDuration("KITE_RELAY_AUTHZ_ONCE_TTL", 5*time.Minute),
		RemoteParkWindow:   envDuration("KITE_RELAY_REMOTE_PARK_WINDOW", defaultRemoteParkWindow),
		DemoActors:         splitCSV(env("KITE_RELAY_DEMO_ACTORS", "")),

		AuthLockoutThreshold: envInt("KITE_RELAY_AUTH_LOCKOUT_THRESHOLD", 5),
		AuthLockoutWindow:    envDuration("KITE_RELAY_AUTH_LOCKOUT_WINDOW", 15*time.Minute),
		AuthLockoutCooldown:  envDuration("KITE_RELAY_AUTH_LOCKOUT_COOLDOWN", 15*time.Minute),

		SystemAdmins:   splitCSV(env("KITE_RELAY_SYSTEM_ADMINS", "")),
		AuditAdmins:    splitCSV(env("KITE_RELAY_AUDIT_ADMINS", "")),
		SecurityAdmins: splitCSV(env("KITE_RELAY_SECURITY_ADMINS", "")),

		HSTSMaxAge:         envInt("KITE_RELAY_HSTS_MAX_AGE", 0),
		HSTSManagedByProxy: envBool("KITE_RELAY_HSTS_MANAGED_BY_PROXY", false),
		TLSProfile:         strings.TrimSpace(env("KITE_RELAY_TLS_PROFILE", "standard")),
		TrustedProxies:     splitCSV(env("KITE_RELAY_TRUSTED_PROXIES", "")),

		// ── 审计告警 + 上传白名单──
		AuditAlertKinds:     splitCSV(env("KITE_RELAY_AUDIT_ALERT_KINDS", "")),
		AuditAlertWebhook:   strings.TrimRight(env("KITE_RELAY_AUDIT_ALERT_WEBHOOK", ""), "/"),
		UploadVoiceMIME:     splitCSV(env("KITE_RELAY_UPLOAD_VOICE_MIME", "audio/webm,audio/ogg,audio/mp4,audio/wav")),
		UploadVoiceMaxBytes: envInt64("KITE_RELAY_UPLOAD_VOICE_MAX_BYTES", 8<<20),

		// ── 语音 ASR── 不进 prod 硬门：ASRProvider=noop 是合法的「语音未接入」诚实态，
		// 不该让 relay 起不来；缺配时 /v1/asr 返 503、web 退 Layer0（系统听写）。
		ASRProvider:      strings.TrimSpace(env("KITE_RELAY_ASR_PROVIDER", "noop")),
		ASREndpoint:      strings.TrimRight(env("KITE_RELAY_ASR_ENDPOINT", ""), "/"),
		ASRModel:         strings.TrimSpace(env("KITE_RELAY_ASR_MODEL", "")),
		ASRAccessKey:     strings.TrimSpace(env("KITE_RELAY_ASR_ACCESS_KEY", "")),
		ASRLang:          strings.TrimSpace(env("KITE_RELAY_ASR_LANG", "zh")),
		ASRRetainAudio:   envBool("KITE_RELAY_ASR_RETAIN_AUDIO", false),
		ASRAudioDir:      strings.TrimSpace(env("KITE_RELAY_ASR_AUDIO_DIR", "")),
		ASRMaxAudioBytes: envInt64("KITE_RELAY_ASR_MAX_AUDIO_BYTES", 8<<20),
		ASRRatePerMin:    envInt("KITE_RELAY_ASR_RATE_PER_MIN", 20),
		ASRBurst:         envInt("KITE_RELAY_ASR_BURST", 8),

		// ai-broker 语音 ASR——不进 prod 硬门：缺 base_url 时 aibroker-asr 回落 noop、/v1/asr 503。
		AIBrokerBaseURL: strings.TrimRight(env("KITE_RELAY_AIBROKER_BASE_URL", ""), "/"),
		AIBrokerProduct: strings.TrimSpace(env("KITE_RELAY_AIBROKER_PRODUCT", "kite")),
		AIBrokerFeature: strings.TrimSpace(env("KITE_RELAY_AIBROKER_FEATURE", "voice:asr")),

		StorageHistoryImportEnabled: envBool("KITE_RELAY_STORAGE_HISTORY_IMPORT_ENABLED", false),
	}

	var err error
	if err = loadRelayMCPConfig(cfg, env); err != nil {
		return nil, err
	}
	if cfg.DBDSN, err = applyDBPasswordFile(cfg.DBDSN, env("KITE_RELAY_DB_PASSWORD_FILE", "")); err != nil {
		return nil, err
	}
	for _, secret := range []struct {
		name, value, file string
		target            *string
	}{
		{
			"KITE_RELAY_ENCRYPTION_KEY",
			env("KITE_RELAY_ENCRYPTION_KEY", ""),
			env("KITE_RELAY_ENCRYPTION_KEY_FILE", ""),
			&cfg.EncryptionKey,
		},
		{
			"KITE_RELAY_SECRET_HMAC_KEY",
			env("KITE_RELAY_SECRET_HMAC_KEY", ""),
			env("KITE_RELAY_SECRET_HMAC_KEY_FILE", ""),
			&cfg.SecretHMACKey,
		},
		{
			"KITE_RELAY_AUDIT_HMAC_KEY",
			env("KITE_RELAY_AUDIT_HMAC_KEY", ""),
			env("KITE_RELAY_AUDIT_HMAC_KEY_FILE", ""),
			&cfg.AuditHMACKey,
		},
	} {
		if *secret.target, err = readConfigSecretFile(secret.name, secret.value, secret.file); err != nil {
			return nil, err
		}
	}

	if err := validateRelayEdition(cfg.Edition); err != nil {
		return nil, err
	}
	for _, plugin := range relayPluginsFor(cfg.Edition) {
		if loader, ok := plugin.(ext.DeploymentConfigurer); ok {
			deployment := cfg.deploymentConfiguration()
			if err := loader.ConfigureDeployment(&deployment, os.Getenv); err != nil {
				return nil, err
			}
			cfg.applyDeploymentConfiguration(deployment)
		}
		cfg.registerPluginConfigKeys(plugin)
	}
	switch strings.ToLower(cfg.ASRProvider) {
	case "aliyun", "xfyun", "tencent":
		return nil, fmt.Errorf("KITE_RELAY_ASR_PROVIDER=%s 不受支持（仅 noop / stub / whisper-self / aibroker）", cfg.ASRProvider)
	}

	webVer, webMin, webVerErr := normalizeWebVersions(env("KITE_RELAY_WEB_VERSION", ""), env("KITE_RELAY_WEB_MIN_VERSION", ""))
	if webVerErr != nil {
		return nil, webVerErr
	}
	cfg.WebVersion, cfg.WebMinVersion = webVer, webMin
	cfg.ReleaseGateFile = env("KITE_RELAY_RELEASE_GATE_FILE", "")
	if cfg.ReleaseGateFile != "" && webVer == "" {
		return nil, fmt.Errorf("KITE_RELAY_RELEASE_GATE_FILE requires KITE_RELAY_WEB_VERSION")
	}

	if cfg.identityConfig != nil {
		allowDevelopmentHTTP := cfg.DevAllowNoWebAuth && !cfg.IsProd() && !cfg.identityConfig.Enabled()
		if err := cfg.identityConfig.ValidateServiceEndpoints(allowDevelopmentHTTP); err != nil {
			return nil, err
		}
	}

	if cfg.IsProd() {
		var missing []string
		if len(cfg.WebOrigins) == 0 {
			missing = append(missing, "KITE_RELAY_WEB_ORIGINS")
		}
		if cfg.WebAppBaseURL == "" {
			missing = append(missing, "KITE_RELAY_WEB_APP_BASE_URL")
		}
		if cfg.InstallBaseURL == "" {
			missing = append(missing, "KITE_RELAY_INSTALL_BASE_URL")
		}
		// install 脚本要给 daemon 下载源；prod 缺它则 /install 渲染出的脚本无从下载二进制。
		if cfg.DaemonReleaseBase == "" {
			missing = append(missing, "KITE_RELAY_DAEMON_RELEASE_BASE")
		}
		if cfg.identityConfig != nil {
			missing = append(missing, cfg.identityConfig.ProductionMissing()...)
		}
		// 配了 DB 的 prod 必须配加密 / 审计哈希链密钥——否则敏感数据明文落库、审计链无防伪密钥。
		// 未配 DB（内存态 prod，罕见）不强制：无落库则无明文落库风险。密钥须 env 注入、与依赖读取 token 物理分离（红线）。
		if cfg.DBDSN != "" || cfg.identityConfig == nil {
			if cfg.EncryptionKey == "" {
				missing = append(missing, "KITE_RELAY_ENCRYPTION_KEY")
			}
			if cfg.SecretHMACKey == "" {
				missing = append(missing, "KITE_RELAY_SECRET_HMAC_KEY")
			}
			if cfg.AuditHMACKey == "" {
				missing = append(missing, "KITE_RELAY_AUDIT_HMAC_KEY")
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("prod 缺少必填配置: %s", strings.Join(missing, ", "))
		}
		// 生产强制关闭任意 Origin 放行 + 关闭免鉴权逃生。
		cfg.DevAllowAnyOrigin = false
		cfg.DevAllowNoWebAuth = false
	}
	if cfg.identityConfig != nil {
		if err := cfg.identityConfig.ValidateReportDestination(); err != nil {
			return nil, err
		}
	}
	if cfg.identityConfig != nil {
		if cfg.ConnectApps, err = cfg.identityConfig.Connections(); err != nil {
			return nil, err
		}
	}
	if err := loadBundledSettings(cfg); err != nil {
		return nil, err
	}
	// Without a target there is no default: a minimum would start restricting computers
	// on deployments that never opted into managing their version.
	if cfg.DaemonMinVersion == "" && cfg.DaemonVersion != "" {
		cfg.DaemonMinVersion = daemonMinVersionFloor
	}
	if err := checkDaemonMinVersion(cfg); err != nil {
		return nil, err
	}
	if cfg.InstallPublicKey, err = loadInstallPublicKey(env("KITE_RELAY_INSTALL_PUBLIC_KEY_FILE", "")); err != nil {
		return nil, err
	}
	if v := cfg.DaemonManualVersion; v != "" {
		if _, err := release.Compare(v, v); err != nil || release.Baseline(v) != v {
			fmt.Fprintln(os.Stderr, "KITE_RELAY_DAEMON_MANUAL_VERSION ignored: invalid stable version")
			cfg.DaemonManualVersion = ""
		}
	}
	for _, cidr := range splitCSV(env("KITE_RELAY_SSH_DENY_CIDRS", "")) {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, fmt.Errorf("KITE_RELAY_SSH_DENY_CIDRS: invalid CIDR %q", cidr)
		}
		cfg.SSHServerDenyCIDRs = append(cfg.SSHServerDenyCIDRs, prefix.Masked())
		if cfg.CloudServersEnabled {
			cfg.CloudServerDenyCIDRs = append(cfg.CloudServerDenyCIDRs, prefix.Masked())
		}
	}
	return cfg, nil
}

type mcpPrivateUpstreamPolicy struct {
	defaultScopes string
	requireNone   bool
}

// checkDaemonMinVersion validates KITE_RELAY_DAEMON_MIN_VERSION against its floor and the target,
// and the target against the same floor.
func checkDaemonMinVersion(cfg *Config) error {
	minimum := cfg.DaemonMinVersion
	if minimum == "" {
		return nil
	}
	if _, err := release.Compare(minimum, minimum); err != nil {
		return fmt.Errorf("KITE_RELAY_DAEMON_MIN_VERSION: %w", err)
	}
	if cmp, err := release.Compare(minimum, daemonMinVersionFloor); err != nil || cmp < 0 {
		return fmt.Errorf("KITE_RELAY_DAEMON_MIN_VERSION: %s", agenttext.T(agenttext.ZH, "relay.config.daemon_min_version_floor", agenttext.P{"floor": daemonMinVersionFloor}))
	}
	if cfg.DaemonVersion != "" {
		if cmp, err := release.Compare(cfg.DaemonVersion, daemonMinVersionFloor); err == nil && cmp < 0 {
			return fmt.Errorf("KITE_RELAY_DAEMON_VERSION=%s is older than the oldest desktop program this relay works with; set KITE_RELAY_DAEMON_VERSION to %s or newer", cfg.DaemonVersion, daemonMinVersionFloor)
		}
		if cmp, err := release.Compare(minimum, cfg.DaemonVersion); err != nil || cmp > 0 {
			return fmt.Errorf("KITE_RELAY_DAEMON_MIN_VERSION must be no higher than KITE_RELAY_DAEMON_VERSION")
		}
	}
	return nil
}

func addonDirWritable(dir string) bool {
	probe, err := os.CreateTemp(dir, ".write-check-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return true
}

func legacyAddonDirsWritable(legacy string) bool {
	for _, name := range []string{"packages", "data"} {
		dir := filepath.Join(legacy, name)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() || !addonDirWritable(dir) {
			return false
		}
	}
	return true
}

// defaultAddonDir picks the plugin data directory when KITE_ADDON_DIR is not
// set. An existing writable <executable dir>/addons directory is kept so
// existing deployments keep their data. A read-only top-level directory is
// still kept when its existing packages/ and data/ directories are writable.
// A read-only directory shipped beside the executable (such as the release
// preload folder) is skipped, and a user-owned state directory is used instead.
func defaultAddonDir(executable string) string {
	if executable != "" {
		legacy := filepath.Join(filepath.Dir(executable), "addons")
		if info, err := os.Stat(legacy); err == nil && info.IsDir() &&
			(addonDirWritable(legacy) || legacyAddonDirsWritable(legacy)) {
			return legacy
		}
	}
	if state := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); state != "" && filepath.IsAbs(state) {
		return filepath.Join(state, "kite-relay", "addons")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".local", "state", "kite-relay", "addons")
		}
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "kite-relay", "addons")
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "kite-relay", "addons")
	}
	if executable != "" {
		return filepath.Join(filepath.Dir(executable), "addons")
	}
	return ""
}

// defaultAddonPreloadDirWithWarning returns a readable preload directory
// shipped beside the executable when the read-only addons directory beside it
// was skipped. An existing but unreadable preload directory (including a
// permission-denied parent addons directory) returns a warning naming the full
// path and error instead of silently returning an empty string.
func defaultAddonPreloadDirWithWarning(executable, addonDir string) (string, string) {
	if executable == "" {
		return "", ""
	}
	legacy := filepath.Join(filepath.Dir(executable), "addons")
	if addonDir == legacy {
		return "", ""
	}
	preload := filepath.Join(legacy, "preload")
	info, err := os.Stat(preload)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ""
		}
		return "", preload + ": " + err.Error()
	}
	if !info.IsDir() {
		return "", ""
	}
	if _, err := os.ReadDir(preload); err != nil {
		return "", preload + ": " + err.Error()
	}
	return preload, ""
}

func warnAddonPreloadConfig(cfg *Config, log *zap.Logger) {
	if cfg != nil && cfg.addonPreloadWarning != "" {
		log.Warn("relay: 预载目录不可读，随包应用不会加载: " + cfg.addonPreloadWarning)
	}
}

func (cfg *Config) loadMCPConfig(getenv func(string, string) string, policy mcpPrivateUpstreamPolicy) error {
	cfg.addonIndexURL = strings.TrimSpace(getenv("KITE_ADDON_INDEX_URL", ""))
	cfg.addonDir = strings.TrimSpace(getenv("KITE_ADDON_DIR", ""))
	cfg.addonPreloadDir = ""
	cfg.addonPreloadWarning = ""
	executable, _ := os.Executable()
	if cfg.addonDir == "" {
		cfg.addonDir = defaultAddonDir(executable)
	}
	cfg.addonPreloadDir, cfg.addonPreloadWarning = defaultAddonPreloadDirWithWarning(executable, cfg.addonDir)
	// A stop switch must not fall back to "running" on a typo.
	switch strings.ToLower(strings.TrimSpace(getenv("KITE_RELAY_NOTIFY_OUTBOUND_PAUSED", ""))) {
	case "1", "true", "yes", "on":
		cfg.notifyOutboundPaused = true
	case "", "0", "false", "no", "off":
		cfg.notifyOutboundPaused = false
	default:
		return errors.New("KITE_RELAY_NOTIFY_OUTBOUND_PAUSED must be a boolean")
	}
	cfg.addonRunnerMode = strings.TrimSpace(getenv("KITE_ADDON_RUNNER", "child"))
	cfg.addonRunnerURL = strings.TrimSpace(getenv("KITE_ADDON_RUNNER_URL", ""))
	cfg.addonRunnerTokenFile = strings.TrimSpace(getenv("KITE_ADDON_RUNNER_TOKEN_FILE", ""))
	switch cfg.addonRunnerMode {
	case "child", "off":
	case "url":
		if !addonRunnerURL(cfg.addonRunnerURL) {
			return errors.New("invalid KITE_ADDON_RUNNER_URL")
		}
	default:
		return errors.New("KITE_ADDON_RUNNER must be child, url or off")
	}
	switch getenv("KITE_OPS", "on") {
	case "on":
	case "off":
		cfg.opsOff = true
	default:
		return errors.New("KITE_OPS must be on or off")
	}
	const serviceKey = "KITE_RELAY_MCP_SERVICES"
	switch getenv("KITE_RELAY_MCP_SERVICES", "on") {
	case "on":
	case "off":
		cfg.mcpServicesOff = true
	default:
		return fmt.Errorf("%s must be on or off", serviceKey)
	}
	const machineEgressKey = "KITE_RELAY_MCP_MACHINE_EGRESS"
	cfg.mcpMachineEgress = strings.TrimSpace(getenv("KITE_RELAY_MCP_MACHINE_EGRESS", ""))
	switch cfg.mcpMachineEgress {
	case "", "on", "off":
	default:
		return fmt.Errorf("%s must be on or off", machineEgressKey)
	}
	const upstreamsKey = "KITE_RELAY_MCP_PRIVATE_UPSTREAMS"
	raw := strings.TrimSpace(getenv("KITE_RELAY_MCP_PRIVATE_UPSTREAMS", ""))
	if raw == "" {
		raw = policy.defaultScopes
	}
	cfg.mcpPrivateUpstreams = make(map[string]bool)
	if raw != "" && raw != "none" {
		if policy.requireNone {
			return errors.New("KITE_RELAY_MCP_PRIVATE_UPSTREAMS must be none in the cloud edition")
		}
		for _, scope := range strings.Split(raw, ",") {
			switch scope = strings.TrimSpace(scope); scope {
			case "org", "team", "user":
				cfg.mcpPrivateUpstreams[scope] = true
			default:
				return fmt.Errorf("%s accepts org, team and user, or none by itself", upstreamsKey)
			}
		}
	}
	const allowlistKey = "KITE_RELAY_MCP_PRIVATE_ALLOWLIST"
	if raw := strings.TrimSpace(getenv("KITE_RELAY_MCP_PRIVATE_ALLOWLIST", "")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			item = strings.TrimSpace(item)
			if ip, err := netip.ParseAddr(item); err == nil && ip.Zone() == "" {
				cfg.mcpPrivateAllowlist = append(cfg.mcpPrivateAllowlist, netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
				continue
			}
			prefix, err := netip.ParsePrefix(item)
			if err != nil {
				return fmt.Errorf("%s accepts IP addresses and network prefixes", allowlistKey)
			}
			cfg.mcpPrivateAllowlist = append(cfg.mcpPrivateAllowlist, prefix.Masked())
		}
	}
	return nil
}

// settingsReader preserves the raw nonblank string for settings whose callers own trimming.
type settingsReader func(string) string

func (read settingsReader) value(key, fallback string) string {
	if value := read(key); strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}
func (read settingsReader) integer(key string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(read(key)))
	if err != nil {
		return fallback
	}
	return n
}
func (read settingsReader) duration(key string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(read(key)))
	if err != nil {
		return fallback
	}
	return d
}
func (read settingsReader) boolean(key string, fallback bool) bool {
	return configenv.ParseBool(read(key), fallback)
}

func env(key, def string) string        { return settingsReader(os.Getenv).value(key, def) }
func envBool(key string, def bool) bool { return settingsReader(os.Getenv).boolean(key, def) }
func envInt(key string, def int) int    { return settingsReader(os.Getenv).integer(key, def) }

func envInt64(key string, def int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return def
	}
	return n
}

func envDuration(key string, def time.Duration) time.Duration {
	return settingsReader(os.Getenv).duration(key, def)
}

func splitCSV(s string) []string { return ext.SplitCSV(s) }

// parsePortSet 解一份逗号分隔的端口清单（配置用）。解不出来的条目忽略——
// 一个写错的端口号不该让 relay 起不来，但也不能被当成「放行」。
func parsePortSet(raw string) map[int]bool {
	out := map[int]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.Atoi(part); err == nil && n > 0 && n <= 65535 {
			out[n] = true
		}
	}
	return out
}

// Invalid deployment maps remain empty; the provider gate reports unconfigured.
func parseECIEndpoints(raw string) map[string]string {
	out := map[string]string{}
	for _, item := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(item, "=")
		u, err := url.Parse(value)
		if !ok || (key != "eci" && key != "vpc" && key != "ecs") || out[key] != "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return nil
		}
		out[key] = value
	}
	if len(out) != 3 {
		return nil
	}
	return out
}

func parseContainerImages(raw string) map[string]string {
	out := map[string]string{}
	for _, item := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(item, "=")
		if !ok || out[key] != "" {
			return nil
		}
		out[key] = value
	}
	return out
}

func readConfigSecretFile(name, value, file string) (string, error) {
	value = strings.TrimSpace(value)
	if file == "" {
		return value, nil
	}
	if value != "" {
		return "", fmt.Errorf("%s: set either the value or the _FILE variable", name)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: cannot read", name)
	}
	return strings.TrimSpace(string(data)), nil
}

func applyDBPasswordFile(dsn, path string) (string, error) {
	const setting = "KITE_RELAY_DB_PASSWORD_FILE"
	if path == "" {
		return dsn, nil
	}
	config, err := mysqldriver.ParseDSN(dsn)
	if err != nil || dsn == "" {
		return "", errors.New(setting + ": invalid DSN")
	}
	if config.Passwd != "" {
		return "", errors.New(setting + ": DSN already carries a password")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New(setting + ": cannot read")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 258))
	if err != nil {
		return "", errors.New(setting + ": cannot read")
	}
	password := strings.TrimSuffix(string(data), "\n")
	if password == "" || len(password) > 256 || strings.ContainsAny(password, "\r\n") {
		return "", errors.New(setting + ": invalid password file")
	}
	config.Passwd = password
	return config.FormatDSN(), nil
}

func (cfg *Config) mcpPrivateScopes() []string {
	scopes := []string{}
	for _, scope := range []string{"org", "team", "user"} {
		if cfg.mcpPrivateUpstreams[scope] {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

func (cfg *Config) mcpPrivateElsewhere(scope string, ip netip.Addr) []string {
	if dialpolicy.AllowedUpstream(ip, false, nil) {
		return nil
	}
	var allowed []string
	for _, other := range cfg.mcpPrivateScopes() {
		if other != scope && cfg.mcpOutboundPolicy(other)(ip) {
			allowed = append(allowed, other)
		}
	}
	return allowed
}

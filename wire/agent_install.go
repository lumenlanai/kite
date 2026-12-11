package wire

// 自管安装（P5）的状态词表。daemon 写进 AgentInfo.Install / InstallReason，relay 原样透传给网页。

const (
	// AgentInstalling：正在安装。
	AgentInstalling = "installing"
	// AgentInstallFailed：上一次安装没成功，原因见 InstallReason。
	AgentInstallFailed = "failed"
)

const (
	// AgentInstallReasonNodeMissing 仅供旧 daemon 上报；新 daemon 自带运行环境。
	AgentInstallReasonNodeMissing = "node_missing"
	// AgentInstallReasonDownload：下载没成功（网络或源站问题）。
	AgentInstallReasonDownload = "download_failed"
	// AgentInstallReasonIntegrity：下载到的内容与云鸢记录的不一致，已拒绝安装。
	AgentInstallReasonIntegrity = "integrity_mismatch"
	// AgentInstallReasonInstall：安装过程出错。
	AgentInstallReasonInstall = "install_failed"
	// AgentInstallReasonSelfCheck：装完自检没通过。
	AgentInstallReasonSelfCheck = "self_check_failed"
	// AgentInstallReasonSwitch：最后一步启用新版本没成功。
	AgentInstallReasonSwitch      = "switch_failed"
	AgentInstallReasonDiskSpace   = "disk_space"
	AgentInstallReasonBlocked     = "blocked_by_security"
	AgentInstallReasonUnsupported = "platform_unsupported"

	// AgentInstallReasonPermission：云鸢目录没有写入权限（EACCES / EPERM）。旧 daemon 归 install_failed。
	AgentInstallReasonPermission = "permission_denied"
	// AgentInstallReasonRuntime：云鸢自带的运行环境在这台电脑上起不来（例如 Node 不能执行）。
	AgentInstallReasonRuntime = "runtime_unavailable"
	// AgentInstallReasonLockMismatch：安装帧里的 version 与本机锁定版本不同（relay 读到的锁定已过时，
	// 通常是 daemon 刚升级）。daemon 只装自己编译进产物的版本，绝不按帧里的版本下载。
	AgentInstallReasonLockMismatch = "lock_mismatch"
)

// InstallAgent 是 relay → daemon「请求安装」命令的 payload。机器标识在 Frame.MachineID。
// 同一台机器重复请求是幂等的：正在装就不再起第二份，已装好就直接成功。
// 声明 agent.runtime.v1 的 daemon 严格解码（DisallowUnknownFields），未知字段整帧拒绝。
// 扩展字段前必须先发布支持新能力位（如 agent.runtime.v2）的 daemon，relay 再按能力位携带。
// 不得携带下载 URL、基址或地区提示；下载源仅来自 daemon 的编译期锁定清单。
type InstallAgent struct {
	// Agent 是 vendor 名（安装表里的任意一家，含 deepseek-harness 及其别名）。
	Agent string `json:"agent"`
	// RequestID 是这次请求的编号，写进日志与审计，用来对账。
	RequestID string `json:"requestId,omitempty"`
	// Retry 由用户或智能体显式重试时设置，用于 Reset 下载退避。旧 daemon 不携带。
	Retry bool `json:"retry,omitempty"`
	// Version 是 relay 预览时读到的、daemon 上报的锁定版本。只有声明 agent.install.v2 的 daemon 才收；
	// 与本机锁定不同则回 lock_mismatch。空 = 旧 relay 没带，按本机锁定执行。
	Version string `json:"version,omitempty"`
}

// CapAgentSelfInstallV1 由 daemon 在 hello 里声明：这台机器会执行 relay 下发的「请求安装」。
// 旧 daemon 收到不认识的帧只会静默丢掉，relay 要白等满一次安装的上限才知道没人接——
// 所以没声明的一帧都不发，当场回「这台电脑需要先升级」。
const CapAgentSelfInstallV1 = "agent.install.v1"

// CapAgentInstallV2 声明：这台 daemon 能装安装表里的每一家，并认带 version 的安装帧。
// relay 只对声明了它的 daemon 携带 InstallAgent.Version；旧 daemon 只能装 DSH，其余家回 daemon_upgrade。
const CapAgentInstallV2 = "agent.install.v2"

// CapAgentRuntimeV1 声明托管运行环境、安装进度与计划以及严格解码版本合同。
// 只有安装器与状态上报全部就绪后才能声明；仅新增协议类型不代表已经支持。
const CapAgentRuntimeV1 = "agent.runtime.v1"

const CapAgentStoreV1 = "agent.store.v1"

// 安装状态只由 daemon 组装 AgentInfo 时写入，relay 不从请求态推导。
const (
	AgentInstallStateAbsent       = "absent"
	AgentInstallStatePreparing    = "preparing"
	AgentInstallStateRepairing    = "repairing"
	AgentInstallStateReady        = "ready"
	AgentInstallStateUpdating     = "updating"
	AgentInstallStateUpdateFailed = "updateFailed"
	AgentInstallStateFailed       = "failed"
)

// AgentInfo.InstallSource 的取值。
const (
	AgentInstallSourceManaged = "managed"
	AgentInstallSourceSelf    = "self"
)

// AgentInstallPlatform* 只在 platform_unsupported 时作为细分原因上报。
const (
	AgentInstallPlatformArch        = "arch"
	AgentInstallPlatformLibc        = "libc"
	AgentInstallPlatformOSTooOld    = "os_too_old"
	AgentInstallPlatformNotVerified = "not_verified"
)

// AgentInstallProgress 是下载进度，字节数来自 daemon 的实际传输。
type AgentInstallProgress struct {
	// DoneBytes 是本次安装尝试实际已下载的字节，只增不减；总量已知时不超过总量。
	DoneBytes int64 `json:"doneBytes"`
	// TotalBytes 是本次要下载的字节；0 = 总量未知（只报已下载量）；
	// DoneBytes == TotalBytes > 0 = 下载已完成、正在完成安装。
	TotalBytes int64 `json:"totalBytes"`
}

// AgentInstallPlan 是锁定配对的下载与磁盘预算，未安装时也可供预览使用。
type AgentInstallPlan struct {
	DownloadBytes int64 `json:"downloadBytes"`
	DiskBytes     int64 `json:"diskBytes"`
}

// AgentInstallResult 是 daemon → relay 的一次安装结局（审计用）。
// Trigger: user | agent | upgrade | repair；RequestID 与下行安装请求对账。
// 旧 daemon 不发送这个事件，relay 不得因缺失而把已下发判为失败。
type AgentInstallResult struct {
	Agent     string `json:"agent"`
	RequestID string `json:"requestId,omitempty"`
	Trigger   string `json:"trigger"`
	OK        bool   `json:"ok"`
	Reason    string `json:"reason,omitempty"`
	Bytes     int64  `json:"bytes"`
	Millis    int64  `json:"millis"`
}

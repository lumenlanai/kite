// relay → web 的视图态结构（镜像 relay 侧 fleetSnapshot / approvalSnapshot 的 JSON 形状）。
// 这些不是 agent 事件，而是 relay 自产的聚合快照（type=fleet.snapshot / approval.snapshot）。

export type { TeamMemoryProposal } from './events'

import type {
  ActionRole,
  AdminRunActiveView,
  AdminRunAvailability,
  AgentCaps,
  AgentSandbox,
  CustomAgent,
  AgentInstallState,
  AgentInstallReason,
  AgentInstallPlatform,
  AgentInstallProgress,
  AgentInstallPlan,
  ConvSupport,
  DeliveredOn,
  Decision,
  KeySupport,
  MachineKeyResult,
  PermissionRequest,
  SessionKind,
  SessionPurpose,
  SessionPhaseValue,
  SessionPermissionSwitch,
  SessionTransport,
  LastCommand,
  TerminalTarget,
  TurnFailure,
  RuntimeOptions,
  ModelCatalogOption,
  ModelStopClass,
  ModelStopCode,
  UpdateWaitReason,
} from './events'
import type { SessionPermissionControl } from './permission'
import type { SessionWatchlist } from './watchlist'

/* ── 模型报错停下（relay 读回形态，与 get_session.modelStop、成员动态 session.stalled_by_model 的 detail 同一份；只放码不放文案） ── */
/** 自动续上走到哪一步：none 没有排 · scheduled 已排好 · continuing 已发出 · parked 不续、交给主持。 */
type AutoContinueState = 'none' | 'scheduled' | 'continuing' | 'parked'
/** 为什么没续：watched 有人在看 · breaker 熔断 · limit 已续满 · vendor / class 按家 / 按类别不续 · unsupported 这台电脑上的云鸢版本太旧。 */
type AutoContinueSuppressed = 'watched' | 'breaker' | 'limit' | 'vendor' | 'class' | 'unsupported'

/**
 * 「模型报错停下」的读回形态：relay 的 get_session.modelStop 与成员动态 session.stalled_by_model 的 detail 都是这一份（只放码，不放文案）。
 * 界面文案按 class × code × suppressed 查表（i18n/modelStop.ts），查不到走「未识别」那一行。
 */
export interface ModelStopView {
  at: string
  vendor: string
  class: ModelStopClass
  code: ModelStopCode
  autoContinue?: { state: AutoContinueState; count: number; max: number; nextAt?: string; suppressed?: AutoContinueSuppressed }
  breaker?: { open: boolean; until?: string }
  /** 额度类停下时：usage 用量上限 · rate 请求频率上限；读不到额度就没有。 */
  limit?: 'usage' | 'rate'
  /** 预计恢复时刻（RFC3339，只来自额度读数）。 */
  resumeAt?: string
  /** 登录类停下后，智能体报告已经重新登录的时刻。 */
  recoveredAt?: string
}

export type AgentState = 'run' | 'idle' | 'wait'

export interface AgentInfo {
  tier?: '' | 'custom'
  custom?: CustomAgent
  caps?: AgentCaps
  /** 这台电脑上这家智能体的沙箱支持状态（机群快照原样带来）；不需要时缺省。 */
  sandbox?: AgentSandbox
  readiness?: boolean
  /** daemon 上报的能力（relay 原样带进快照）：有没有终端 / 送达以记录还是以回应为准。缺失 = 旧 daemon 没上报，不等于 false。 */
  terminal?: boolean
  deliveredOn?: DeliveredOn
  conversation?: ConvSupport
  defaultModel?: string
  defaultEffort?: string
  name: string
  vendor: string
  installed?: boolean // 本机是否真装了该 agent CLI；未装则 web 置灰不可选
  version?: string // 已装版本
  state: AgentState
  attentionKind?: 'input' | 'approval' | 'review' | 'action'
  detail?: string // deprecated wire compatibility; UI must not render it
}

// 「可驱动智能体」弹窗一行：kite 支持全集(S) ⋈ 本机已装(I)。
// 与机群树的可见 agents（A∩I）分离——弹窗列全 S 供勾选允许集(A)，每项标本机已装/未装。
export interface SupportedAgent {
  caps?: AgentCaps
  oneShot?: boolean
  conversation?: ConvSupport
  defaultModel?: string
  defaultEffort?: string
  name: string
  vendor: string
  display: string
  installed: boolean
  version?: string
  ttyOnly?: boolean // 仅真 TUI（Windows 无 ConPTY 时诚实回退失败，web 可提示）
  // installed=false 的两种成因：`probed` = 这台机器找过了、确实没装（去装即可）；
  // `not_probed` = 这台机器上的接入程序还不认识这一家、根本没去找（装了也不会被发现，要升级接入程序）。
  // 缺省（旧 relay 不下发、或机器从未连上来过）按 probed 读，维持既有呈现。
  detection?: 'probed' | 'not_probed'
  /**
   * 这台机器上这个 CLI **自己说的**可选模型与思考深度（都可空）。
   *
   * 🔴 空**不等于**「这家不支持指定模型」，只等于「它没有可列的清单」：
   * 束策略界面据此如实说「请填它认的标识」，**绝不编一个下拉出来**——编出来的清单一旦与真
   * CLI 不符，用户选了个看着合法的值，最后在派发时才失败，比没有清单更糟。
   */
  models?: string[]
  modelLabels?: Record<string, string>
  modelOptions?: ModelCatalogOption[]
  modelEfforts?: Record<string, string[]>
  efforts?: string[]
  /** 清单为空时：ok 有清单 / failed 读过但没读成（reason 是成因码）/ never 没读过（缺省）。界面只在 failed 时说「读不到」。 */
  modelsReadState?: 'ok' | 'reading' | 'failed' | 'never'
  modelsReadAt?: string
  modelsReading?: boolean
  modelsReadReason?: string
  /** 这一家由云鸢替用户安装（目前只有 DeepSeek）：给「安装」按钮，不给安装命令。 */
  selfInstall?: boolean
  /** 自管安装的进度：requested 已请求 / installing 正在装 / failed 没装成（原因见 installReason）；缺省 = 没在装也没失败。 */
  install?: 'requested' | 'installing' | 'failed'
  /** 没装成的原因码，界面按码查文案、认不出走兜底，不显示码本身。 */
  installReason?: AgentInstallReason
  installState?: AgentInstallState
  installProgress?: AgentInstallProgress
  installPlan?: AgentInstallPlan
  installNeedBytes?: number
  installPlatform?: AgentInstallPlatform
  installRetryAt?: number
  /** 这台电脑会装的锁定版本（用来判断「可升级」，界面不单独展示）。 */
  installVersion?: string
  /** 现在用的是云鸢装的（managed）还是用户自己装的（self）；缺省 = 旧版电脑没报。 */
  installSource?: 'managed' | 'self'
  /** 这一家当前不能用的原因码：dsh_key_missing 需要先配置密钥 / dsh_update_required 这台电脑上的云鸢需要更新。 */
  status?: 'dsh_key_missing' | 'dsh_update_required'
  /** 只有 deepseek 一行带：账号级「能填写 / 更换 / 停止」与这台电脑此刻的密钥状态；旧 relay 不下发，缺失时不出现填写与更换。 */
  keySupport?: KeySupport
  keyResult?: MachineKeyResult
}

// 本机 host 资源指标（[#8]）：daemon gopsutil 周期采集、随心跳上报；web 卡片定时展示。
export interface DiskMetric {
  mount: string // Windows 盘符如 "C:"；Linux / macOS 挂载点如 "/data"
  label?: string // 卷标（Windows），没有就缺省
  totalBytes: number
  usedBytes: number
  usedPercent: number
}

export interface MachineMetrics {
  fileDescriptors?: import('./events').FileDescriptorUsage
  cpuPercent: number
  memUsedPercent: number
  diskUsedPercent: number // 各本地磁盘里最满的一块（旧接入程序只报系统盘）
  disks?: DiskMetric[] // 按盘明细；旧接入程序不报则缺省，只显 diskUsedPercent 一项
  at: string
}

// 上次断连诊断：daemon 重连 hello 携带「上一条出站连接怎么断的」，
// relay 落机器态随 fleet 快照下发。镜像 relay wire.DisconnectInfo（reason/uptimeMs/errText）。
// reason→中文友好映射 + uptimeMs 时长格式见 src/util/format.ts（disconnectReasonLabel / humanUptime）。
export interface DisconnectInfo {
  reason: string // 归类标签（daemon classifyDisconnect）：abnormal_1006 / conn_reset / read_timeout / ...
  uptimeMs: number // 上条连接「已连上 relay」→ 断开存活毫秒；dial 阶段就失败（没连上）=0
  errText?: string // 原始 err 文本（去控制字符 + 截断 ≤256B），仅 tooltip 排障用
}

export interface Machine {
  deviceKind?: 'computer' | 'cloud_host' | 'cloud_server' | 'container' | 'team_workspace' // 缺省按 computer 处理
  serverId?: string
  containerId?: string
  /** 只有云电脑才有：关机 / 正在开机 / 运行中 / 正在保存。 */
  power?: 'off' | 'starting' | 'on' | 'saving'
  id: string
  hostname?: string
  os?: string // 该机操作系统（'linux' | 'darwin' | 'windows'）；按 OS 给命令文案/离线重拉引导。空=旧 daemon 未报→回落多平台
  displayName?: string // 用户网页改的别名；空则回退 hostname || id
  mentionable?: boolean // 仅当前账号本人拥有的电脑为 true；分享、无主及旧 relay 缺省均不可提及
  mentionName?: string // 对话里「@ 提到电脑」用的名字（relay 一处算好；同名时已带区分）；空=旧 relay 未下发，回落 displayName || hostname || id
  // 电脑用途是账号级可自建的标签（可多个）；界面只读下面三项，不再有单值的 kind。
  purposes?: MachinePurpose[]
  dispatchable?: boolean // 任一用途打开「不派活」即为 false；purposesUnknown 时也是 false
  purposesUnknown?: boolean // relay 暂时读不到这台电脑的用途：界面单列「用途暂未确认」，不当成没设置
  online: boolean
  /** 这台电脑已被重装时的「重新开始」停用：记录还留着，但不会再连上来。缺省 = 没有停用。 */
  retired?: boolean
  workspace?: string
  customAgentsRev?: number
  agents: AgentInfo[] // 可见 agents = 允许(A) ∩ 已装(I)：机群树 / 起会话选择器用
  // 「可驱动智能体」弹窗数据（owner-only）：kite 支持全集(S) ⋈ 本机已装(I)。空/缺=旧 relay 未下发→回落
  supportedAgents?: SupportedAgent[]
  // 允许集 A（scope.Agents 原样，剔除 shell / agent-shell）：弹窗勾选态真相源。空/缺=不限（全 S 允许）
  allowedAgents?: string[]
  connectedAt?: string
  lastSeen?: string
  offlineSince?: string // 转离线那一刻（修 #9）：离线时长优先据此起算；空则回落 lastSeen（旧 relay / 跨重启）
  metrics?: MachineMetrics // 本机 host 资源指标（[#8]）：CPU/内存/磁盘 %；无则不显（旧 daemon）
  shellAllowed?: boolean // 智能体可以使用这台电脑的终端（机器设置「终端」勾选项；授权范围里的 agent-shell）。机主本人开终端不看它；被分享者恒为 false
  // 该机 daemon 的终端闸现态（默认开；本机 KITE_DAEMON_ALLOW_SHELL=0 为硬关闭，与 shellAllowed 独立）。
  // 三态：true=可用；false=不可用（原因见 shellOffReason）；缺省=旧 daemon 未报（不置灰，撞墙回退）。
  shellEnabled?: boolean
  /** 这台电脑支持目录增量：打开目录时可带上次的版本、订阅增量；缺省 = 旧版本不支持，文件面板只用缓存加普通刷新。 */
  fileTreeWatch?: boolean
  /** 这台电脑能否以管理员身份执行登记过的操作（有哪些、不能用的原因）；缺省 = 旧版本未报。 */
  adminRun?: AdminRunAvailability
  /** 这台电脑上正在进行的一项管理员操作（只给机主，非终态才有）；缺省 = 没有。 */
  adminRunActive?: AdminRunActiveView
  // shellEnabled=false 的原因：local_off=这台电脑在本机关掉了终端；update_required=这台电脑上的云鸢需要更新。
  shellOffReason?: 'local_off' | 'update_required'
  // 该机受系统权限保护、当前不可访问的常用目录（macOS TCC 预检待办，如 ['~/Documents']）。
  // 新开终端 / 选目录面显示授权待办 + 修复指引；空/缺=无待办（全通过 / 非 mac / 旧 daemon 未报，一律不显示）。
  fsAuthPending?: string[]
  // 该机凭证存储已降级为本地文件（headless 无 Secret Service，keyring 自动回退）。
  // 机器设置弹窗标注 + 修复指引；false/缺=keyring 正常 / 旧 daemon 未报（不标注）。
  credFileFallback?: boolean
  workspaces?: string[] // 该机 scope 允许的工作区前缀：接入后「机器设置」回显 + 新建终端联动；空/缺=不限目录
  // 默认工作目录：workspace 是生效值（用户设的优先，否则机器自己上报的）。defaultWorkspace=用户设的值（空=沿用机器自带）；
  // workspaceSource='custom'|'machine' 说明目录是谁定的；reportedWorkspace=机器自带的目录（仅用户设过值时下发）；
  // defaultWorkspaceStale=用户设的目录已不在「可访问的目录」内、当前不生效。
  defaultWorkspace?: string
  workspaceSource?: 'custom' | 'machine'
  reportedWorkspace?: string
  defaultWorkspaceStale?: boolean
  defaultAgent?: string // 该机默认 agent（[B9 真机验反馈]）：机器设置回显 + 新建终端/委派预选并标「默认」。空=未设
  agentOrder?: string[] // owner 保存的 agent 展示顺序；relay 权威下发，跨浏览器/设备一致
  // 该机「各 agent 默认权限档」（agent 实例名 → vendor 专属档位串）：机器设置回显 + 新建终端按选中
  // agent 带默认档起会话（daemon 按档位表翻启动参数，未知档回落原生默认）。空/缺=未配（全原生默认）。
  agentPermissions?: Record<string, string>
  daemonStartedAt?: string
  daemonVersion?: string // 该机 daemon 上报的当前基线版本（已剥 -rcN）；机群视图展示版本分布
  daemonBuildRef?: string // 完整 build 标识（含 -rcN）；不当版本展示，仅 title 浮层供排查溯源
  // 该机最近一次自更新状态：'ok' | 'upgrading' | 'failed' | 'rolled-back' | 'blocked'；空=无升级活动
  launcherRecovery?: { reason?: string; vanishedVersion?: string; evidence?: string }
  upgradeStatus?: string
  upgradeDetail?: string // 升级失败 / 回滚的简要原因（tooltip 展示）
  upgradeFailure?: 'download' | 'verify' | 'permission' | 'selfcheck' | 'other' // upgradeStatus=failed 时的原因类别
  upgradeRetryAt?: string // 下一次自动重试的时间
  // 该机有更新在等它空下来时的目标版本（relay 按「当前版本 vs 机群目标」现算）。
  // 空=没有待落地的更新。机群树据它显示「有更新在等」徽标 + 「现在更新」入口——此前避让全程静默，
  // 一台一直有会话在跑的机器会被一版版跳过，用户只看到一个旧版本号、不知道更新在等它。
  // = 正在工作的对话与在途启动的并集个数。
  upgradeWaitingSessions?: number
  updateWaitingFor?: UpdateWaitReason[]
  updateNotifiedTarget?: string
  updateNotifiedAt?: string
  updateFailures?: number
  upgradePendingTarget?: string
  // daemon 随心跳上报的「拦住自更新的事项」清单：设备卡 / 弹框 / 智能体里「还在等几个」都读这一份。
  // upgradeBlockersKnown 缺省或 false = daemon 还没报（旧版本或刚接入），这时不要显示个数。
  upgradeBlockers?: UpgradeBlocker[]
  upgradeBlockersKnown?: boolean
  updateState?: 'ready' | 'busy' | 'idle' | 'scheduled' | 'installing' | 'unavailable' | 'window'
  updateStateSince?: string
  updateWaitingSince?: string
  updateIdleSessions?: number
  updateUnavailable?: 'connector_too_old' | 'bad_version' | 'paused' | 'activity_unknown' | 'offline'
  // 自动更新已暂停，这台电脑只能由本人手动升级；为真时 upgradePendingTarget 是手动可升的版本。
  updateHeld?: boolean
  updateScheduledUntil?: string
  updateScheduleMode?: 'when_idle' | 'now'
  updateWindowUntil?: string
  updateLastRun?: { runId: string; target: string; finishedAt: string; outcome: 'updated' | 'not_in_time' | 'failed'; notReopened: number }
  // 这台电脑在线、但接入程序太旧收不到对话模式的消息（relay 现算）：选电脑时标「需更新」，发送被拒时指向更新入口。
  deliveryNeedsUpdate?: boolean
  // 疑似同机双 daemon 实例互顶：relay 探测短窗高频连接替换置位；琥珀徽标 + 指引。
  dualInstanceSuspect?: boolean
  // 该机上次出站连接的断开诊断：daemon 重连搭 hello 上报、relay 落机器态。
  // owner-scoped 由 relay 保证；web 直接渲染。空=旧 daemon 不报 / 该机首连（机群树不显该行）。
  lastDisconnect?: DisconnectInfo
  // headless 审批 inbox 的待决计数（relay approvals.PendingByMachine 派生）。转向 TUI 原生审批后
  // web 不再展示该计数（⚑ 角标已删）；relay 仍在 headless 回退路径下计算并下发，故保留为 wire 契约镜像。
  pending: number
  // 该机对当前账号是否本人拥有（relay buildFleetSnapshotFor 按 actor 填）：owner / 无主 → true；
  // 经分享 grant 可见 → false。web 据此对 !owned 机器移除 owner-only 菜单项（改名 / 设置 / 删除 / 分享）。
  owned?: boolean
  // 该机经分享对当前账号可见时的来源：徽标「来自 138****8888」。owner 看自己机器 → 缺。
  sharedFrom?: { phoneMasked: string }
}

/** 对话中途换模型 / 深度的一次请求（relay 的 switchView）。取值原样，界面显示前走 modelDisplayName / effortLevelName。 */
export type SwitchState = 'queued' | 'applying' | 'applied' | 'partial' | 'failed' | 'unconfirmed' | 'canceled'

export interface SwitchValues {
  model?: string
  effort?: string
}

export interface SwitchNotes {
  effortSkipped?: boolean
  approvalDowngraded?: boolean
  persistedReverted?: boolean
}

export interface SwitchRequest {
  requestId: string
  state: SwitchState
  target: SwitchValues
  before?: SwitchValues
  /** 原因码（relay 只回码不回文案）；界面按码查文案，查不到走兜底。 */
  reason?: string
  notes?: SwitchNotes
  at: string
}

export interface SwitchModelAbility {
  available: boolean
  /** 能换但此刻不能点：machine_offline / session_ended。 */
  blocked?: 'machine_offline' | 'session_ended'
}

export interface Session {
  /** 对话正在等的观察与定时器，与对话页胶囊同源；没有等待项时缺省。 */
  watchlist?: SessionWatchlist
  unappliedOptions?: string[]
  unappliedDetails?: { code: string; reason: string }[]
  id: string
  machineId: string
  serverId?: string
  target?: TerminalTarget
  lastCommand?: LastCommand
  operator?: string
  startedBy?: string
  code?: string
  agent: string
  vendor: string
  workspace: string
  /** 只在暂停时有：分不清终端里正在进行的是哪个对话，网页对话记录暂停更新（缺省 = 正常）。 */
  syncState?: 'paused'
  title?: string // 可读标题（首条 prompt 派生 / 手动改名）；空则回退 id
  effort?: string // 当前 reasoning effort 档；空=默认。刷新/重连回显「思考强度」回落到它（OpenCode 例外：这是启动时的请求值，实际档位只取 runtimeOptions.effort）
  model?: string // 本会话实际用上的模型（daemon 如实回报）；空=智能体默认。只在非空时回显
  runtimeOptions?: RuntimeOptions
  /** 开这个对话的请求编号（relay 热状态，十分钟后不再带）：网页拿它认「我发起的那一次起会话成功了」，旧 relay 不给。 */
  startRequestId?: string
  switchModel?: SwitchModelAbility // 能不能在对话中途换模型 / 深度；缺省 = 不能（老服务端不给）
  pendingSwitch?: SwitchRequest // 排队或正在生效的那一次
  lastSwitch?: SwitchRequest // 最近一次已有结果的
  /** 正在换模式时才有（relay 热状态）；有了结论就不再带。 */
  permissionSwitch?: SessionPermissionSwitch
  /** 对话中换权限的现状；缺省 = 服务端不支持。 */
  permissionControl?: SessionPermissionControl
  /** 启动深度的确认进度（OpenCode）：requested 等确认 / confirmed 已读回实际档位 / rejected 这个模型没有这一档。OpenCode 的实际值取 runtimeOptions.effort（`effort` 只是启动时的请求值）。缺失 = 不显示，不猜。 */
  effortState?: 'requested' | 'confirmed' | 'rejected'
  /** 云鸢工具有没有接上这个会话：false = 没接上；缺失 = 还没读回，不显示。 */
  toolsAttached?: boolean
  tui?: boolean // 真·交互 TUI（PTY 镜像）模式：为真则会话页渲染 xterm 终端镜像而非聊天流
  kind?: SessionKind // 会话类别：'shell'=远端原生 shell 终端；空/'agent'=agent 会话。web 据此区分 shell 格与 agent 格
  transport?: SessionTransport // daemon 实际承载；acp 为结构化对话承载（无终端）
  // 行动会话身份（relay 已从 durable graph 校验并持久化）：前端据 role 标领队/执行，不靠标题猜。
  actionProjectId?: string
  actionWorkOrderId?: string
  actionRole?: ActionRole
  /**
   * 这个会话是来干什么的（对齐 relay `Session.Purpose`，快照里一直在下发，
   * 只是这一层此前没声明）。目前只有 'memory-govern'——记忆整理会话。
   * 🔴 **relay 权威**：web 自报的一律先清空，核过才写回来，所以这里认它可靠。
   */
  purpose?: SessionPurpose
  actionAttempt?: number
  running: boolean
  phase?: SessionPhaseValue
  runId?: string
  phaseWaiting?: boolean
  /** 阶段停在 ready / turn_failed，而对话记录里正有一轮在跑（不是经服务端开的轮）。只用于显示。 */
  turnOpen?: boolean
  /** phase / phaseWaiting / backgroundShells / turnOpen 最近一次变化的时刻（毫秒，relay 权威）；session.phase 帧的 at 取同一个值，网页据此比较帧与快照谁更新。旧数据没有。 */
  phaseAt?: number
  generation?: string
  failure?: TurnFailure
  /** 最近一次因模型侧报错停下的读回（relay 权威，与 get_session.modelStop 同一份）；没有 = 没停过或已恢复。 */
  modelStop?: ModelStopView
  startedAt: string
  updatedAt: string
  // 挂起·可重连起点（[修 #13]，relay Session.SuspendedAt）：有值且无 endedAt = daemon 离线但会话未真结束（「离线·重连中」）。
  // **会话生命周期态以这两个 fleet 快照字段为权威**——会话页不再靠事件驱动的 session store 判 ended/suspended：
  // store 的 running/suspended 跨 relay 重启 / web 重连会残留 stale（漏收 session.done），致已结束会话被误当 headless 渲染。
  // relay 每次会话态变更都 broadcastFleet（started/done/suspend 后均广播），故 fleet 既即时又重连安全；这两列早于 #212
  // 即存在于所有已部署 relay（不依赖 tui/kind 持久化的 0014 迁移）。
  suspendedAt?: string
  archivedAt?: string // 结束后被收起归档的时刻（relay Session.ArchivedAt）：有值 = 不在左栏、只读，对话从归档记录读
  endedAt?: string // 真结束时间（relay Session.EndedAt，Done 时落）：有值 = 已结束只读；跨重连/relay 重启不丢
  // 可恢复（relay Session.Resumable，daemon 权威计算）：已结束会话是否可经 vendor 原生 resume
  // 真恢复上下文。仅 endedAt 有值时有意义——web 据此在「已结束（只读）」卡亮/灰「恢复会话」入口（红线 G1：
  // 恢复不了就灰态，绝不空白会话冒充已恢复）。旧 relay 不下发=undefined=不可恢复（零回归）。
  resumable?: boolean
  // 「被控中」（relay 快照派生自 attach registry）：本会话此刻是某在途接入的镜像会话。
  // web 据此在机器会话列表打徽标 + 禁点击激活（观察/操作走 PiP 与大小屏互换）；接入收回后下一帧消失。
  attachControlled?: boolean
  // 会话阻塞信号（来源 daemon session.blocked 上行、relay 落会话态随 fleet 快照下发）：
  // blocked=true 表示 daemon 探测到该会话卡在 vendor 官方原生提示符等人（当前 Claude/Kimi 有探测器，
  // 其余 vendor 无信号时不臆造，红线 G1）。内部 blockedTool 不下发。桌面会话树与移动端切换器直接
  // 消费此字段定位具体 session；AgentInfo.attentionKind 仍用于 agent 聚合行的辅助文案。
  blocked?: boolean
  /** Claude Code 对话：这一轮答完后还在跑的后台任务数（relay 只放内存；没有能力位的 daemon 不给，按 0 处理）。只用于显示，不进任何发送 / 排队判断。 */
  backgroundShells?: number
  /** 续接中途失败的原因码（relay 只放内存，下次续接清空）：页面据此给「没能恢复这段对话」选原因句。 */
  resumeFailure?: string
  /**
   * 会话发起入口，语义与 relay 的 Session.StartedVia 一致：
   * 'web' 网页 / 'action' 行动 / 'mcp' 智能体经工具；空或其他值表示更早的会话或无从判定。
   * 只作辅助；「是不是智能体派出去的」以 dispatchedBy 为准。
   */
  startedVia?: string
  /**
   * 由哪个应用替用户发起的（应用的 client_id 码）；本人在网页、对话里发起的为空。
   * 界面只显示「由 X 发起」，X 按码查应用名，查不到落「其他应用」，不露码本身。
   */
  launchClient?: string
  /**
   * 派发归属（F16，relay 按调用身份记录，调用方自报不作数）：谁派的。
   * 有值 = 智能体派出去的会话，网页把它从「我的会话」挪进「智能体在做的事」。
   */
  dispatchedBy?: SessionDispatcher
  /** 派它时说的目的（一句话）；空则网页回落到会话名。 */
  goal?: string
  /** 外部引用（如计划条目编号），网页标作「关联」原样展示。 */
  ref?: string
  /** 有动静时是否提醒派它的会话、最近一次的下落；不是会话派出的为空。 */
  notifyDispatcher?: SessionDispatcherNotice
  /** 会话自己声明的最近状态（完成 / 需要批准 / 失败……），没有声明过为空。 */
  lastStatus?: { state: string; summary: string; at: string }
  /** 智能体最近一次给你的进展（notify_user）；网页默认看它，而不是先打开终端。 */
  lastNotice?: SessionNotice
  /**
   * 任务归属（relay 权威）：这个会话属于哪个任务、在里面是什么角色。
   * 有值 = 网页把它从「我的会话」挪进侧栏「任务」，按「任务 → 主对话 → 任务对话」排。
   */
  task?: SessionTask
  /**
   * 所属行动（relay 权威）：每个会话都属于一条行动——没有代号的是轻量行动（kind=light），
   * 有代号的是代号行动（kind=codename）。`task` 仍保留给旧客户端；新界面以本字段为准，缺省时回落 task。
   */
  action?: SessionAction
  /** 上下文用量（daemon 从智能体自己的会话记录里读）：读不到就没有，不估算。 */
  context?: SessionContextUsage
}

/** 会话在任务里的角色：main 主对话 / member 任务对话（主对话派出的）/ former 交接前的主对话。 */
export type SessionTaskRole = 'main' | 'member' | 'former'

/** 行动类别：轻量行动（只有一个会话、没有代号和档案）/ 代号行动。 */
export type SessionActionKind = 'light' | 'codename'

export interface SessionAction {
  id: string
  codename?: string
  kind: SessionActionKind
  role: SessionTaskRole
}

export interface SessionTask {
  id: string
  /** 任务名（建任务时取主对话的名字，可改）；空则网页用主对话的名字。 */
  title?: string
  role: SessionTaskRole
  /** 结束行动时选了要收起它：tidying 正在收起 / offline 机器离线、上线后自动收起；空 = 与收起无关。 */
  tidy?: 'tidying' | 'offline'
  /** 这条行动已经手动结束（relay 权威）：之后被恢复的旧对话还挂着它，整组放进历史。 */
  ended?: boolean
  /** 行动代号（牵线 J1）：带代号的行动用它作标题，会话标签显示「代号 · 路」。 */
  codename?: string
  launchClient?: string
  /** 这个对话属于行动里的哪一路。 */
  lane?: string
  /** 这个对话所在的路是协理（主持指定，relay 权威）：网页在它旁边显示「协」小标；缺省 = 不是。 */
  coordinator?: boolean
  /**
   * 这条行动不是当前账号发起的（relay 按观看账号现算，缺省 = 是本人的）：会话在你能看到的电脑上，
   * 行动记录归发起人。网页据此不给只有发起人能做的入口（升级为代号行动），而不是点了才失败。
   */
  foreign?: boolean
}

/** 上下文用量：used / window 都是 token 数；at 是读到的时刻。 */
export interface SessionContextUsage {
  used: number
  window: number
  at: string
}

/** 派发者：sessionId = 由另一个会话派出；credential = 由已接入的智能体派出；name 是可读名。 */
export interface SessionDispatcherNotice {
  enabled: boolean
  /** watching / watched / delivered / queued / outdated / offline / expired / failed / off；空 = 还没有动静。 */
  state?: string
  at?: string
}

export interface SessionDispatcher {
  /** relay 给的稳定分组键（凭据派出的是单向摘要，同名凭据也分得开）；老 relay 不带。 */
  key?: string
  sessionId?: string
  credential?: boolean
  name: string
}

export type SessionNoticeKind = 'progress' | 'done' | 'blocked'

/** 智能体发给用户的一条进展。 */
export interface SessionNotice {
  kind: SessionNoticeKind
  text: string
  at: string
}

export interface FleetSnapshot {
  agentsSplit?: boolean
  machines: Machine[]
  sessions: Session[]
  online: number
  running: number
  pending: number
  /**
   * 只在瘦身快照里出现：sessions 里只有没结束的会话 + 最近几条已结束的，endedTotal 是可见范围内已结束会话的全量准数；
   * 较早已结束的按页取（GET /v1/sessions?state=ended）。缺省 = 旧版本的全量快照，「快照里没有」仍等于「被删了」。
   */
  endedTotal?: number
  /** 接着快照里最后一条已结束会话往后取的游标；已结束的都带全时缺省。 */
  endedNext?: string
}

export interface FleetDelta {
  machines: { id: string; lastSeen: string | null; metrics: MachineMetrics | null }[]
}

export interface FleetMachineAgents {
  id: string
  supportedAgents: SupportedAgent[] | null
  agentCaps: Record<string, { caps?: AgentCaps; conversation?: ConvSupport; sandbox?: AgentSandbox }>
}

export interface FleetAgents {
  machines: FleetMachineAgents[]
}

export interface PendingApproval {
  req: PermissionRequest
  machineId: string
  agent: string
  at: string
  // relay 提供的 AI 风险建议，未生成时为空。
  zhi?: string
}

export interface ResolvedApproval {
  reqId: string
  machineId: string
  agent: string
  command: string
  decision: Decision
  at: string
}

export interface ApprovalSnapshot {
  pending: PendingApproval[]
  resolved: ResolvedApproval[]
  count: number
}

/** 账号下的一个电脑用途（id 稳定；preset 非空的是内置三条，不可删、不可改名，只能开关 noDispatch）。 */
export interface MachinePurpose {
  id: string
  name: string
  preset: '' | 'dev' | 'env' | 'prod'
  noDispatch: boolean
}

/** 拦住自更新的一项：会话（sessionId）或发布任务（jobId）。reason：shell 终端 / active 近期有输入输出 / awaiting_input 在等用户选择 / release_job 发布任务在跑。 */
export interface UpgradeBlocker {
  sessionId?: string
  jobId?: string
  reason: 'shell' | 'active' | 'awaiting_input' | 'release_job'
}

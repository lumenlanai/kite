import type { DSRWireType } from './dsrRegistry'
export { DSR_ERROR_CODES } from './dsrRegistry'
export type { DSRErrorCode } from './dsrRegistry'
// 云鸢控制面「归一化事件 / 命令」schema —— TS 侧镜像。
//
// 单一来源是 Go 侧 internal/wire/events.go；此文件逐字段对齐，改一处改两处。
// web 只认这套 schema；各家 agent 的差异在 daemon 侧 adapter 被抹平。

import type { Cleanup } from '../api/storageTypes'
import type { MergePreview, RemovalPreview } from './machineIdentity'
import type { DiskMetric, UpgradeBlocker } from './view'

export type DeviceKind = 'computer' | 'cloud_host' | 'cloud_server' | 'container' | 'team_workspace'

export interface TeamMemoryProposal {
  id: string
  layer: 'team' | 'org'
  teamId?: string
  op: 'create' | 'update' | 'retire'
  targetId?: string
  baseVersion: number
  version: number
  payload: {
    category: 'alias' | 'habit'
    content: string
    library: {
      kind: 'note' | 'norm'
      title?: string
      purpose?: string
      folder: string
      scene: string
      tags?: string[]
      repos?: string[]
      pinned?: boolean
      mandatory?: boolean
      expiresAt?: string
      reviewAfter?: string
    }
  }
  note: string
  proposerId: string
  proposerName: string
  via: 'web' | 'session' | 'unattended' | 'digest'
  sourceSession?: string
  evidence?: Array<{ kind: string; id: string; label?: string; at?: string }>
  state: 'draft' | 'pending' | 'approved' | 'rejected' | 'withdrawn'
  reviewerId?: string
  reviewNote?: string
  resultEntryId?: string
  createdAt: number
  decidedAt?: number
  stale: boolean
}

export type WireType =
  | DSRWireType
  | 'app_run.phase'
  | 'app_run.request'
  | 'app_run.result'
  | 'app_run.cancel'
  | 'app_run.receipt'
  | 'session.apps.request'
  | 'session.apps.response'
  | 'session.usage_delta'
  | 'session.usage_summary'
  | 'session.usage_resync'
  | 'conv.event'
  | 'conv.snapshot'
  | 'session.draft'
  | 'conv.snapshot.request'
  | 'conv.snapshot.denied'
  | 'conv.watch'
  | 'conv.edit.request'
  | 'conv.edit'
  | 'conv.subtask.request'
  | 'conv.subtask.process'
  | 'conv.answer'
  | 'conv.answer.result'
  | 'session.staged'
  | 'journey.events'
  | 'journey.ack'
  // 上行：agent 事件（daemon → relay → web）
  | 'session.started'
  | 'session.unapplied'
  | 'session.usage'
  | 'session.runtime_options'
  // OpenCode 2.x 插件读回启动深度（requested → confirmed / rejected）；旧 relay 忽略。
  | 'session.effort_state'
  // 插件读回注入的 MCP server / 云鸢工具面是否接上；旧 relay 忽略。
  | 'session.mcp_state'
  | 'session.kill.result'
  // 换模式的进度与结论（只发给对话主人的网页，不进对话历史）。
  | 'session.permission_switch'
  | 'turn.delta'
  | 'tool.call'
  | 'tool.result'
  | 'permission.request'
  | 'turn.started'
  | 'turn.done'
  | 'session.done'
  | 'session.suspended'
  | 'error'
  | 'session.error'
  // daemon 判定 Codex 对话与终端「对得上 / 分不清」的变化（只给 relay，随会话快照下发给网页）
  | 'session.sync_state'
  | 'session.last_command'
  // turn 进行中增量用量：富 live status 的实时 ↓token。daemon→relay→web
  | 'usage.delta'
  // agent 结构化任务清单更新：TodoWrite 透出的 todos 数组。daemon→relay→web
  | 'todo.update'
  // 会话子智能体清单更新：daemon 旁路 tail codex rollout 聚合而来，每次全量。daemon→relay→web
  // 会话上下文用量：daemon→relay，只落会话态随机群快照下发（Session.context），不直播给网页。
  | 'session.context'
  // AskUserQuestion 交互提问：daemon→relay→web 提问 / web→relay→daemon 答案
  | 'question.request'
  | 'question.answer'
  // 「记住，同类不再问」命中后的自动放行 / 拒绝审计事件：daemon→relay→web
  | 'permission.auto'
  // 真·交互 TUI 镜像：PTY 渲染字节上行（daemon→relay→web）；按键 / 尺寸下行（web→relay→daemon）
  | 'term.output'
  | 'term.deliver'
  | 'term.delivered'
  | 'term.deliver.cancel'
  | 'term.input'
  | 'term.input.result'
  | 'term.resize'
  // 真 TUI M1：图片/文件上传（下行）+ 重连补屏快照（请求下行 / 回包上行）
  | 'term.attach'
  | 'term.snapshot.request'
  | 'term.snapshot.response'
  // PTY watch 门控：web 声明本连接观看会话全集（下行），relay 据此收窄 term.output 投递
  | 'term.watch'
  // 端到端流控：web 对已消费（真写入 xterm）的终端字节回确认（下行），relay 据此
  // 做 per-(conn,session) 在途封顶——弱链路不再让陈旧帧堆成秒级回显卡死
  | 'term.ack'
  // PTY 权威尺寸通告：relay 把他端上报的 term.resize 抄送给同会话
  // 其余连接（排除发送者），follower 端据此钉行列 + CSS 缩放，不再各自 fit 打 SIGWINCH 乒乓
  | 'term.size'
  // CLI 选项识别：daemon 旁路探测的结构化菜单上行 + web 点选回流下行
  | 'term.menu'
  | 'term.questions'
  | 'term.menu.select'
  // 点选 / 应答菜单的结局回执（daemon→relay→发起点选的那条连接）
  | 'term.menu.result'
  // 下行：控制命令（web → relay → daemon）
  | 'session.start'
  | 'session.prompt'
  | 'session.stop'
  | 'session.kill'
  // 对话中途换模型 / 深度（C33）：relay 下发给 daemon，daemon 回结果；网页不直接收发，读会话视图里的切换槽
  | 'session.switch-model'
  | 'session.switch-result'
  | 'session.history.request'
  | 'session.history.window.request'
  | 'permission.response'
  // 工作区目录浏览器：web→relay→daemon 请求 / daemon→relay→web 响应
  | 'dir.list.request'
  | 'dir.list.response'
  // 会话工作区 git 状态卡：读侧 daemon 只读直采
  | 'git.status.request'
  | 'git.status.response'
  // 会话 git 卡可操作化：daemon 受控写命令面（fetch/pull/push/switch）
  | 'git.exec.request'
  | 'git.exec.response'
  // 网页按会话查询订阅额度，relay 按机器与智能体返回结果。
  | 'agent.quota.request'
  | 'agent.quota.response'
  // 远程文件中转：列树 / 上传两步 / 下载 / 整理；走 OSS 旁路、relay 不过字节
  | 'file.tree.request'
  | 'file.tree.response'
  | 'file.tree.delta'
  | 'file.tree.unwatch'
  | 'file.put.init'
  | 'file.put.init.response'
  | 'file.put.commit'
  | 'file.put.result'
  | 'file.get.request'
  | 'file.get.response'
  | 'file.op.request'
  | 'file.op.result'
  // workspace 文件在线读写：轻量内联文本帧（≤1MB，绕 OSS）预览 / 编辑保存
  | 'file.read.request'
  | 'file.read.response'
  | 'file.write.request'
  | 'file.write.response'
  // 对话页路径小卡与变更小条（打磨 N5）：路径在不在 / 会话自开始以来的改动 / 单个文件的差异
  | 'file.stat.request'
  | 'file.stat.response'
  | 'session.command.request'
  | 'session.command.response'
  | 'session.changes.request'
  | 'session.changes.response'
  | 'session.file-diff.request'
  | 'session.file-diff.response'
  // 拖 workspace 已存在文件/目录进终端 = 注入文件引用：web→relay→daemon
  | 'term.attach-path'
  // relay → web：历史 transcript 分页信封
  | 'session.history.page'
  | 'session.history.window'
  // 连接面内务
  | 'hello'
  | 'hello.ack'
  | 'heartbeat'
  // daemon 自更新指令（relay→daemon，不透传 web 视图；仅为 schema 同源登记）
  | 'daemon.upgrade'
  | 'daemon.upgrade.status'
  | 'daemon.restart'
  | 'daemon.restart.result'
  | 'daemon.restart.outbox'
  | 'daemon.remote.work'
  | 'daemon.remote.work.snapshot'
  // relay → web 视图态（relay 自产聚合快照）
  | 'server.state'
  | 'container.state'
  | 'fleet.snapshot'
  | 'fleet.delta'
  | 'fleet.agents'
  | 'fleet.same'
  // 一个会话被物理删除了（relay → web）：机群快照只带没结束的 + 最近几条已结束的，「快照里没有」不再等于「被删」
  | 'session.removed'
  | 'approval.snapshot'
  // 站内信 / 通知中心（relay → web）：新通知、跨端已读范围与权威计数（DB 权威，WS 仅加速）
  | 'notification.new'
  // 群聊（relay → web）：一个群的变化，按群行 rev 丢弃旧帧
  | 'group.event'
  // 自动化（relay → web）：一个自动化或一次运行的变化，按 rev 合并
  | 'bot.event'
  | 'notification.unread-count'
  | 'notification.read-state'
  // 会员 / 流量额度刚变了（relay → web）：不带数字，网页收到后重新拉订阅快照（快照权威，帧只加速）
  | 'entitlement.changed'
  // web → relay：「这条 notification.new 我收到了」（回执不是已读）
  | 'notification.received'
  // web → relay：待看记录（vw_）的提醒真的出现在用户屏幕上（第二步数据合并起；展示遥测，不是看过的证据）
  | 'inbox.surfaced'
  // 跨机委派路由（「打破孤岛」）：daemon↔daemon 逻辑路由经 relay 中转（物理仍星型）。
  // web 暂不直接消费 remote.*（授权中心 UI 在），此处仅为 schema 同源登记（改一处改两处）。
  | 'remote.exec.request'
  | 'remote.exec.response'
  | 'remote.agent.request'
  | 'remote.agent.response'
  | 'remote.list.request'
  | 'remote.list.response'
  // 授权中心红点推送（relay → web）：撞门生成单事件待授权时定向推给发起 owner
  // （导航红点乐观 +1）。三段式红线：WS 仅加速，真计数以 REST GET /v1/authz/pending 为准。
  | 'authz.pending-new'
  // 委派任务状态变更（relay → web）：跨机委派一等对象创建/运行/完成/失败时定向推给发起 owner
  // （曾用于「委派」列表的乐观 upsert）。**那一页已退役**：任务记录并进了审计，
  // 而审计是按需拉取的只读投影，不吃乐观 upsert。帧本身照收不误，服务端契约一个字没动。
  | 'delegation.updated'
  // 「这个行动动了，去把它拉一遍」。不带业务正文。
  | 'action.progress'
  // 「有几场行动在等你拍板」的权威值：提问、答复、作废三处服务端都推，红点不再靠猜。
  | 'action.attention'
  // 受控工作流行动刚落过库（relay → web，只推给 owner）：{runId, status, version}，面板据此回源。
  | 'workflow.updated'
  // 接管其他机（relay → web）：agent 主动请求接入待审批（红点乐观 +1）/ 接入被收回·到期·断开（拆 PiP）。
  | 'attach.pending-new'
  | 'attach.closed'
  // 待审批接入请求已终结（relay → web）：过期 / 他端批 / 他端拒 → 各端弹卡 + 列表即时出队，不留幽灵卡。
  | 'attach.request.resolved'
  // agent 主动评审通道：agent 在语义检查点调 request_review（daemon MCP
  // 工具面）发起评审（review.request，daemon→relay→web 出卡）；用户答复回流（review.response，
  // web→relay→daemon，MCP 工具拿到答案、agent 续跑）；评审终结 answered/timeout/cancelled 多端同步
  // 收卡（review.resolved，relay→web，他端已答 / 发起方撤销不留幽灵卡）。
  | 'review.request'
  | 'review.response'
  | 'review.resolved'
  // 持久待决项变化（F13，relay→web，按账号广播）：载荷 DecisionView。重连后网页 GET 一次纠偏。
  | 'decision.updated'
  // 管理员授权通道（一台电脑上以管理员身份执行一项操作）：daemon 与 relay 之间的 admin.run.*；
  // 网页只收发 admin.open / admin.close / admin.input / admin.resize / admin.output / admin.detached。
  | 'admin.run.prepare'
  | 'admin.run.prepared'
  | 'admin.run.start'
  | 'admin.run.state'
  | 'admin.run.cancel'
  | 'admin.open'
  | 'admin.open.result'
  | 'admin.close'
  | 'admin.input'
  | 'admin.resize'
  | 'admin.output'
  | 'admin.attach'
  | 'admin.detached'
  | 'mcp.services.changed'
  // 线上网页当前版本 / 最低兼容版本（relay→web，每次（重）连下发一次；没配则不发）。
  | 'web.version'
  // 一次发布的状态变化（relay→web，按账号广播）：载荷 ReleaseRunView。重连后网页 GET /v1/releases 纠偏。
  | 'release.updated'
  // 账号下某条密钥请求的状态变化（relay→web，按账号广播）：载荷 SecretRequestsChanged，只提示哪条变了。
  // 网页收到后 GET /v1/secret-requests 纠偏。Go 侧镜像 internal/wire/secret.go。
  | 'secret.requests.changed'
  // 会话临时文件面板实时事件（daemon→relay→web）：一件会话作用域临时文件的
  // 上/下行进度（transferring/done）或删除（deleted）。走 streamToWeb（落会话流 + 广播），随
  // session.history 回灌重建面板终态（同 todo.update 机制）。Go 侧镜像 internal/wire/remote_file.go。
  | 'session.file.event'

/** web.version 帧载荷。版本串含主、次、修订字段，无候选版后缀。 */
export interface WebVersion {
  /** 当前线上网页版本。 */
  current: string
  /** 仍能与这版 relay 正常配合的最低网页版本；缺省 = 没有「必须刷新」的下限。 */
  minCompatible?: string
}

/** 管子上每条消息的统一信封；payload 按 type 解出对应结构。 */
export interface Frame<P = unknown> {
  /** deliveryId, sessionSeq and outboxEpoch belong to daemon reliable events. */
  type: WireType
  machineId?: string
  /** relay 为持久化会话 live 帧附的单调序号；用于与 history.window 精确去重。 */
  seq?: number
  payload?: P
}

// ============================ 上行事件 ============================

/**
 * 会话类别：'shell'=远端机器原生 shell 终端；'agent'/空=编码 agent 会话。
 * 与 Go internal/wire/events.go 的 SessionKindAgent/SessionKindShell 对齐（改一处改两处）。
 */
export type SessionKind = 'agent' | 'shell' | 'ssh'

/** Windows shell 的窄白名单启动形态；空值仍表示目标机原有默认 shell。 */
export type ShellProfile = 'cmd' | 'powershell'
export type SessionTransport = 'pty' | 'acp'
export type ActionRole = 'orchestrator' | 'worker'

/** wire 上 shell 会话的 kind 值（命名常量，避免字面量散落；对齐 Go SessionKindShell）。 */
export const SESSION_KIND_SHELL = 'shell' as const satisfies SessionKind
/** 经 relay 登录云服务器的命令行（对齐 Go SessionKindSSH）。 */
export const SESSION_KIND_SSH = 'ssh' as const satisfies SessionKind

/** relay → daemon：重开一个已终结、未删除的会话。requestId 由 relay 生成，daemon 在 SessionStarted.requestId 里回显；老 relay 不填。 */
// Application credentials are daemon-only; browser sends none of these fields.
export type AppEnv = Record<string, string>
export interface AppMCPHub {
  connectionId: string
  endpoint: string
}

export interface AppMCPAccess {
  hub?: AppMCPHub
  preload?: string[]
  servers: AppMCPServer[]
}
export interface AppMCPServer {
  connectionId: string
  name: string
  displayName?: string
  endpoint: string
  tokenEnv: string
  tools?: string[]
}
export interface SessionAppsRequest {
  reqId: string
  sessionId: string
}
export interface SessionAppsResponse {
  reqId: string
  sessionId: string
  appMcp?: AppMCPAccess
  appEnv?: AppEnv
  unavailable?: boolean
}
export interface SessionResume {
  runId?: string
  appMcp?: AppMCPAccess
  appEnv?: AppEnv
  appMcpUnavailable?: boolean
  keySource?: AgentKeySource
  keyVersion?: AgentKeyVersion
  sessionId: string
  workspacePolicy?: WorkspacePolicy
  requestId?: string
  permissionMode?: string
  /** 接回时的会话用途；空 = 按普通会话接回。 */
  purpose?: string
}
/** relay 下发给 daemon 的工作区白名单。 */
export interface WorkspacePolicy {
  allowedRoots: string[]
}

/** 团队版：显式选档或派活带档，而该档模型对成员不可用时，会话照常开，改用团队默认选择，并如实回报（只由 relay 填）。 */
export interface TierFallback {
  tier: string
  reason: 'model_unavailable' | 'model_not_assigned' | 'effort_unsupported'
  used: { route: string; model: string; effort?: string }
}

export interface UnappliedDetail {
  code: string
  reason:
    | 'version_too_old'
    | 'managed_refused'
    | 'unknown_option'
    | 'not_supported'
    | 'not_ready_first_turn'
    | 'not_connected'
}

/** Adds startup options whose outcome became known after session.started. */
export interface SessionUnapplied {
  sessionId: string
  unappliedOptions?: string[]
  unappliedDetails?: UnappliedDetail[]
}

export interface SessionStarted {
  serverId?: string
  target?: TerminalTarget
  operator?: string
  /** Registration only; session.ready completes startup. */
  awaitReady?: boolean
  /** 团队版档位回落的回报；缺省 = 没有回落。 */
  tierFallback?: TierFallback
  /** Echoes the relay-generated lifecycle identity; absent for legacy producers. */
  runId?: string
  initialDeliveryId?: string
  machineUpdateScheduled?: { target: string; until: string }
  /** Native resume was actually selected by the daemon; absent means unknown. */
  resumed?: boolean
  /** Optional read-only evidence. Older peers omit or ignore this object. */
  runtimeOptions?: RuntimeOptions
  unappliedOptions?: string[]
  unappliedDetails?: UnappliedDetail[]
  /** Echoes session.start.requestId so only the originating creation attempt reacts. */
  requestId?: string
  sessionId: string
  machineId: string
  agent: string
  vendor: string
  workspace: string
  // daemon 确认传给 CLI 的启动 effort；空表示未确认启动覆盖值。
  effort?: string
  // daemon 确认传给 CLI 的启动模型，可含启动别名；relay 统一投影具体名称，未知时省略。
  model?: string
  // 本会话是否跑在真·交互 TUI（PTY 镜像）模式：daemon 权威上报。
  // 为真时会话页渲染 xterm 终端镜像（接 term.output/input/resize），而非 headless 聊天流。
  tui?: boolean
  // daemon 按「智能体 × 系统 × 权限档 × 版本」核对记录给出的交付结论；
  // 只在 daemon 声明了 secret.eligible.v1 时可信，旧 daemon 不报（relay 沿用厂商 + TUI 规则）。
  secretEligible?: boolean
  /** 不能接收密钥时的原因：permission_mode / agent / agent_version；能接收时不带。 */
  secretReason?: string
  permissionMode?: string
  // 会话类别：'shell'=远端原生 shell 终端；空/'agent'=agent 会话。
  // daemon 权威上报，web 据此把 shell 格与 agent 格视觉区分。
  kind?: SessionKind
  /** 启动深度的确认进度：requested / confirmed / rejected；空 = 这一家不报。 */
  effortState?: 'requested' | 'confirmed' | 'rejected'
  /** 云鸢工具面（MCP 桥）是否接上：true/false 是插件读回的事实；缺省 = 尚未读回。 */
  toolsAttached?: boolean
  /** 插件读回的各个注入 MCP server 状态（名字 → 状态词）；缺省 = 没有读回。 */
  mcpState?: Record<string, string>
  /** daemon 实际采用的承载；ACP 协商失败并回落时为 pty。 */
  transport?: SessionTransport
  actionProjectId?: string
  actionWorkOrderId?: string
  actionRole?: ActionRole
  actionAttempt?: number
  /**
   * 这个会话是来干什么的（对齐 Go SessionStart/SessionStarted.Purpose）。
   *
   * 目前只有一种取值：'memory-govern'——从记忆页点「让智能体整理一下」开的那个会话。
   * 🔴 **relay 权威**：web 自报的一律先清空，只有 relay 核过（这次起会话的机器与智能体
   * 确实是这个账号配的记忆智能体）才写回来。会话结束时 relay 据它认领这一轮整理。
   */
  purpose?: SessionPurpose
  /**
   * 工作目录所在仓的 origin 原样地址（对齐 Go SessionStarted.WorkspaceRemote）：daemon 在本机读到、
   * 随启动上报给 relay 认项目；网页不读它，这里只为字段对齐。
   */
  workspaceRemote?: string
}

/** 快照里模型 / 深度为什么读不到。 */
export type ModelUnknownReason = 'evidence_pending' | 'evidence_unavailable' | 'managed_settings' | 'alias_unresolved' | 'alias_pending' | 'env_override'
export interface RuntimeOptions {
 model?: string
 modelLabel?: string
 effort?: string
  source: 'startup' | 'startup_correction' | 'user_switch' | 'opencode_readback' | 'image_capability' | 'observed' | 'unknown'
 at: string
  /** 创建时的来由：explicit / tier / agent_default。之后切换不改写它。 */
  origin?: 'explicit' | 'tier' | 'agent_default'
  /** origin=tier 时的档位键。 */
  tier?: string
  /** 未知的原因码（source=unknown 时带）：evidence_pending / evidence_unavailable / managed_settings / alias_unresolved / alias_pending（只拿到别名）/ env_override（环境变量改了取值）。 */
  modelUnknown?: ModelUnknownReason
  /** 深度的未知原因码，取值同上。 */
  effortUnknown?: ModelUnknownReason
  /**
   * 按项的状态（relay 在快照里逐项给出，非图片能力帧都带）：known = 有具体取值；unknown = 读不到，原因在 modelReason / effortReason。
   * 网页读「模型」「深度」各一项的状态只看这几个字段；缺省（旧 relay）时退回看取值与 modelUnknown / effortUnknown。
   */
  modelState?: 'known' | 'unknown'
  effortState?: 'known' | 'unknown'
  /** modelState=unknown 时的原因码。 */
  modelReason?: ModelUnknownReason
  /** effortState=unknown 时是未读到的原因；effortState=known 且为 env_override 时表示这个取值来自这台电脑上的环境设置。 */
  effortReason?: ModelUnknownReason
  /** DeepSeek 对话读回：此刻能不能把图片以图片内容送给当前模型。true 能、false 不能、缺省 = 还不知道（不拦）。 */
  imageInput?: boolean
  /** ACP 会话此刻能否把图片送给当前模型；缺省表示 PTY 或旧 daemon。DSH 需要仍在用握手时的模型。 */
  imageConn?: boolean
  sendNowMode?: SendNowMode
  /** 这条连接可执行的对话命令，与 ConvSupport.commands 同源。 */
  commands?: ConvCommand[]
  /** 交给智能体的审批档位键；default = 智能体自己的默认档。只在新起会话的首个快照写，之后沿用。 */
  permission?: string
  /** 审批档的来由：machine 电脑设置里选的 / factory 默认的自动档 / agent_default 这个智能体没有自动档 / fallback 电脑设置的档在这台电脑上用不了。 */
  permissionSource?: 'machine' | 'factory' | 'agent_default' | 'fallback'
  /** 只出现在 user_switch 帧上的一次性指令：新模型不能调深度，不要沿用旧深度；不进存档快照。 */
  clearEffort?: boolean
  /** ACP 会话自己最近一次回显的可选值：中途换模型 / 深度的取值只认它；PTY 会话没有。 */
  choices?: RuntimeChoices
}
export interface RuntimeChoice {
  /** 对端原值，原样回传。 */
  value: string
  /** 对端给的名字；缺省时界面退回原值的通用写法。 */
  label?: string
  /** 只模型用：所属厂商（DeepSeek 的两层清单）；缺省 = 平铺。 */
  group?: string
}
export interface RuntimeChoices {
  models: RuntimeChoice[]
  /** 当前模型的深度档位；当前模型没有深度项时为空数组。 */
  efforts: RuntimeChoice[]
}
export interface SessionRuntimeOptions {
  sessionId: string
  options: RuntimeOptions
}
/** OpenCode 2.x 插件读回启动深度：State 是 requested / confirmed / rejected。 */
export interface SessionEffortState {
  sessionId: string
  requested?: string
  effective?: string
  state: 'requested' | 'confirmed' | 'rejected'
}
/** 插件读回注入的 MCP server 状态；ToolsAttached 只指云鸢桥，没注入时省略。 */
export interface SessionMCPState {
  sessionId: string
  toolsAttached?: boolean
  mcp?: Record<string, string>
}

/** 会话用途的稳定词表（对齐 Go wire.SessionPurpose*）。空 = 普通会话。 */
export type SessionPurpose = 'memory-govern' | 'automation'

/** 记忆治理会话（对齐 Go wire.SessionPurposeMemoryGovern）。 */
export const SESSION_PURPOSE_MEMORY_GOVERN = 'memory-govern' as const satisfies SessionPurpose

/** 自动化的一次运行留下的会话（对齐 Go wire.SessionPurposeAutomation）：不进普通会话列表，只从运行详情进，只读打开。 */
export const SESSION_PURPOSE_AUTOMATION = 'automation' as const satisfies SessionPurpose

/**
 * 无人值守执行标识的前缀（对齐 Go wire.UnattendedExecPrefix）。
 *
 * 🔴 它落在工单的 `sessionId` 位上，但**不是一个会话**：没有 PTY、没有可镜像的字节、
 * 结束后也没有录像。界面据它把「进这台机器的终端 / 看回放」收起来——点进去只会是空
 * 只在存在可进入会话或回放的位置时展示对应入口。
 */
const UNATTENDED_EXEC_PREFIX = 'ux_'

/** 这个标识是不是一次无人值守执行（而不是一个真会话）。对齐 Go wire.UnattendedExecID。 */
export function isUnattendedExecId(id?: string): boolean {
  return !!id && id.startsWith(UNATTENDED_EXEC_PREFIX)
}

// ── 真·交互 TUI 镜像帧：与 Go internal/wire/events.go 的 TermOutput/Input/Resize 对齐 ──

/** PTY 渲染好的终端字节（daemon→relay→web）。dataB64=PTY 原始字节 base64，web 端 term.write 原样渲染。 */
export interface TermOutput {
  sessionId: string
  seq?: number
  dataB64: string
}

/** web 按键 / 粘贴字节，写入 PTY stdin（web→relay→daemon）。dataB64=xterm onData 归一后的终端字节 base64。 */
export interface TermInput {
  generation?: string
  requestId?: string
  sessionId: string
  dataB64: string
  paste?: boolean
  submit?: boolean
  /** 智能体经工具对提问卡逐键作答时由 relay 填（网页不会设）。 */
  via?: string
  /** 同上：卡编号。 */
  waitId?: string
  /** 只由 relay 填：强制送达标记（Claude daemon 据此按立即发送键，网页从不发）。 */
  intent?: typeof TERM_INPUT_INTENT_FORCE_QUEUED
}

/** TermInput.intent：强制送达。 */
const TERM_INPUT_INTENT_FORCE_QUEUED = 'force_queued' as const

/**
 * 终端尺寸变化（web→relay→daemon）：daemon pty.Setsize，agent 收 SIGWINCH 重排。
 * transient：瞬态抖动帧（「重绘」jiggle）——relay 不抄送 term.size。
 */
export interface TermResize {
  sessionId: string
  cols: number
  rows: number
  transient?: boolean
}

/**
 * PTY 权威尺寸通告（relay→web）：他端上报 term.resize 时 relay 抄送
 * （排除发送者）。收到即意味着「另一端在控制尺寸」——本端让位为 follower：xterm 行列钉到该行列、
 * CSS 缩放适配容器、不再 fit-上报。与 Go internal/wire/events.go 的 TermSize 逐字段对齐。
 */
export interface TermSize {
  sessionId: string
  cols: number
  rows: number
}

/**
 * 图片/文件上传（web→relay→daemon）。两条互斥字节通道：
 *  - 小文件（≤2.5MB）：dataB64=文件原始字节 base64（inline）。
 *  - 大文件（>2.5MB）：dataRef=relay 暂存引用，daemon 经 fetchBlob 取回，绕开 inline base64 撞 4MB 单帧上限 + 膨胀。
 *    （web 侧的会话附件已统一走 OSS，不再产生这种帧；线格式保留给老客户端。）
 */
export interface TermAttach {
  sessionId: string
  mime?: string
  name: string
  dataB64?: string
  dataRef?: string
  // sha256-hex 完整性证据：daemon 到达即校；空 = 旧 web 降级，daemon 跳过校验。
  digest?: string
}

/** 重连补屏请求（web→relay→daemon）。 */
export interface TermSnapshotRequest {
  sessionId: string
}

/**
 * 重连补屏回包（daemon→relay→web）：dataB64=终端回滚缓冲，lastSeq=截止 term.output 序号（web 据此对后续 live 去重）。
 * cols/rows=快照渲染时刻 PTY 行列（与字节原子取得）——web 先 resize 到该行列
 * 再写快照（零 reflow），写完统一收敛容器尺寸。缺省/0=旧 daemon，回落「fit 后直写」现行为。
 */
export interface TermSnapshotResponse {
  sessionId: string
  dataB64: string
  lastSeq: number
  cols?: number
  rows?: number
}

// ── CLI 选项识别：与 Go internal/wire/events.go 的 TermMenu/Option/Select 逐字对齐，改一处改两处 ──

/** 菜单 style：'numbered'=编号菜单（按数字跳选）；'arrow'=箭头高亮菜单（按方向键移动高亮）。对齐 Go TermMenuStyle*。 */
export type TermMenuStyle = 'numbered' | 'arrow'

/** 探测到的一个菜单项。index=0 基序号；key=可直接按下跳选的字符（编号菜单 '1'..'9'，箭头菜单为 ''）；label=去 ANSI 文案。 */
export interface TermMenuOption {
  index: number
  key?: string
  label: string
  /** free_text=自己填写的一行（答时要带 text）；chat=聊聊这个问题；submit=多选的提交行。普通项没有。 */
  kind?: 'free_text' | 'chat' | 'submit'
  /** 多选里此刻是否已勾上。 */
  checked?: boolean
}

/**
 * daemon 旁路探测到的真 TUI 结构化菜单（daemon→relay→web，只直播不落库）。
 * options 为空 = 菜单消失，web 清 chips。menuId 回选时带回，daemon 注入前重探校验（stale guard）。
 */
export interface TermMenu {
  sessionId: string
  menuId: string
  style: TermMenuStyle
  prompt?: string
  options: TermMenuOption[]
  highlightIndex: number
  /** 多选题：答的时候带 picks，不逐项点选。 */
  multi?: boolean
}

/** Native pending questions, including while the agent keeps working. Count=0 clears them. */
export interface TermQuestionCard {
  waitId: string
  answerable: boolean
  dismissible?: boolean
  queued?: boolean
  phase?: string
}
export interface TermQuestions {
  sessionId: string
  batchId: string
  count: number
  questions: { text: string; header?: string; multiSelect?: boolean; free?: boolean; options: { label: string; description?: string }[] }[]
  complete: boolean
  mode?: string
  openKeys: string[]
  /** 这一问对应的对话卡：waitId 就是卡的编号，answerable 表示能不能在这里作答，phase 是卡停在哪一步。 */
  card?: TermQuestionCard
}

/** web 点选一个菜单项（web→relay→daemon）：daemon 翻译成裸字节注入 PTY。optionIndex 对应 TermMenuOption.index。 */
export interface TermMenuSelect {
  sessionId: string
  menuId: string
  optionIndex: number
  /** 带上它才会收到 term.menu.result；旧 relay / 旧 daemon 不认也不回。 */
  requestId?: string
  /** 点的是 kind=free_text 的选项时要填的内容；其它项带了会被拒。 */
  text?: string
  /** 多选要勾上的选项编号；单选带了会被拒。 */
  picks?: number[]
}

/**
 * 点选的结局回执。applied=按键已写进终端（菜单有没有收起以记录为准）；failed 的 reason 是原因码，只回码不回文案，
 * 页面按码查文案且必须有兜底；unconfirmed=等不到那台电脑的回应。
 */
export interface TermMenuResult {
  sessionId: string
  menuId?: string
  requestId: string
  result: 'applied' | 'failed' | 'unconfirmed'
  reason?: string
}

export interface TurnDelta {
  sessionId: string
  text: string
}

export type ToolKind = 'read' | 'edit' | 'exec' | 'write' | 'other'

export interface ToolCall {
  sessionId: string
  kind: ToolKind
  target: string
  summary?: string
}

/**
 * 工具执行结果。不再是 ToolCall 别名——原实现把工具实际输出
 * （命令 stdout / 读取内容 / grep 命中 / 文件 diff）整段丢弃，web 完全看不到。
 *
 * 安全 / 审计红线：命令原文 / 结果**不截断美化**——它是审批与审计依据。本结构只对「展示」做截断：
 *  - output/diff 是截断后的展示片段（超上限截断，避免撞 4MB 帧 + 落库膨胀 + 慢连接断）；
 *    truncated=true 时 web 显「已截断、共 fullBytes 字节」，按需经 dataRef 拉全文。
 *  - dataRef 非空 = 全文已暂存到 relay blob（owner 守门），web 按需拉全文，审计 / 全文不丢。
 * Go 侧镜像见 internal/wire/events.go ToolResult（逐字段对齐，改一处改两处）。
 */
export interface ToolResult {
  sessionId: string
  kind: ToolKind
  target: string
  summary?: string
  isError?: boolean
  output?: string
  diff?: string
  truncated?: boolean
  fullBytes?: number
  dataRef?: string
}

/**
 * 权限请求 —— 归一化的审批闸门事件。
 * command 是原文，前端须完整展示，保留其中的空白和标点。
 */
export interface PermissionRequest {
  reqId: string
  sessionId: string
  machineId?: string
  vendor?: string
  workspace?: string
  action: string
  command: string
  danger: boolean
  hint?: string
}

/**
 * 「记住，同类不再问」命中后自动放行 / 拒绝的审计事件。
 * daemon 命中会话级 remembered 表时不发 permission.request，直接回应 agent，但发此事件
 * 供 relay 落 audit + 直播 web（**不进审批 Inbox**，已被自动决断）。command 是原文，不截断。
 */
export interface PermissionAuto {
  reqId: string
  sessionId: string
  machineId?: string
  vendor?: string
  action: string
  command: string
  decision: Decision
  classKey?: string
}

/** AskUserQuestion 一个问题的一个可选项。 */
export interface QuestionOption {
  label: string
  description?: string
  /** 选项的预览原文，等宽显示；只有单选题带，daemon 已截到 ≤ 40 行、≤ 4096 字节，截过的以「…」收尾。 */
  preview?: string
}

/** AskUserQuestion 的一道题。text=问题文本（答案 key 用它）。 */
export interface Question {
  text: string
  header?: string
  multiSelect?: boolean
  /** 这道题允许「自己填写」（提问卡的题带它）。 */
  free?: boolean
  options: QuestionOption[]
}

/**
 * agent 调 AskUserQuestion 发起的交互提问。
 * 与 PermissionRequest 区分：不是 allow/deny，而是给用户的多选题——web 渲染成可点选选项，
 * 用户选定后经 question.answer 回传、agent 据此续跑（**不进审批 Inbox**）。
 */
export interface QuestionRequest {
  reqId: string
  sessionId: string
  machineId?: string
  vendor?: string
  questions: Question[]
}

/**
 * 一个 turn 的 token 用量。
 * 来源 = Claude Code stream-json `result.usage`（本机 claude 2.1.183 实测，
 * daemon 把 snake_case 原文映射成此处 camelCase。
 */
export interface Usage {
  inputTokens?: number
  outputTokens?: number
  cacheReadTokens?: number
  cacheCreationTokens?: number
}

/** 用户已提交下一轮输入；relay 合成并广播，作为跨客户端一致的 turn generation 边界。 */
export interface TurnStarted {
  runId?: string
  sessionId: string
  /** relay 分配；缺省兼容旧 relay / 历史帧。 */
  generation?: string
  openedBy?: string
}

/**
 * 一个 turn（一问一答轮次）完成；会话仍存活、可接下一句。
 *
 * 用量字段：claude `result` 自带成本 / 用量 / 上下文窗口，随 turn 收尾透出，
 * web 据此显「用量 / 成本 / 上下文占用」（常驻面板，胜过 TUI 临时 /usage 弹窗）。
 *  - usage：本 turn token 用量（缺省=无数据）。
 *  - totalCostUsd：本 turn 累计成本（美元）。
 *  - contextWindow：该模型上下文窗口总量。
 *  - contextUsed：本 turn 实际进上下文的 token 数（input+cacheRead+cacheCreation），/contextWindow 算占用率。
 */
export interface TurnDone {
  runId?: string
  failure?: TurnFailure
  sessionId: string
  /** relay 绑定到对应 turn.started；缺省按旧协议处理。 */
  generation?: string
  code?: string
  message?: string
  usage?: Usage
  totalCostUsd?: number
  contextWindow?: number
  contextUsed?: number
  /** 这一轮结束时仍在跑的后台工作；非空 = 一轮结束但后台还在跑。 */
  background?: BackgroundTask[]
  /** 这一轮因模型侧错误结束；缺省 = 正常结束。Go 侧镜像见 internal/wire/events.go ModelStop。 */
  modelStop?: ModelStop
  /** 结束原因是「这个账号用不了这个模型」时的模型名（填进文案的 {model}）。 */
  model?: string
  /** 原生那一行原文；网页放进「详情」折叠并截前 200 字，relay 不拼文案。 */
  detail?: string
}

/** 模型报错的类别：general 容量/额度/账号 · transient 单次断流 · needs_action 要换做法 · unknown 未识别。 */
export type ModelStopClass = 'general' | 'transient' | 'needs_action' | 'unknown'
export type ModelStopCode = 'capacity' | 'quota' | 'account' | 'login' | 'stream' | 'context' | 'request' | 'unknown'

/** 只放归一码与原生结构化值，不放文案；界面文案按 class / code 查表，查不到走兜底。 */
export interface ModelStop {
  vendor: string
  class: ModelStopClass
  code: ModelStopCode
  native?: string
  turnRef?: string
  excerpt?: string
  at: string
}

export interface BackgroundTask {
  type?: string
  status?: string
  description?: string
}

/**
 * turn 进行中的增量用量。
 * 与 TurnDone.usage（收尾总量）区分：这是过程实时值，供「运行中」status bar 显 ↓N（对标 TUI live status）。
 * turnOutputTokens 是本 turn 至今累计输出 token（daemon 跨 message_delta 累加、单调增长）；
 * inputTokens 是最近一条 message_delta 的输入规模。Go 侧镜像见 internal/wire/events.go UsageDelta。
 */
export interface UsageDelta {
  sessionId: string
  turnOutputTokens?: number
  inputTokens?: number
}

/** 一条任务的状态：claude TodoWrite 实测 enum。 */
export type TodoStatus = 'pending' | 'in_progress' | 'completed'

/**
 * 任务清单的一项。字段名按 claude TodoWrite input.todos[] 实测：
 * content（祈使式任务文本）、status（三态）、activeForm（进行时态文案）。
 */
export interface TodoItem {
  content: string
  status: TodoStatus
  activeForm?: string
}

/**
 * agent 任务清单的一次全量更新。
 * 来自 claude TodoWrite 工具：每次给完整当前清单（非增量），web 收到即整张替换渲染带 ◻/◐/✅ 状态。
 * Go 侧镜像见 internal/wire/events.go TodoUpdate（逐字段对齐，改一处改两处）。
 */
export interface TodoUpdate {
  sessionId: string
  todos: TodoItem[]
}

export interface SessionDone {
  exitStatus?: number
  runId?: string
  sessionId: string
  code?: string
  message?: string
}

/**
 * 会话挂起·可重连（[修 #13]）：daemon 离线但会话槽未真结束（EndedAt=nil），web 显「离线·重连中」而非
 * 「已结束」。daemon 回来即复活（relay 重发 session.started）。
 */
export interface SessionSuspended {
  sessionId: string
  machineId?: string
  code?: string
  message?: string
}

export interface ErrorEvent {
  sessionId?: string
  code?: string
  message: string
}

/**
 * 子进程「会话没起来 / 异常退出」的上行错误。
 * 与 ErrorEvent 区分：session.error 专指会话压根没起来 / 进程崩了，带 stderrTail / 退出码。
 */
export interface SessionError {
  runId?: string
  /** Optional positive integer seconds before retry. */
  retryAfterSeconds?: number
  /** Echoes session.start.requestId for startup failures. */
  requestId?: string
  sessionId?: string
  machineId?: string
  code?: string
  detail?: { arg: string }
  hostKey?: SSHHostKeyFacts
  message: string
  stderrTail?: string
}

export interface SSHHostKeyFacts {
  algorithm: string
  fingerprint: string
  trustedAlgorithm?: string
  trustedFingerprint?: string
}

export interface TerminalTarget {
  kind: 'device' | 'server' | 'host'
  name: string
  user?: string
  address?: string
}

/** Redacted shell metadata. at is Unix milliseconds. Empty text and at=0 indicate a prompt before any known command. */
export interface LastCommand {
  text: string
  running: boolean
  exitCode?: number
  at: number
}

/** session.last_command travels from daemon to relay. Web reads it in the session snapshot. */
export interface SessionLastCommand {
  sessionId: string
  lastCommand: LastCommand
}

// 工作区目录浏览器。
export interface DirEntry {
  name: string
  isDir: boolean
}
export interface DirListRequest {
  reqId: string
  machineId: string
  path?: string
}
/**
 * DIR_LIST_MAX_SERVE_MS —— daemon 对一次目录 / git 扫描请求的响应硬顶（Go 侧
 * `wire.DirListMaxServeMillis` 的镜像，改一处改两处）。
 *
 * 🔴 这条链上有三个各自独立的等待：daemon 的「预算 + 宽限」、web 的 DIR_LIST_TIMEOUT_MS、
 * relay 的 internalDirListTimeout。不变量是 **daemon 硬顶 ≤ 本值 < web 超时 < relay 内部超时**。
 * 谁比 daemon 先放弃，用户拿到的就是一句「超时」，而不是那份本来会到的部分结果——
 * 而三个常量分散在两种语言里，单独改小任何一个都不会有人变红。
 */
export const DIR_LIST_MAX_SERVE_MS = 6000

export interface DirListResponse {
  reqId: string
  machineId?: string
  path: string
  parent?: string
  entries: DirEntry[]
  /** 盘符/卷根列表（仅 Windows 非空，如 ["C:\\","D:\\"]）：供目录浏览器渲染盘符切换条。Unix 恒空/缺省。 */
  volumes?: string[]
  error?: string
  /**
   * error 的稳定语义码：`dir_timeout` / `bad_path` / `not_authorized` /
   * `read_failed`。
   *
   * 🔴 error 是中文原文，它会原样显示给用户——英文界面下就是一句中文；而这里此前还拿
   * `error.includes('超时')` 判断是不是超时，措辞一改判断就失效。界面按码查自己语言的文案，
   * 认不出的码（旧 daemon 不带码）回落显示 error 原文。
   */
  errorCode?: string
  /** git 仓库扫描结果（mode=git）；普通浏览/旧 daemon 恒缺省（web 回落浏览视图）。 */
  repos?: GitRepoEntry[]
  /** git 扫描命中预算上限（时长/目录数/仓数），列表可能不全（诚实标注）。 */
  truncated?: boolean
}

/** git 仓库扫描一项：按活跃度（.git 修改时间）倒序。 */
export interface GitRepoEntry {
  name: string
  path: string
}

// 会话工作区 git 状态卡：与 Go wire GitStatus* 同源（改一处改两处）。
// web 只带 reqId+sessionId；machineId/workspace 由 relay 权威覆写（客户端自报不被信任）。
export interface GitStatusRequest {
  reqId: string
  sessionId: string
}
export interface GitStatusResponse {
  reqId: string
  sessionId?: string
  machineId?: string
  workspace?: string
  /** false 是诚实态（工作区不是 git 仓）而非错误。 */
  isRepo: boolean
  branch?: string
  detached?: boolean
  /** 区分「无上游分支」与「ahead/behind 恰为 0」——无上游不显同步计数。 */
  hasUpstream?: boolean
  ahead?: number
  behind?: number
  staged?: number
  unstaged?: number
  untracked?: number
  lastCommitShortSha?: string
  lastCommitSubject?: string
  /** 本地分支名列表：供分支选择器 + 切换白名单校验；空/旧 daemon 缺=只显当前分支。 */
  localBranches?: string[]
  /**
   * 远端分支名列表：形如 `origin/release/v0.6.3`，daemon 已剔 `origin/HEAD`。
   * 与 localBranches 并存而非合并——消费方据此区分「本地已有」（直切）与「仅远端有」（建跟踪分支）。
   * 空 / 旧 daemon 缺该字段 → 诚实降级为旧行为（只显本地分支）；**不得把空当「远端无分支」**，
   * 否则会退回把远端分支误判成新建分支的老缺陷（R4）。
   */
  remoteBranches?: string[]
  /** 采集失败错因（git 未装 / 子进程超时等）；超时兜底仍可能带回 branch（尽力而为）。 */
  error?: string
}

// 会话 git 卡受控写命令：与 Go wire GitExec* 同源（改一处改两处）。
// web 只带 reqId+sessionId+op(+branch)；machineId/workspace 由 relay 权威覆写 + grantee 禁写守门。
// sync：复合「真·一键同步」——daemon 内 pull --ff-only（fetch+快进）→ push。
// 取代旧「web 用陈旧 behind 计数猜单向 pull/push」；分叉/非快进 daemon 回 refused=diverged 交终端。
// switch-create：git switch -c 新建分支——daemon 在 agent sandbox 之外直执行，
// 绕开 codex workspace-write 的 `.git` 只读 → 审批升级 → guardian 审查超时链。
export type GitExecOp = 'fetch' | 'pull' | 'push' | 'switch' | 'switch-create' | 'sync'
export interface GitExecRequest {
  reqId: string
  sessionId: string
  op: GitExecOp
  /** 仅 switch：目标本地分支名（须已存在本地分支，daemon 白名单校验）。 */
  branch?: string
}
export interface GitExecResponse {
  reqId: string
  sessionId?: string
  machineId?: string
  workspace?: string
  op?: GitExecOp
  /** 已执行。 */
  ok?: boolean
  /** 未执行原因：clean=脏树自查拒（回退注入）/ whitelist=子命令或分支非法 / scope=relay 拒（grantee 禁写）/ timeout /
   *  diverged=仅 sync：本地与上游分叉或 push race 非快进，快进不可、需终端 rebase（web 转注入 rebase，不甩 git 原文）。 */
  refused?: 'clean' | 'whitelist' | 'scope' | 'timeout' | 'diverged'
  /** 执行后重采的同步数（成功时反映归零）。 */
  ahead?: number
  behind?: number
  /** 执行失败人读错因。 */
  error?: string
}

// 智能体订阅额度独立于单会话的 TurnDone.usage。
// 对齐 Go internal/wire/agent_quota.go；缺失的 window duration/reset 必须保持缺失，不补 0。
export interface AgentQuotaRequest {
  reqId: string
  sessionId: string
  force?: boolean
  /** 只有额度芯片里的「刷新」填 user：有些智能体的额度只在用户点刷新时才读。 */
  trigger?: 'user'
}

export type AgentQuotaStatus = 'ok' | 'unsupported' | 'unavailable' | 'not_logged_in' | 'timeout'

export interface AgentQuotaWindow {
  source?: string
  windowDurationMins?: number
  usedPercent: number
  /** Unix seconds（Go wire int64）。 */
  resetsAt?: number
  /** 第三方 CLI 报告额度不限时；usedPercent 不得按普通 0% 呈现。 */
  unlimited?: boolean
}

export interface AgentQuotaBucket {
  id?: string
  name?: string
  windows: AgentQuotaWindow[]
}

/** 账户余额（DeepSeek）：币种 + 十进制字符串金额，原值不换算。 */
export interface AgentQuotaBalance {
  currency: string
  amount: string
  exhausted?: boolean
}

export interface AgentQuotaResponse {
  reqId: string
  sessionId: string
  machineId?: string
  agent?: string
  vendor?: string
  status: AgentQuotaStatus
  fetchedAtMs?: number
  cached?: boolean
  stale?: boolean
  buckets?: AgentQuotaBucket[]
  balances?: AgentQuotaBalance[]
  errorCode?: string
  message?: string
}

// ── 跨机委派路由：与 Go internal/wire/events.go 的 Remote* 同源（改一处改两处）。
// web 暂不消费（授权中心 UI 在），此处仅镜像 schema。安全红线：originMachineId/originActor 是 daemon
// 自报，relay 以连接登记身份为准，originActor 绝不用于授权判定（仅审计留证）。

/** 跨机委派动作维度（授权判定 + 审计），对齐 Go wire.RemoteAction*。 */
export type RemoteAction = 'remote_exec' | 'remote_agent' | 'remote_list'

/** 跨机响应结果状态，对齐 Go wire.RemoteStatus*。'rejected'= park 等审批期间用户明确拒绝（终态）。 */
export type RemoteStatus = 'ok' | 'op_password_required' | 'denied' | 'error' | 'rejected' | 'target_not_found' | 'machine_online'

export interface RemoteExecRequest {
  sessionId?: string
  reqId: string
  originMachineId?: string
  targetMachineId: string
  originActor?: string
  command: string
  timeoutMs?: number
}
export interface RemoteExecResponse {
  resolvedMachineId?: string
  reqId: string
  originMachineId?: string
  targetMachineId?: string
  status: RemoteStatus
  stdout?: string
  stderr?: string
  exitCode?: number
  effectiveTimeoutMs?: number
  outputIncomplete?: boolean
  error?: string
}
export interface RemoteAgentRequest {
  keySource?: AgentKeySource
  keyVersion?: AgentKeyVersion
  sessionId?: string
  reqId: string
  originMachineId?: string
  targetMachineId: string
  originActor?: string
  agent?: string
  prompt: string
  /** 单次花费上限（美元）；0 / 缺省 = 不限。 */
  maxBudgetUsd?: number
}
export interface RemoteAgentResponse {
  /** Only deepseek-harness reports this; false with dsh_key_unavailable means DSH never started. Missing means unknown, not false. */
  dshStarted?: boolean
  reqId: string
  originMachineId?: string
  targetMachineId?: string
  status: RemoteStatus
  result?: string
  error?: string
  errorCode?: string
  detail?: { arg: string }
  unappliedOptions?: string[]
  unappliedDetails?: UnappliedDetail[]
  /** 本次花费（美元）；这家不报花费时缺省。 */
  costUsd?: number
}
export interface RemoteListRequest {
  reqId: string
  originMachineId?: string
  originActor?: string
}
export interface RemoteMachinePurpose {
  name: string
  noDispatch?: boolean
}
export interface RemoteMachineInfo {
  customAgentsRev?: number
  agentDetails?: AgentInfo[]
  fileDescriptors?: FileDescriptorUsage
  machineId: string
  hostname?: string
  /** 用户给这台电脑标的用途（可多个）；旧 relay 不下发。 */
  purposes?: RemoteMachinePurpose[]
  /** 任一用途打开「不派活」即为 false；旧 relay 不下发。 */
  dispatchable?: boolean
  online: boolean
  agents?: string[]
  /** true 才表示 upgradeWaitingSessions 是这台电脑自己报的清单长度；缺省 = 还不知道，不要把缺省的 0 当成 0 个。 */
  upgradeWaitingKnown?: boolean
  updateWaitingFor?: UpdateWaitReason[]
  legacyData?: string[]
}
export interface RemoteListResponse {
  reqId: string
  machines?: RemoteMachineInfo[]
  error?: string
}

// ── agent 主动评审通道：与 Go internal/wire/review.go 逐字段对齐（改一处改两处）。
// 语义是「agent 问真人一个问题并等答案」——合作式、opt-in，不解析 PTY 协议、不恢复强制逐条审批卡。
// 红线（G1）：评审超时诚实报超时、**绝不默认放行**；machineId 由 relay 按连接登记身份补全（daemon 自报不被信任）。

/** 评审终态（review.resolved.status），对齐 Go wire.ReviewStatus*（跨语言稳定字符串）。 */
export type ReviewStatus = 'answered' | 'timeout' | 'cancelled' | 'expired' | 'withdrawn'

// ── 网页持久待决项 ──

/**
 * 待决项状态。expired（到了发问时给的期限）与 withdrawn（发问方或用户本人撤下）都**不是拒绝**；
 * 拒绝是用户的一种答复，落在 answered。
 */
export type DecisionStatus = 'pending' | 'answered' | 'expired' | 'withdrawn'

/** 发问方：session = 会话里的智能体，agent = 远程智能体，product = 生态产品。name 为可读名。 */
export interface DecisionAsker {
  kind: 'session' | 'agent' | 'product'
  name: string
}

/** 页面类待决项要看的那一页（`kind=view`）；`revision` 只计内容合并，供字段级合并取新者。 */
/** 评审重点里的一条：要看什么，以及可选的落点（站内路径）。与 internal/wire/debug_tunnel_request.go 的 ReviewFocusItem 对齐。 */
export interface ReviewFocusItem {
  text: string
  path?: string
}

/** 智能体请用户看调试页时附的评审重点。没有标题字段：小标题由界面固定给出。 */
export interface ReviewFocus {
  items: ReviewFocusItem[]
}

export interface DecisionViewPage {
  review?: DecisionViewReview
  availability?: 'ended'
  port: number
  path?: string
  title?: string
  note?: string
  /** 没附评审重点就不带；界面两处（待决卡、调试面板）都不画空段。 */
  reviewFocus?: ReviewFocus
  machineId: string
  machineLabel?: string
  agent?: string
  revision: number
}

/**
 * 一条等你决定的事（GET /v1/decisions、POST /v1/decisions/:id/answer|dismiss 与 WS decision.updated 的载荷）。
 * id 即评审请求的 reqId，所以会话页的评审卡与「等你决定」是同一件事。
 */
/** 一个会话档案的用量：只算正在用的文件版本，回收站里的不算。state 由服务端按用量现算。 */
export interface DossierUsage {
  usedBytes: number
  limitBytes: number
  /** 能加大到的最大值。 */
  maxLimitBytes: number
  /** 回收站里属于这个会话的字节（不计入 usedBytes）。 */
  trashBytes: number
  /** usedBytes 里属于文字类文件的部分。 */
  essentialBytes: number
  state: 'ok' | 'near' | 'full'
  /** 现在能申请到的下一档；还没到可申请的用量、或已是最大时不带。 */
  nextLimitBytes?: number
  /** 有一张待你决定的加大卡时带它的编号。 */
  expandDecisionId?: string
}

export interface DossierLargeFile {
  path: string
  /** 该路径全部正在用的版本合计。 */
  bytes: number
  versions: number
}

/** 加大卡的内容（kind=dossier_expand）。 */
export interface DossierExpandAsk {
  actionId: string
  codename: string
  /** 建卡时的用量与上限。 */
  usedBytes: number
  limitBytes: number
  /** 答「加大」后的上限。 */
  nextLimitBytes: number
  round: number
  /** 占用最多的前 5 个文件。 */
  largest: DossierLargeFile[]
  /** 其余文件个数。 */
  moreFiles: number
  /** 主持写的理由；你自己在网页里加大时没有。 */
  reason?: string
}

export interface DecisionView {
  id: string
  customAgent?: {
    machineId: string
    machineName: string
    op: 'upsert' | 'remove'
    id?: string
    name: string
    command: string[]
  }
  /**
   * 缺省 = ask（旧 relay 不带）；view = 智能体想请你看一眼的页面（`vw_` 开头的编号）；
   * criteria_change = 主持申请修改行动的达成条件（`cc_` 开头）；secret = 智能体请你粘贴一个密钥（卡号就是密钥请求号，`sr_` 开头）；
   * action_ask = 托管行动里在等你答复的提问（`aq_` 开头）；
   * workflow = 受控工作流行动停下来等你的那一步（`wp_` 开头）；access = 接入请求与跨机单条待授权（`at_` / `az_` 开头）；
   * storage_cleanup = 智能体想清理一批文件、等你本人确认（归仓；卡上列出文件与引用，确认前什么都不会动）；
   * dossier_expand = 主持请你决定是否加大会话档案（卡号 `av_dexp_` 开头，数据在 dossierExpand；只有本人能答）；
   * agent_key.fill / agent_key.stop = 智能体请你填写 / 更换、或停止使用 DeepSeek 密钥（数据在 agentKey）；
   * ops_call = 运维服务上等你本人（团队：管理员）确认的一件事、或请你去连接一家服务、或开机后没接入的服务器（卡号 `mx_` 开头，数据在 opsCall）。后端以后加的新种类也会走这个字段，所以界面遇到认不得的种类要有兜底（见 decisionKindOf）。
   */
  kind?: 'ask' | 'view' | 'criteria_change' | 'release' | 'secret' | 'action_ask' | 'workflow' | 'access' | 'storage_cleanup' | 'agent_key.fill' | 'agent_key.stop' | 'machine_removal' | 'machine_merge' | 'acceptance_plan' | 'server_access' | 'ops_switch' | 'custom_agent' | 'create_confirm' | 'media_quote' | 'dossier_expand' | 'machine_quota' | 'secret_mode' | (string & {})
  /** 只在 kind=view 时有：要看的那一页。 */
  view?: DecisionViewPage
  /** 只在 kind=view 时有：提醒首次真正出现在用户屏幕上的时刻（展示遥测，不是看过的证据）。 */
  surfacedAt?: string
  /** 只在 kind=view 且已撤回 / 已过期时有：这条请求不再等你的时刻；旧记录没有记下时不带。 */
  resolvedAt?: string
  status: DecisionStatus
  question: string
  options?: string[]
  /**
   * 只有云鸢自拟的五类封闭卡（同意才执行 / 强制结束 / 放弃一条达成条件 / 这次不做 / 修改达成条件）带，与 options 同长同序；
   * 界面按码出本语言的选项文案、点选回码。智能体自己发的卡不带，选项照原文显示、回原文。
   */
  optionCodes?: string[]
  context?: string
  sessionId?: string
  /** 这条待决项属于哪条行动（目前只有行动主持发问时带）；概览场景据此只数本行动的。 */
  taskId?: string
  machineId?: string
  sessionTitle?: string
  asker: DecisionAsker
  goal?: string
  createdAt: string
  expiresAt?: string
  answer?: string
  /** 已答复且答的是 optionCodes 里某一项时带：界面据此显示该选项的本语言文案，而不是库里存的原文。 */
  answerCode?: string
  answeredAt?: string
  answeredBy?: 'user'
  /** 只在 withdrawn 时有：asker = 发问方撤回；user = 用户本人撤下。 */
  withdrawnBy?: 'asker' | 'user' | 'relay'
  /** 答复送回发问会话的账：尝试过几次（暂时失败才累加）。 */
  deliveryAttempts?: number
  /** 不再送了的原因：update_required = 对方电脑需更新（更新后自动补送）；gave_up = 多次没送到已停止重试。界面按码出文案，认不得的码不显示。 */
  undeliverable?: 'update_required' | 'gave_up' | (string & {})
  /** 只在 kind=criteria_change 时有：这次申请改了什么。 */
  criteria?: CriteriaChangeView
  /**
   * 只在「同意才执行」的决定上有（主对话想在行动里开一个成员 / 想把同时在跑的上限调高）：
   * 卡片据此按界面语言出话、给「同意 / 不同意」两个按钮；options[0] 是同意、options[1] 是不同意。
   */
  approval?: DecisionApproval
  /** 只在 kind=release 时有：哪次发布需要确认，以及确认的是发布还是退回（`rlc_` / `rlr_` 开头）。 */
  release?: DecisionReleaseAsk
  /** 只在 kind=secret 时有：谁想要什么密钥、用来做什么（只有元数据，没有值）。 */
  secret?: DecisionSecret
  /** 只在 kind=action_ask 时有：哪场行动问的、云鸢自己发的问的码（领队 / 执行体写的原文在 question / options 里）。 */
  actionAsk?: DecisionActionAsk
  /** 只在 kind=workflow 时有：哪场行动、在等什么、这一次能给哪些回应（领队写的问题原文在 question 里）。 */
  workflow?: DecisionWorkflow
  /**
   * 只在 kind=access 时有（`at_` 接入请求 / `az_` 跨机单条待授权；汇流 DC-5b）。WS 帧不带 text / reason，
   * 网页收到 pending 帧后按卡号 GET /v1/decisions/:id 拉完整内容；终态卡只带最小元数据。
   */
  access?: DecisionAccess
  /** 服务器远程命令的访问请求；摘要只用于核对，不显示。 */
  opsSwitch?: OpsSwitchAsk
  serverAccess?: DecisionServerAccess
  /**
   * 只在 kind=storage_cleanup 时有：智能体发起、等你本人确认的那张清理票（与 GET /v1/storage/cleanup/:id 同一份，
   * 确认之后带作业与逐项结果）。卡号就是票号。
   */
  storageCleanup?: Cleanup
  /** 只在 kind=dossier_expand 时有：哪个会话想把档案加大到多少、现在用了多少、占用最多的文件。 */
  dossierExpand?: DossierExpandAsk
  /** kind 为 agent_key.fill 或 agent_key.stop 时附带 AgentKeyDecision。 */
  agentKey?: AgentKeyDecision
  /** 只在 kind=machine_removal 时有：智能体预览出来、等你本人确认的「移除离线电脑」（卡号 `mr_` 开头）。 */
  machineRemoval?: RemovalPreview
  /** 只在 kind=machine_merge 时有：智能体预览出来、等你本人确认的「合并到新电脑」（卡号 `mg_` 开头）。 */
  machineMerge?: MergePreview
  /** 只在 kind=acceptance_plan 时有：验收应用待你确认的验收方案（卡号 `apc_` 开头；只有本人在网页上能答）。 */
  acceptancePlan?: DecisionAcceptancePlan
  /** 只在 kind=create_confirm 时有：创作里等你本人确认的一件事（卡号 `cfm_` 开头；只有本人在网页上能答）。 */
  createConfirm?: CreateConfirmView
  /** 只在 kind=media_quote 时有：平台出图等生成费用，等你本人批准（卡号 `pmq_` 开头；只有本人在网页上能答）。 */
  mediaQuote?: MediaQuoteView
  mcpChange?: MCPChangePreview
  skillChange?: SkillChangePreview
  /** 只在 kind=ops_call 时有：运维卡（卡号 `mx_` 开头）。 */
  opsCall?: OpsCallView
  /** 只在 kind=machine_quota 时有：一台电脑因名额已满 / 会员到期没能接入（卡号 `qf_` 开头；只有本人在网页上能忽略）。 */
  machineQuota?: DecisionMachineQuota
  /** 只在 kind=secret_mode 时有：一个对话当前的模式不能接收存好的密钥，卡上给可换的模式（卡号 `sm_` 开头；只有本人在网页上能答）。 */
  secretMode?: DecisionSecretMode
}

/** 名额卡（kind=machine_quota）的内容。os 旧 daemon 不带时为空串；max 为 0 表示团队版授权还没生效。 */
export interface DecisionMachineQuota {
  hostname: string
  os: string
  reason: 'machine_quota_exceeded' | 'subscription_expired'
  maxMachines: number
  currentMachines: number
  upgradable: boolean
  attemptAt: number
}

/** 换档卡（kind=secret_mode）里的一个可换的模式；label 是服务端给的档位原名，界面按智能体与档位另查本语言文案。 */
interface DecisionSecretModeOption {
  mode: string
  label: string
}

/**
 * 换档卡（kind=secret_mode）的内容。reason 取值 permission_mode / agent / os / agent_version（认不得的值只不写原因句）；
 * resumable 为 false 或 modes 为空时卡上只有「知道了」；lastError 是受理前被拒的码。
 */
export interface DecisionSecretMode {
  sessionId: string
  sessionTitle: string
  machineId: string
  machineName: string
  agent: string
  name: string
  purpose?: string
  reason: string
  currentMode: string
  modes: DecisionSecretModeOption[]
  recommended?: string
  resumable: boolean
  lastError?: string
}

/** 网页声明认得群聊实时帧（group.event）；值与后端 wire.CapGroupsV1 一致。 */
export const CapGroupsV1 = 'groups.v1'
/** 网页声明认得自动化实时帧（bot.event）；值与后端 wire.CapBotsV1 一致。 */
export const CapBotsV1 = 'bots.v1'

export interface MCPServicesChanged {
  sessionIds: string[]
  rev: string
}

export type MCPSource = 'org' | 'team' | 'user'

export interface MCPServicesList {
  limitsManageable?: boolean
  rev: string
  tools: MCPServiceTool[]
  omitted?: number
  skills: MCPSkillIndex[]
  skillsOmitted?: number
  addonTools?: string[]
  addonToolsComplete?: boolean
}

export interface MCPServiceTool {
  name: string
  service: string
  serviceTitle: string
  source: MCPSource
  title?: string
  description: string
  inputSchema: Record<string, unknown>
  readOnly?: boolean
  needsBinding?: boolean
  plugin?: string
}

export interface MCPSkillIndex {
  name: string
  title: string
  summary: string
  source: MCPSource
}

export interface MCPServicesCall {
  name: string
  arguments?: Record<string, unknown>
}

export interface MCPServicesDenied {
  machine?: string
  machineState?: 'deployment_off' | 'removed' | 'shared' | 'offline' | 'outdated' | 'egress_off'
  window?: 'binding_minute' | 'user_minute' | 'user_day'
  retryAfterSec?: number
  code: string
  field?: string
  service?: string
  tool?: string
  bindUrl?: string
  next: string
  use?: string
  retryable?: boolean
}

export interface MCPChangeTool {
  name: string
  access: string
  readOnly: boolean
  before?: MCPChangeTool
}

export interface MCPChangeDeletes {
  bindings: number
  grants: number
}

export interface MCPChangeResult {
  status: 'applied' | 'rejected' | 'failed'
  code?: string
  serviceId?: string
}

export interface MCPLimitValues {
  maxUserServices: number
  bindingCallsPerMin: number
  userCallsPerMin: number
  userCallsPerDay: number
}

export interface MCPChangeLimits {
  version: number
  before: MCPLimitValues
  after: MCPLimitValues
  recommended: MCPLimitValues
}

export interface MCPChangeEgress {
  machine: string
  before?: string
  plain?: boolean
}

export interface MCPChangePreview {
  egress?: MCPChangeEgress
  checkAfterConfirm?: boolean
  extraHosts?: string[]
  limits?: MCPChangeLimits
  op: string
  scope: string
  scopeName: string
  serviceId?: string
  name: string
  displayName: string
  endpoint?: string
  authKind?: string
  outcome?: 'ready' | 'member_binding'
  tools?: MCPChangeTool[]
  audience?: string[]
  member?: string
  tool?: string
  deletes?: MCPChangeDeletes
  shadows?: string[]
  audienceMembers?: string[]
  shadowMembers?: { team: string; count: number }[]
  previewHash: string
  result?: MCPChangeResult
}

export interface SkillChangePreview {
  op: string
  scope: string
  scopeName: string
  skillId?: string
  name: string
  title: string
  summary: string
  body?: string
  bodyBefore?: string
  toolRefs?: string[]
  publish?: string
  teamName?: string
  audienceMembers?: string[]
  previewHash: string
  result?: MCPChangeResult
}

export interface MediaQuoteView {
  quoteId: string
  requestDigest: string
  kind: 'image' | 'video' | 'speech' | 'music' | (string & {})
  title?: string
  description?: string
  product: string
  estimatedPoints: number
  maxPoints: number
  funding?: { available: number; shortfall: number }
  expiresAt: string
}

/** 创作确认卡携带报价明细或删除说明。创作服务按账号语言生成文案，网页只负责展示。 */
export interface CreateConfirmView {
  /** 创作服务的确认单号，可对应报价单或删除单。 */
  ref: string
  subject: 'quote' | 'delete' | 'delete_series' | 'edit'
  tool: 'image' | 'site' | 'music'
  /** 一行概述，如「插画 · 1:1 · 4 张」。 */
  summary: string
  /** 总额（按用量结算的是上限）。 */
  points: number
  timePoints?: number
  pricing: 'fixed' | 'capped' | 'none'
  funding: { renewable: number; permanent: number; shortfall: number }
  /** 删除单时有：要删的作品名。 */
  workTitle?: string
  /** 只在 subject=delete_series 时有：这一组的张数与其中已分享的张数。 */
  count?: number
  shared?: number
  cardVersion: number
  digest: string
  expiresAt: string
  runOn?: 'cloud' | 'own'
  computerName?: string
  /** 你的原话；实际会用来画 / 改的描述；这段描述是怎么来的（理过 / 轻补 / 没改动 / 按原话 / 你改过 / 没来得及理）。 */
  prompt?: string
  effectivePrompt?: string
  polishState?: 'polished' | 'light' | 'unchanged' | 'verbatim' | 'edited' | 'fallback' | (string & {})
  /** 只在 subject=edit 时有：原图、圈出区域的蒙版（短时有效的签名地址）与怎么改。 */
  edit?: { sourceUrl: string; maskUrl: string; instruction: string }
  /** 这次是照着哪张参考图画：自己上传的 / 自己的某件作品；缩略图是短时有效的签名地址。 */
  reference?: { kind: 'upload' | 'work'; title?: string; thumbUrl?: string }
  /** 只在 tool=music 的报价里有：这首歌的名字、风格与人声（词表 id）、歌词与来历、一次出几版。 */
  music?: { title: string; styles: string[]; vocal: string; lyrics: string; lyricsSource: 'user' | 'written' | 'polished' | (string & {}); versions: number }
}

export interface DecisionServerAccess {
  action: string
  detail: string
  serverId: string
  serverName: string
  command: string
  cwd: string
  commandDigest: string
}

/** 验收方案卡里的一条验收项。redline 是草稿提议，卡上可以改。 */
export interface AcceptancePlanItem {
  id: string
  statement: string
  ownership: 'agent' | 'cli' | 'human' | (string & {})
  verifyStage: 'pre_release' | 'post_release' | (string & {})
  redline: boolean
}

/** 云服务器权限卡内容（全是字符串）：只有显示用的元数据，没有任何登录信息。cwd 可能是空串；commandDigest 只用于对账，不上界面。 */

/** 验收方案卡内容（验收应用待确认请求的投影）。答复要带上卡上这一份的 confirmationId + cardVersion + digest。 */
export interface DecisionAcceptancePlan {
  confirmationId: string
  project: string
  projectName: string
  version: string
  digest: string
  cardVersion: number
  round: number
  expiresAt?: string
  items: AcceptancePlanItem[]
  /** 方案条目超过卡上能列的条数：只列前 50 条，其余去验收应用看。 */
  itemsTruncated?: boolean
  webUrl?: string
}

/** kind=access 的来源 / 目标：machine = 一台电脑，agent = 一把远程凭据，session = 发起接入的那个对话。 */
export interface DecisionAccessParty {
  id: string
  name: string
  kind: 'machine' | 'agent' | 'session' | (string & {})
}

/** sub=enroll 卡上没批成时的原因码（relay 只回码，网页按码出文案）。 */
export type DecisionAccessEnrollCode =
  | 'machine_mismatch'
  | 'machine_quota_exceeded'
  | 'membership_unavailable'
  | 'legal_consent_required'
  | 'expired'
  | 'unavailable'
  | 'owner_mismatch'
  | (string & {})

/** sub=enroll：一台电脑请求接入你的账号。仍在等或正在接入的卡带全量；终态卡只带 hostname / os / code。 */
export interface DecisionAccessEnroll {
  hostname: string
  os: string
  platform: string
  networkAddr: string
  expiresAt: string
  code?: DecisionAccessEnrollCode
}

/** 请求里的一项：recorded=false 表示这条路径没有记下它。 */
export interface DecisionAccessField {
  value: string
  recorded: boolean
}

/** kind=access 的内容（与 relay 的 decisionAccess 逐字段对齐，见 apps/kite-relay/access_decision.go）。 */
export interface DecisionAccess {
  sub: 'attach' | 'command' | 'enroll' | 'admin' | (string & {})
  /** 原端点认的编号：卡上按钮据它调 /v1/attach/requests/:id/… 或 /v1/authz/pending/:id/…。 */
  sourceId: string
  cardStatus: 'pending' | 'allow_once' | 'always' | 'rejected' | 'covered' | 'expired' | 'approving' | 'approved' | 'enrolled' | 'failed' | (string & {})
  /** 范围码：command.daemon_text / command.mcp_params / attach.route（网页按码查文案，不自己推断范围）。 */
  scope?: string
  origin: DecisionAccessParty
  target: DecisionAccessParty
  /** 只在 sub=command 时有：remote_exec / remote_agent / remote_file_put / remote_file_read。 */
  action?: string
  /** 只在仍在等的 sub=command 卡上有：daemon / mcp。 */
  source?: string
  /** 参与匹配的那段原文（不 trim、不截断、不清洗）。只在仍在等的卡、且从 REST 取到时有。 */
  text?: string
  asker?: { name: string; selfClaimed?: boolean }
  agent?: DecisionAccessField
  workdir?: DecisionAccessField
  resolvedWorkdir?: DecisionAccessField
  path?: DecisionAccessField
  /** 智能体动作、这次请求没指定智能体时：目标电脑此刻的默认智能体（value 为空 = 没有设或读不到）。 */
  defaultAgent?: { value: string }
  /** sub=command：「允许一次」的有效期；sub=attach：临时授权的最长时长（秒）。 */
  onceSeconds?: number
  /** 只在 sub=attach 时有。 */
  mode?: string
  kind?: string
  /** 智能体自己写的理由（只在仍在等的 sub=attach 卡、且从 REST 取到时有）。 */
  reason?: string
  /** 只在 sub=enroll 时有。 */
  enroll?: DecisionAccessEnroll
  /** 只在 sub=admin 时有：一台电脑上以管理员身份执行一项操作。 */
  admin?: DecisionAccessAdmin
}

/** 管理员授权通道的申请状态（与 Go `wire.AdminRunStateName` 对齐）。 */
export type AdminRunStateName =
  | 'preparing'
  | 'trial'
  | 'needs_password'
  | 'requested'
  | 'awaiting_password'
  | 'running'
  | 'succeeded'
  | 'failed'
  | 'auth_failed'
  | 'timeout'
  | 'cancelled'
  | 'machine_offline'
  | 'daemon_restarted'
  | 'expired'
  | 'stale'

/** 申请的内容：网页只按登记的模板名发起（kind=template）；kind=command 是智能体提交的命令，只在卡上原样展示。 */
export interface AdminRunRequest {
  kind: 'template' | 'command'
  template?: string
  args?: Record<string, string>
  /** kind=command 时的完整参数列表。 */
  argv?: string[]
}

/** 卡上给人看的内容：summary 是 zh / en 两种说法，command 与 full 原样显示、不翻译。 */
export interface AdminRunDisplay {
  summary: Record<string, string>
  command: string
  full: string
  lines?: string[]
}

/** relay→daemon：准备一项申请。 */
export interface AdminRunPrepare {
  runId: string
  request: AdminRunRequest
  initiator: 'web' | 'agent'
  locale: string
}

/** daemon→relay：命令原文与指纹已备好。 */
export interface AdminRunPrepared {
  runId: string
  display: AdminRunDisplay
  fingerprint: string
  timeoutSeconds: number
  noPasswordTrial: boolean
}

/** relay→daemon：开始执行（trial = 免密试跑，interactive = 打开授权终端）。 */
export interface AdminRunStart {
  runId: string
  mode: 'trial' | 'interactive'
  request: AdminRunRequest
  fingerprint: string
  cols: number
  rows: number
  locale: string
}

/** daemon→relay：一次状态变化（网页不直接收，卡上看到的是 DecisionAccessAdmin）。 */
export interface AdminRunState {
  runId: string
  state: 'needs_password' | 'awaiting_password' | 'running' | 'succeeded' | 'failed' | 'auth_failed' | 'timeout' | 'cancelled' | 'stale'
  phase?: 'password' | 'run'
  reason?: string
  exitCode?: number
  exitConfirmed?: boolean
  outputTail?: string
  bootId: string
  resync?: boolean
  target?: string
}

/** relay→daemon：取消。 */
export interface AdminRunCancel {
  runId: string
  reason: 'user' | 'initiator' | 'closed' | 'timeout' | 'orphan'
}

/** web→relay：打开授权终端（由发起打开的那条连接自己发，成为这次申请的查看者）。 */
export interface AdminOpen {
  requestId: string
  runId: string
  cols: number
  rows: number
}

/** relay→web：打开的结果；code 取 relay 的错误码（not_found / machine_offline / run_not_openable / op_password_required …）。 */
export interface AdminOpenResult {
  requestId: string
  runId: string
  ok: boolean
  code?: string
}

/** web→relay：弹框关了，这条连接不再是这次申请的查看者。 */
export interface AdminClose {
  runId: string
}

/** web→relay→daemon：授权终端的按键（base64，单帧解码后不超过 256 字节）。密码就是这样的按键。 */
export interface AdminInput {
  runId: string
  data: string
}

/** web→relay→daemon：授权终端尺寸。 */
export interface AdminResize {
  runId: string
  cols: number
  rows: number
}

/** daemon→relay→web：授权终端的输出；reset=true 表示这是整个缓冲，先清屏再写。 */
export interface AdminOutput {
  runId: string
  seq: number
  data: string
  reset?: boolean
}

/** relay→daemon：查看者换了，补发一次整个缓冲。 */
export interface AdminAttach {
  runId: string
}

/** relay→web：这条连接不再是这次申请的查看者。 */
export interface AdminDetached {
  runId: string
}

/** 机器快照里这台电脑正在进行的申请（只给机主，非终态才有；preparing、trial 也算）。 */
export interface AdminRunActiveView {
  runId: string
  template: string
  args?: Record<string, string>
  state: AdminRunStateName
}

/** sub=admin：卡上的内容（与 relay 的 AccessAdmin 逐字段对齐）。 */
export interface DecisionAccessAdmin {
  runId: string
  state: AdminRunStateName
  kind: 'template' | 'command'
  template?: string
  summary: Record<string, string>
  command: string
  full: string
  lines?: string[]
  /** 智能体写的用途说明，只在仍在等的卡上有。 */
  purpose?: string
  initiator: { name: string; selfClaimed?: boolean }
  initiatorKind: 'user' | 'agent'
  timeoutSeconds: number
  exitCode?: number
  phase?: 'password' | 'run'
  reason?: string
  exitConfirmed?: boolean
  cancelledBy?: 'user' | 'initiator'
  outcomeKnown?: boolean
  unreachable?: boolean
  opens: number
  /** 只发给查看者那条连接。 */
  viewing?: boolean
}

/** kind=workflow 的内容（与 relay 的 decisionWorkflow 逐字段对齐）。 */
export interface DecisionWorkflow {
  runId: string
  runTitle?: string
  /** 在等什么：approve_plan / ask_user / plan_blocked / call_failed …（按码出话，见 WORKFLOW_WAIT_KEYS）。 */
  pendingKind: string
  pendingCode?: string
  taskSeq?: number
  taskTitle?: string
  /** 这一次能给的回应：批计划是 approve / revise / abort，其余是 continue / abort。 */
  actions?: string[]
  /** 其中必须带一句说明的回应。 */
  noteRequired?: string[]
  /** 只在批计划时有：各步标题（只读）。 */
  planTitle?: string
  planSteps?: string[]
}

/** kind=action_ask 的内容（与 relay 的 decisionActionAsk 逐字段对齐）。 */
export interface DecisionActionAsk {
  projectId: string
  projectTitle?: string
  seq: number
  questionCode?: string
  questionParams?: Record<string, string>
  optionCodes?: string[]
  /** workspace：要选一个目录来答（给目录选择器，不让人手填路径）。 */
  answerKind?: string
  /** 问的是执行这一步的智能体，不是领队。 */
  fromWorker?: boolean
  superseded?: boolean
  reason?: string
}

/** 发布请求：卡上可去发布页确认或撤下，确认需要近期登录验证。 */
export interface DecisionReleaseAsk {
  ask: 'confirm' | 'rollback'
  runId: string
  product: string
  displayName: string
  version: string
  rollbackPoint?: string
}

/**
 * 密钥请求卡（kind=secret）的内容。cardStatus 是牌堆统一的五种；顶层 status 仍是 pending / answered / withdrawn / expired。
 * 粘贴只能在密钥保管应用的嵌入框里做，卡片只负责把人带过去。
 */
export type DecisionSecretCardStatus = 'pending' | 'approved' | 'rejected' | 'withdrawn' | 'expired'
export interface DecisionSecret {
  /** provide 新密钥 / rotate 更换值 / edit 修改信息 / delete 删除。 */
  kind: 'provide' | 'rotate' | 'edit' | 'delete'
  cardStatus: DecisionSecretCardStatus
  name: string
  purpose?: string
  environment?: 'prod' | 'test' | 'dev'
  project?: string
  envVar?: string
  /** 要不要交给发起的会话（false = 只保存到密钥保管应用）。 */
  deliver: boolean
  /** 要的是用户已保存的那把密钥（只需确认、不用重新填）：provide 且带已存密钥时为 true，其余省略。 */
  usesSaved?: boolean
  source: { sessionId?: string; sessionName: string; machine?: string; cwdTail?: string; vendor?: string; externalAgentName?: string }
  /** 账号里另有其它会话的待处理请求与这条同名或同变量名。 */
  sameNameElsewhere?: boolean
}

/** 申请里一条改动前后的文字；add 只有 to，remove 只有 from，edit / reorder 两面都给全。 */
export interface CriteriaChangeText {
  title: string
  detail?: string
  sortOrder?: number
}
export interface CriteriaChangeItem {
  op: 'add' | 'edit' | 'remove' | 'reorder'
  id?: string
  from?: CriteriaChangeText
  to?: CriteriaChangeText
}
/** 申请的结局（仅 answered 时有）：applied 已生效 / rejected 没同意 / stale 你在申请之后改过条件，没应用。 */
export type CriteriaOutcome = 'applied' | 'rejected' | 'stale'
export interface CriteriaChangeView {
  actionId: string
  /** 行动的代号，卡头写「来自「牵线」」。 */
  codename: string
  criteriaRev?: number
  /** 主持写的理由，默认收起。 */
  reason?: string
  changes: CriteriaChangeItem[]
  outcome?: CriteriaOutcome
}

/** 「同意才执行」的决定要做的事（relay 只给事实，文案在页面里按语言出）。 */
export interface DecisionApproval {
  /** defaults_widen：智能体申请放宽新行动的默认（改成「不逐个问」和 / 或调高同时路数），不属于某一条行动（actionId 为空）；max 是现在的默认路数。 */
  kind: 'start_member' | 'raise_concurrency' | 'defaults_widen'
  actionId: string
  actionTitle?: string
  machine?: string
  containerName?: string
  agent?: string
  goal?: string
  /** 请求那一刻这条行动在跑几路 / 上限几路。 */
  running: number
  max: number
  /** raise_concurrency / defaults_widen：想调到几路（defaults_widen 不改路数时没有）。 */
  to?: number
  /** defaults_widen：申请的审批方式（不改时没有）。 */
  mode?: 'ask' | 'auto'
  /** 答复之后的结局：status=failed 的卡留在「等你决定」；retryable 为真时给「重试」。 */
  outcome?: { status: string; code?: string; sessionId?: string; retryable?: boolean; at?: string }
}

/**
 * agent 调 request_review 发起的评审请求（daemon→relay→web，帧类型 review.request）。
 * question 必填；options 可选（给用户可点选的候选，用户也可自由输入）；context 可选（agent 附的背景）。
 * timeoutMs 是发起方（daemon 侧权威）的等待窗；expiresAt 由 relay 收帧时按 relay 钟推算填入
 * （ISO 时间），web 据此倒计时，避免 daemon/web 钟偏斜。
 */
export interface ReviewRequest {
  reqId: string
  machineId?: string
  sessionId?: string
  question: string
  options?: string[]
  context?: string
  timeoutMs?: number
  expiresAt?: string
}

/**
 * 用户对评审的答复（web→relay→daemon，帧类型 review.response）。
 * answer 是答复原文：点选选项时为该选项文本，自由输入时为输入原文（不截断美化）。
 */
export interface ReviewAnswer {
  reqId: string
  sessionId?: string
  answer: string
}

/**
 * 一条评审已终结（relay→web，帧类型 review.resolved）：answered / timeout / cancelled，
 * 多端同步收卡（他端已答 / 超时 / 发起方已撤，各端即时出队）。answer 仅 status=answered 时有值。
 */
export interface ReviewResolved {
  reqId: string
  sessionId?: string
  status: ReviewStatus
  answer?: string
}

// ── 会话临时文件面板：与 Go internal/wire/remote_file.go 的 SessionFileEvent
// 逐字段对齐（改一处改两处）。其余 remote.file.* / slot / purge 帧是 daemon↔relay 内部，web 不收、不镜像。

/**
 * 会话临时文件面板实时事件（daemon→relay→web，帧类型 session.file.event）。
 * 一件会话作用域临时文件的上/下行进度或删除；随 session.history 回灌可重建面板终态。
 *  - direction：'up'=文件上行进会话空间 / 'down'=下行落到某机（对齐 Go SessionFileUp/Down）。
 *  - status：'transferring' | 'done' | 'deleted'（对齐 Go SessionFileTransferring/Done/Deleted）。
 *  - 关键约定：name 空 + status='deleted' = 本会话临时文件**整体清空**（会话归档 purge 后广播，面板全清）；
 *    name 非空 + 'deleted' = 单个文件移除 / 传输失败。
 *  - kind：文件类型（image/pdf/html…，复用 FilePreviewKind，可空），web 据此选类型图标。
 *  - ossRef：缩略图引用（可选，本期不铸真缩略图、预留）。
 */
export interface SessionFileEvent {
  sessionId: string
  machineId?: string
  name?: string
  direction?: string
  size?: number
  status: string
  kind?: string
  /** 这件文件在会话临时空间里的中转位：网页据它请一个短时效只读地址来预览。 */
  ossRef?: string
  /** 事件发生的时刻（RFC3339）。老 daemon 不填时 relay 补到达时刻，面板据它倒序并说出「什么时候传的」。 */
  at?: string
  /** 这次传输的对端机器：发起侧是目标机、承接侧是发起机。面板据此把两端的记录合成一行。 */
  peer?: string
}

// ============================ 下行命令 ============================

export type AttachmentType = 'image'

export interface Attachment {
  getUrl?: string
  digest?: string
  type: AttachmentType
  mime: string
  dataRef?: string
  name?: string
  /** 小图内联 base64（不含 data: 前缀）；大图置空，走 dataRef。 */
  inline?: string
}

/**
 * 起一个新会话。会话尚未诞生，按 machineId 路由；登记延后到 daemon 回 session.started。
 */
export interface SessionStart {
  /** 会话挂的云鸢工具档；只在自动化会话里由服务端写入。 */
  toolProfile?: string
  /** 发起账号的智能体语言；服务端起会话时写入。 */
  agentLocale?: string
  serverId?: string
  /** 指定容器开对话：只带 containerId、不带 machineId（两个都带回 invalid_arguments）；停止的容器由 relay 唤醒。 */
  containerId?: string
  /** Relay-generated lifecycle identity, renewed on explicit resume. */
  runId?: string
  attachments?: string[]
  appMcp?: AppMCPAccess
  appEnv?: AppEnv
  appMcpUnavailable?: boolean
  keySource?: AgentKeySource
  keyVersion?: AgentKeyVersion
  requestId?: string
  initialPrompt?: string
  initialAttachments?: DeliverAttachment[]
  initialDeliveryId?: string
  /** 首条 prompt 是云鸢替用户送入的话时它属于哪一类（行动续接 / 分路开工 / 任务交接）；空 = 用户自己写的。对齐 Go SessionStart.InitialPromptClass，网页起会话不填。 */
  initialPromptClass?: ConvSenderClass
  machineId: string
  agent: string
  workspace: string
  model?: string
  /**
   * 要起的会话类别：'shell'=远端原生 shell 终端（agent/model/effort 忽略）；
   * 空/'agent'=agent 会话。relay 据此走 shell 专属安全闸（owner-only + scope 含 shell + 审计）。
   */
  kind?: SessionKind
  /** 仅 kind=shell 使用；Windows 可显式选择 CMD / PowerShell，不能传任意可执行路径。 */
  shellProfile?: ShellProfile
  /**
   * 本次会话的 reasoning effort 档：low/medium/high/xhigh/max。
   * 启动时经 `claude --effort <level>` 传入（本机 claude 2.1.183 实测 flag 存在）。空=不带。
   */
  effort?: string
  /**
   * 机器级「各 agent 默认权限档」的档位串（vendor 专属，如 kimi 的 yolo / claude 的 acceptEdits /
   * codex 的 auto）：web 从该机 agentPermissions 取选中 agent 的档下发，daemon 按档位表翻启动参数。
   * 体验项不是授权项：未知档 daemon 忽略回落原生默认；attended 委派会话不继承。空=不带（原生默认）。
   */
  permissionMode?: string
  /** 显式会话承载；acp 当前仅供 Kimi 的结构化 MCP 会话。 */
  transport?: SessionTransport
}

/** 对话中途换模型 / 深度（C33；对齐 Go wire.SessionSwitchModel）：relay → daemon，网页不直接发。 */
export interface SessionSwitchModel {
  workspacePolicy?: WorkspacePolicy
  keySource?: AgentKeySource
  keyVersion?: AgentKeyVersion
  sessionId: string
  requestId: string
  model?: string
  effort?: string
}

/** daemon 对一次切换事务的回报（对齐 Go wire.SessionSwitchResult）：daemon → relay。 */
export interface SessionSwitchResult {
  sessionId: string
  requestId: string
  outcome: 'applied' | 'partial' | 'not_applied' | 'unconfirmed'
  reason?: string
  model?: string
  effort?: string
  clearEffort?: boolean
  approvalDowngraded?: boolean
  persistedReverted?: boolean
}

export interface SessionPrompt {
  sessionId: string
  text: string
  attachments?: Attachment[]
}

/** 中断当前 turn（会话存活、可续）。 */
export interface SessionStop {
  sessionId: string
}

/** 终结会话进程（杀子进程，不可续）。 */
export interface SessionKill {
  runId?: string
  requestId?: string
  sessionId: string
  reason?: string
  preflightMode?: string
}

/** 一次换模式的进度或结论：先一帧 switching，再有且只有一帧 switched 或 failed（failed 带 code）。switchId 是这次切换的编号。 */
export interface SessionPermissionSwitch {
  sessionId: string
  switchId: string
  mode: string
  from: string
  state: 'switching' | 'switched' | 'failed'
  code?: string
  at: number
}

export interface SessionKillResult {
  requestId?: string
  sessionId: string
  status: 'accepted' | 'failed'
  code?: string
  message?: string
}

/**
 * 请求某会话历史 transcript 分页。
 * sinceSeq=0 取最早一段；relay 从持久层 LoadEvents 回灌整段（含 relay 重启前历史）。
 */
export interface SessionHistoryRequest {
  sessionId: string
  sinceSeq?: number
  limit?: number
}

/**
 * relay 回的一页历史 transcript。
 * frames 是本页历史帧（seq 升序），nextSeq 是续拉游标（本页末 seq），
 * hasMore 为真表示后面还有——web 以 sinceSeq=nextSeq 续拉下一页，取尽即停。
 */
export interface SessionHistoryPage {
  sessionId: string
  frames: Frame[]
  nextSeq: number
  hasMore: boolean
}

/**
 * 按反向游标请求最近历史窗口。beforeSeq 缺省/0 = 最新页；后续传上一页
 * oldestSeq。relay 会同时夹紧帧数与完整 JSON 信封字节数。
 */
export interface SessionHistoryWindowRequest {
  requestId: string
  sessionId: string
  beforeSeq?: number
  maxFrames?: number
  maxBytes?: number
}

/** 历史内帧必须带持久化 seq，用于页间/重连去重。 */
export interface SessionHistoryWindowFrame {
  seq: number
  frame: Frame
}

export interface SessionUsageSnapshot {
  seq: number
  reported: boolean
  inputTokens: number
  outputTokens: number
  cacheReadTokens: number
  cacheCreationTokens: number
  totalCostUsd: number
  contextWindow: number
  contextUsed: number
  cumulativeInputTokens: number
  cumulativeOutputTokens: number
  turns: number
}

export interface SessionHistoryState {
  todo?: { seq: number; value: TodoUpdate }
  files?: { seq: number; files: SessionFileEvent[] }
  usage?: SessionUsageSnapshot
}

/** relay 回传的单个有界历史窗口，frames 按 seq 升序。 */
export interface SessionHistoryWindow {
  requestId?: string
  sessionId: string
  frames: SessionHistoryWindowFrame[]
  oldestSeq: number
  newestSeq: number
  hasOlder: boolean
  /** 最近状态的独立投影，不受 transcript 两页边界影响。 */
  state?: SessionHistoryState
  /** 因信封/投影资源顶或持久层失败而不可证明的状态分量名。 */
  stateOmitted?: string[]
  /** 因单帧无法装入请求字节顶而跳过的帧数；游标已前进，不会死循环。 */
  omittedOversize?: number
  /** ended TUI 的最终屏单帧超控制面硬顶，relay 未发送该巨型 snapshot。 */
  snapshotOmittedOversize?: boolean
}

/** 审批四态。 */
export type Decision = 'allow-once' | 'allow-always' | 'deny-once' | 'deny-always'

export function decisionAllowed(d: Decision): boolean {
  return d === 'allow-once' || d === 'allow-always'
}

export function decisionRemember(d: Decision): boolean {
  return d === 'allow-always' || d === 'deny-always'
}

export interface PermissionResponse {
  reqId: string
  decision: Decision
}

/**
 * web 对 AskUserQuestion 的回答，沿管子回到 daemon→adapter→agent。
 * answers 的 key = 问题文本（QuestionRequest.questions[].text 原文），value = 该题选中的
 * option.label 列表（单选 1 个、多选多个）。daemon 据此把答案经 control_response 的
 * updatedInput.answers 喂回 claude（单选取首个 label 作标量、多选给数组），agent 续跑。
 */
export interface QuestionAnswer {
  reqId: string
  sessionId?: string
  answers: Record<string, string[]>
}

// ── 远程文件中转（镜像 internal/wire/events.go）──

/** 文件字节中转模式：presigned=走 OSS 预签名直连；relay=回退 blob 内存中转。 */
export type FileMode = 'presigned' | 'relay'

/** 文件操作结果状态。 */
export type FileXferStatus = 'ok' | 'exists' | 'error'

/** 文件树一项（扩展 DirEntry：带 size/mtime，且文件也列）。 */
export interface FileEntry {
  name: string
  size: number
  mtime: number
  isDir: boolean
}

export interface FileTreeRequest {
  reqId: string
  machineId: string
  root: string
  relPath?: string
  known?: string
  watch?: boolean
  watchId?: string
}

export interface FileTreeResponse {
  reqId: string
  machineId?: string
  root: string
  relPath: string
  entries: FileEntry[]
  error?: string
  version?: string
  unchanged?: boolean
}
export type { FileTreeDelta, FileTreeUnwatch, LegacyRecordProgress } from './fileTree'

export interface FilePutInit {
  cacheTagging?: boolean
  attachmentSessionId?: string
  reqId: string
  machineId: string
  root: string
  relPath: string
  name: string
  size: number
  // sha256-hex 完整性证据：算自文件原始字节；空 = 旧 web 降级，daemon 跳过校验。
  digest?: string
}

export interface FilePutInitResponse {
  reqId: string
  mode: FileMode
  ref: string
  putUrl?: string
  error?: string
}

export interface FilePutCommit {
  attachmentSessionId?: string
  contentB64?: string
  reqId: string
  machineId: string
  root: string
  relPath: string
  name: string
  mode: FileMode
  ref: string
  overwrite?: boolean
  getUrl?: string
  // sha256-hex 完整性证据：daemon 拉回字节后即校；空 = 旧 web 降级，跳过校验。
  digest?: string
}

export interface FilePutResult {
  reqId: string
  machineId?: string
  status: FileXferStatus
  relPath: string
  error?: string
}

export interface FileGetRequest {
  reqId: string
  machineId: string
  root: string
  relPath: string
  mode?: FileMode
  ref?: string
  putUrl?: string
  cacheScope?: string
  cacheTTLSeconds?: number
  forceUpload?: boolean
}

export interface FileGetResponse {
  reqId: string
  machineId?: string
  status: 'ok' | 'error'
  name?: string
  size?: number
  mode?: FileMode
  ref?: string
  getUrl?: string
  error?: string
  // sha256-hex 完整性证据：daemon 算自源文件字节，web 取回后可比对（向后兼容空）。
  digest?: string
  cacheHit?: boolean
  retryUpload?: boolean
}

export interface FileOpRequest {
  reqId: string
  machineId: string
  root: string
  op: 'mkdir' | 'delete' | 'rename' | 'move'
  relPath: string
  destPath?: string
}

export interface FileOpResult {
  reqId: string
  machineId?: string
  op: string
  status: 'ok' | 'error'
  error?: string
}

/** 在线预览读请求。 */
export interface FileReadRequest {
  sessionId?: string
  extract?: boolean
  reqId: string
  machineId: string
  root: string
  relPath: string
  mode?: FileMode
  ref?: string
  putUrl?: string
  putContentType?: string
  cacheScope?: string
  cacheTTLSeconds?: number
  forceUpload?: boolean
  /** 这次预览能接受的最大字节数：文件更大时新版 daemon 直接回 file_transfer_too_large、不上传。 */
  maxBytes?: number
  /** 网页认得 docx / xlsx / pptx：带上它 daemon 才把这三种当富预览类型回 kind，否则照旧回 binary。 */
  officeKinds?: boolean
}

/**
 * 富预览分类：image/pdf/html 三类放行富预览渲染；空 = 原文本/代码/二进制判定路径。
 *
 * video/audio 是媒体在线播放：与前三类不同，它们不把字节取回网页再渲染，而是把对象存储的预签名地址
 * 直接交给 <video>/<audio> 边下边播（可拖进度条）。这类响应恒走旁路、contentB64 恒空，见 mediaPreviewUrl。
 */
export type FilePreviewKind = 'image' | 'pdf' | 'html' | 'video' | 'audio' | 'docx' | 'xlsx' | 'pptx'

/**
 * 在线预览读响应：contentB64 是文件原始字节 base64（文本 / 富预览小文件 ≤1MB 内联）；binary=true 表示
 * 二进制（非富预览类型）不可预览。
 *
 * kind/mimeType：image/pdf/html 时非空，web 据此选预览分支。超 1MB 的富预览文件走旁路——
 * mode/ref/getUrl 非空（镜像 FileGetResponse），凭 getUrl/ref 直取字节，不占 JSON 帧。
 */
export interface FileReadResponse {
  extracted?: boolean
  textSize?: number
  textTruncated?: boolean
  reqId: string
  machineId?: string
  status: 'ok' | 'error'
  name?: string
  size?: number
  lang?: string
  contentB64?: string
  binary?: boolean
  kind?: FilePreviewKind
  mimeType?: string
  mode?: FileMode
  ref?: string
  getUrl?: string
  error?: string
  // 旁路对象内容 sha256-hex；cacheHit = 复用了上次传过的同内容对象；retryUpload = 可带 forceUpload 重试一次。
  digest?: string
  cacheHit?: boolean
  retryUpload?: boolean
}

/** 在线编辑保存请求：contentB64 是新内容字节 base64。 */
export interface FileWriteRequest {
  mode?: string
  ref?: string
  getUrl?: string
  digest?: string

  reqId: string
  machineId: string
  root: string
  relPath: string
  contentB64?: string
}

/** 在线编辑保存响应。 */
export interface FileWriteResponse {
  reqId: string
  machineId?: string
  status: 'ok' | 'error'
  relPath: string
  error?: string
}

/** 一次 file.stat 最多问的路径条数（与 Go `wire.MaxFileStatPaths` 同值）。 */
export const MAX_FILE_STAT_PATHS = 50

/** 批量判断对话里的路径在不在（打磨 N5）：只回存在与否和类型，不回内容。 */
export interface FileStatRequest {
  reqId: string
  machineId: string
  root: string
  paths: string[]
  /** 对话页带上，表示也认这场对话的智能体自己的文件夹；relay 核过才转发，否则清空 */
  sessionId?: string
}

export interface FileStatEntry {
  /** 与请求里的路径原文一一对应 */
  path: string
  exists: boolean
  kind?: 'file' | 'dir'
  /** 该路径相对 root 的写法（正斜杠），仅 exists 时有；点开预览用它 */
  relPath?: string
  /** 仅当该路径落在会话智能体自己的文件夹时有：relPath 相对它，打开预览用它作根 */
  root?: string
  /** 仅 exists=false 时有：missing 不存在 / outside 不在会话工作目录内 / denied 没权限 / not_file 特殊文件；旧 daemon 不给 */
  reason?: 'missing' | 'outside' | 'denied' | 'not_file'
  /** 文件字节数，仅 exists && kind=file 时有；旧电脑端不给 = 大小未知 */
  size?: number
}

/** 媒体在线播放的中转上限，与 Go internal/wire/media_preview.go 的 MaxMediaPreviewBytes 是同一个数。 */
export const MAX_MEDIA_PREVIEW_BYTES = 512 << 20

export interface FileStatResponse {
  reqId: string
  machineId?: string
  status: 'ok' | 'error'
  error?: string
  entries?: FileStatEntry[]
}

/** 会话自开始以来的工作目录改动（打磨 N5）。 */
export interface SessionCommandRequest {
  reqId: string
  sessionId: string
  machineId?: string
  text: string
}

export interface SessionCommandResponse {
  reqId: string
  sessionId: string
  state: 'ok' | 'unknown_command' | 'unavailable'
  reason?: 'not_supported' | 'not_running' | 'daemon_timeout'
  command?: string
  args: string
  commands?: ConvCommand[]
  mcp?: SessionMCPListing
}

export interface SessionMCPListing {
  filter?: string
  servers: SessionMCPListingServer[]
}

export interface SessionMCPListingServer {
  name: string
  transport: 'stdio' | 'http'
  source: 'kite' | 'app'
  state: 'connected' | 'connected_at_start' | 'not_connected'
  reason?: 'bridge_closed' | 'not_ready' | 'app_unavailable'
}

export interface SessionChangesRequest {
  reqId: string
  sessionId: string
}

export type SessionChangeStatus = 'added' | 'modified' | 'deleted'

export interface SessionChangeFile {
  /** 相对会话工作目录，正斜杠 */
  path: string
  status: SessionChangeStatus
  /** 增删行数；两项都缺省 = 没有行数（界面只列文件名，不写 +0 / −0） */
  added?: number
  removed?: number
  /** 二进制 / 太大没法逐行比：只列名字不写行数 */
  binary?: boolean
}

export interface SessionChangesResponse {
  reqId: string
  sessionId: string
  /** unavailable = 网页不显示小条，也不给估算数 */
  state: 'ok' | 'unavailable'
  reason?: string
  files?: SessionChangeFile[]
  added?: number
  removed?: number
  /** 同一台电脑的同一个目录这段时间还有别的云鸢会话在跑 */
  foreign?: boolean
  baseAtMs?: number
}

/** 一个文件相对基线的差异原文（打磨 N5）。 */
export interface SessionFileDiffRequest {
  reqId: string
  sessionId: string
  path: string
}

export interface SessionFileDiffResponse {
  reqId: string
  sessionId: string
  path: string
  status: 'ok' | 'error'
  error?: string
  diff?: string
  binary?: boolean
  truncated?: boolean
  fileState?: SessionChangeStatus
  added?: number
  removed?: number
}

/** 拖 workspace 已存在文件/目录进终端注入引用：不带字节。 */
export interface TermAttachPath {
  sessionId: string
  root: string
  relPath: string
}

/** 帮手：构造一个带 payload 的 Frame。 */
export function frame<P>(type: WireType, payload?: P, machineId?: string): Frame<P> {
  return { type, payload, machineId }
}

/** 与 Go `wire.ActionAttention` 逐字段对齐。 */
export interface ActionAttention {
  waiting: number
  projectIds: string[]
}

/**
 * 关键动作：调用方在派出去之前声明「这一步会做哪些关键动作」。
 *
 * 与 Go `internal/wire/critical_action.go` 逐字对齐，也与项目管理应用 `plan.CriticalAction`
 * 逐字一致。改一处改三处——差一个字，调用方发出来的取值就会被对端判成非法。
 *
 * 🔴 它是**码**，不是给人看的话。界面按码查文案（`actionCenter.criticalAction.*`），
 * 认不出的码不显示、不回落原文：`merge` / `promote` 这类内部串漏到界面上就是缺陷。
 */
const CRITICAL_ACTIONS = [
  'merge',
  'release',
  'promote',
  'production',
  'credentials',
  'destructive',
] as const

export type CriticalAction = (typeof CRITICAL_ACTIONS)[number]

// Diagnostic frames are daemon ↔ relay only; never forwarded to browser viewers.
export interface AgentDiagnostic {
 agent: string; found: boolean; lookup: 'path' | 'known_location' | 'not_found';
 wrapper: 'exe' | 'cmd' | 'ps1' | 'native' | 'unknown';
 executable: 'yes' | 'no' | 'unknown'; versionStatus: 'ok' | 'failed' | 'timeout' | 'not_checked';
 version?: string; authentication: 'yes' | 'no' | 'unknown'; durationMs: number;
}
export interface RescanAgents { scanId?: string }

/** Conversation projection from the agent's own native records. All times are milliseconds. */
export interface ConvOption {
  index: number
  label: string
  decision?: Decision
  hint?: string
  hotkey?: string
  current?: boolean
}
export interface ConvCommand {
  name: string
  argsHint?: string
}

export interface ConvSupport {
  vendor: string
  version: string
  supported: boolean
  /**
   * native_history_unavailable can accompany supported=true while native history is unavailable.
   * 其它取值：unsupported_kind（没有可读的结构化记录）、version_unverified（暂时只能在终端里查看）、
   * version_unsupported（这个版本做不到、改用云鸢维护的版本就能用：OpenCode 1.x）。
   */
  reason?: string
  /** 能力位（Go wire.ConvSupport.Features）：daemon 与 relay 记录视图都填；旧版没有这一项。 */
  features?: string[]
  /** 这个对话能按命令执行的斜杠命令（不带 /，Go wire.ConvSupport.SlashCommands）；旧 daemon 没有这一项。 */
  slashCommands?: string[]
  commands?: ConvCommand[]
}
export const CONV_FEATURE_PAGE_V1 = 'conv.page.v1' as const

/** 支持按序号取一窗（aroundSeq）与导航索引（index / indexOnly / indexSinceSeq）。与 Go wire.ConvFeatureNavV1 同值。 */
export const CONV_FEATURE_NAV_V1 = 'conv.nav.v1'
/** 这个对话能在对话模式里直接运行命令（输入框以 ! 开头）。与 Go wire.ConvFeatureShellV1 同值。 */
export const CONV_FEATURE_SHELL_V1 = 'conv.shell.v1'
/** 这个对话声明了能按命令执行的斜杠命令（ConvSupport.slashCommands）。与 Go wire.ConvFeatureSlashV1 同值。 */
export const CONV_FEATURE_SLASH_V1 = 'conv.slash.v1'
export const CONV_FEATURE_COMMAND_V1 = 'conv.command.v1'
/** 导航索引里的一条用户本人发言（Go wire.ConvIndexEntry）。 */
export interface ConvIndexEntry {
  seq: number
  id: string
  at?: number
  /** 这条之前的导航长度。 */
  off: number
  /** 首行（不是 mentionText）。 */
  head: string
  cut?: boolean
  /** 第一个附件名（有附件就给）。 */
  att?: string
  /** 附件个数。 */
  atts?: number
}
/** 整段对话的导航索引（Go wire.ConvIndex）：entries 按 seq 升序；total 是整段导航长度（与快照 rev 同一时刻）。 */
export interface ConvIndex {
  entries: ConvIndexEntry[]
  total: number
  /** 回显 indexSinceSeq。 */
  since?: number
  /** 超预算没给完：用最后一条的 seq 作 indexSinceSeq 续取。 */
  more?: boolean
}
export type ConvKind = 'turn' | 'user' | 'text' | 'thinking' | 'action' | 'waiting' | 'note'
export type ConvTurnState = 'running' | 'done' | 'interrupted' | 'ended'
export type ConvActionKind = 'command' | 'read' | 'edit' | 'write' | 'search' | 'image' | 'web' | 'mcp' | 'agent' | 'todo' | 'other'
export type ConvActionState = 'running' | 'done' | 'failed' | 'rejected' | 'interrupted' | 'unknown'
export type ConvChangeOp = 'create' | 'modify' | 'delete'
export type ConvWaitKind = 'approval' | 'choice' | 'question'
export type ConvWaitState = 'open' | 'answered' | 'withdrawn'
export type ConvNoteKind = 'compacted' | 'model_changed' | 'resumed'

export interface ConvAttachment {
  kind: string // image / file
  uploadId?: string
  path: string
  name?: string
  mime?: string
  size?: number
  deliveredAs?: string // image / as_file
  format?: string // 文件格式（util/fileFormat.ts 的表，与 Go wire.FileFormatOf 同一张）
}
/** 智能体正文里一处被识别出来的指令（目前只有 Codex）；正文原位置留占位 \uE200N\uE201，N 是 embeds 下标。 */
export interface ConvEmbed {
  kind: 'file' | 'link' | 'live' | 'followup' | 'other'
  layout: 'block' | 'inline'
  /** file：绝对路径；link：网址 */
  path?: string
  name?: string
  format?: string
  purpose?: 'output' | 'source' | 'visualization'
  locator?: ConvEmbedLocator
  /** [label] 的文字；followup 的签面 */
  label?: string
  /** followup：点了填进输入框的话 */
  prompt?: string
  /** other：属性值（按出现顺序） */
  values?: string[]
  /** 原指令名（排查用，网页不显示） */
  directive: string
}
export interface ConvEmbedLocator { sheet?: string; range?: string; page?: number }
/** system 发来的话的类别：提醒 / 行动续接 / 分路开工 / 任务交接；缺省按提醒看。 */
export type ConvSenderClass = 'notice' | 'resume' | 'dispatch' | 'handoff'
/** role：session 发来的消息由 relay 补，host / member / session；name 是来源会话的标题（可能为空）。 */
export interface ConvSender { kind: 'user' | 'session' | 'system'; name?: string; role?: 'host' | 'member' | 'session'; class?: ConvSenderClass }
export type NoticeRefKind = 'session' | 'action' | 'decision' | 'submission' | 'intake' | 'criterion' | 'event_cursor' | 'digest_cursor'
/** 通知背后的一个编号（internal/wire/notice_ref.go）。kind 取值封闭；不认识的取值不画。 */
export interface NoticeRef {
  kind: NoticeRefKind
  id: string
  label?: string
  /** 所属会话（tk_…）：submission / intake / criterion 才有。 */
  parent?: string
}
export interface ConvActionSummary {
  command?: string
  desc?: string
  path?: string
  pattern?: string
  url?: string
  server?: string
  tool?: string
}
export interface ConvBodyRef {
  id: string
  bytes: number
}
export interface ConvActionResult {
  /** 记录里没有退出码就没有这个键；不写成 0。 */
  exitCode?: number
  preview?: string
  bytes?: number
  isError?: boolean
  ref?: ConvBodyRef
}
/** 动作里第 i 处改动（对应 conv.edit.request 的 index）。diffable=false：记录里没有内容，不估算。 */
export interface ConvChange {
  path: string
  op: ConvChangeOp
  /** 增删行数；原生记录没给行数时两项都不写（界面不写 +0 / −0），明确为 0 才是 0 */
  added?: number
  removed?: number
  diffable: boolean
  ref?: ConvBodyRef
}
export interface ConvImage { path: string }
export interface ConvCompacting { since: string; source: 'hook' | 'record' | 'screen' }
/** 智能体自己的消息排队（对话级事实）：count = 还有几句。 */
export interface ConvQueue { count: number }
/** 帧 session.draft（relay → 网页，只发给这个账号自己的网页连接）：某个对话的草稿有了 / 没了。 */
export interface SessionDraftChanged { sessionId: string; hasDraft: boolean; rev: number }
/** 统一的对话条目。id 取智能体原生编号；seq 是 daemon 分配的单调序号（撤回后不复用）。字段按 kind 取用。 */
/** 子智能体（子任务）的状态；认不出的值网页按 stopped 处理，不当作已完成。 */
export type ConvSubtaskState = 'running' | 'done' | 'failed' | 'stopped'
/** 用量口径：claude = 这个子任务自己的用量；codex_cumulative = 累计口径，口径不同不放在一起比，网页默认不显示。 */
export type ConvTokenBasis = 'claude' | 'codex_cumulative'
export interface ConvSubtaskStep {
  kind: ConvActionKind
  label: string
}
export interface ConvSubtask {
  title: string
  /** 只供排查，界面不显示。 */
  role?: string
  state: ConvSubtaskState
  /** 只供排查，界面不显示。 */
  background?: boolean
  startedAt: number
  endedAt?: number
  /** ≥2 才有：被续派 / 续接后再通知的轮数。 */
  rounds?: number
  /** 只来自记录上报；缺就不显示，不估算。 */
  tokens?: number
  tokenBasis?: ConvTokenBasis
  steps?: number
  /** 最近 ≤3 步，新的在后；只在 running 时有。 */
  recent?: ConvSubtaskStep[]
  /** 交回的结论（Markdown）。 */
  result?: string
  /** 没成功的原因码：interrupted / killed / session_ended / thread_limit；认不出的码界面写「没能做完」。 */
  failure?: string
  /** 子任务实际用的模型：它自己的记录里自报的原名，取最新一条；缺就不显示，不拿主对话的去补。 */
  model?: string
  /** 子任务实际用的思考深度原值（low / medium / high / xhigh / max…），同上；只有它没有模型时界面也不显示。 */
  effort?: string
}

/** 用户自己在对话里运行的一条命令（终端里的 `!`），只出现在 user 条目上；与 Go wire.ConvShell 逐字段对齐。 */
export interface ConvShell {
  /** 命令原文，不含开头的 !；孤儿输出（回看窗从中间开始）为空。 */
  command: string
  state: 'running' | 'done' | 'failed' | 'interrupted' | 'unknown'
  stdout?: string
  stderr?: string
  /** stdout + stderr 的原始字节数。 */
  bytes?: number
  /** 任一段被截断。 */
  truncated?: boolean
  /** 只来自记录里的字段：Codex 有，Claude 没有；缺就不写成功 / 失败。 */
  exitCode?: number
  durationMs?: number
  ref?: ConvBodyRef
}

export interface ConvItem {
  id: string
  seq: number
  ver?: number
  kind: ConvKind
  /** 所属那一轮（kind=turn 条目的 id）；turn 自己不带。 */
  turn?: string
  at?: number
  /** turn: running|done|interrupted|ended；action: running|done|failed|rejected|interrupted|unknown；waiting: open|answered|withdrawn|ended（这一轮或会话结束时还没答）。 */
  state?: string
  startedAt?: number
  endedAt?: number
  durationMs?: number
  model?: string
  effort?: string
  compacting?: ConvCompacting
  // user / text / thinking
  text?: string
  hidden?: boolean
  source?: 'kite' | 'terminal'
  deliveryId?: string
  sender?: ConvSender
  /** 这条云鸢提醒背后的编号：relay 转给网页时按送达编号补上；游标类不画。没有就不画小标签。 */
  refs?: NoticeRef[]
  attachments?: ConvAttachment[]
  queued?: boolean
  /** turn：非正常收尾的原因（max_tokens / max_turn_requests / refusal / cancelled / unknown）。 */
  endReason?: string
  /** waiting：非阻塞提问卡。不占输入框，不让会话进入「等你」状态，跨轮保留；与 queued（user 消息忙时排队）无关。 */
  waitQueued?: boolean
  /** waiting（提问卡）：用户那次答复现在到哪一步，relay 按送达记录推出，网页与 MCP 读同一份；没有答复时为空。 */
  reply?: ConvReply
  /** 进行中层里的动作（记录里还没有这一条），没有 result；只出现在 ConvLive.actions 里。 */
  provisional?: boolean
  /** 这条正式的在跑动作正等你批准，等待卡就是它此刻的样子；网页不把它放进在跑行。 */
  awaitingApproval?: boolean
  /** user：这条是用户在对话里运行的命令（命令块）；text 同时是 `! 命令`。 */
  shell?: ConvShell
  /** user：用户输入的原文，含 {{kite:machine:编号|名字}} 占位；relay 配上送达记录时附上，没有就照 text 显示、不高亮。 */
  mentionText?: string
  /** text：正文里被识别出来的指令，对应正文里的 \uE200N\uE201 占位。 */
  embeds?: ConvEmbed[]
  // action
  actionKind?: ConvActionKind
  tool?: string
  summary?: ConvActionSummary
  /** An old unassociated tool result may also accompany a text item. */
  result?: ConvActionResult
  changes?: ConvChange[]
  image?: ConvImage
  /** 只在 actionKind=agent 的动作上有：派出的子智能体此刻的样子。现状以它自己的记录为准，与外层动作的 state 无关（后台派出时外层动作马上 done，这里仍是 running）。 */
  subtask?: ConvSubtask
  // waiting
  waitKind?: ConvWaitKind
  permission?: PermissionRequest
  permissionDecision?: Decision
  actionId?: string
  prompt?: string
  detail?: string
  options?: ConvOption[]
  /** 多选题：勾选后一起提交。 */
  multi?: boolean
  menuId?: string
  answer?: string
  /** 智能体一次问的几道题（来自它自己的结构化提问）；卡片按题作答，终端画面只做送达校验。 */
  questions?: ConvQuestion[]
  /** 这一组提问在这里答不了：卡上只说「在等你选择」并给换到极客模式的入口。 */
  terminalOnly?: boolean
  dismissible?: boolean
  /** 还开着的提问卡停在哪一步：loading 题面还没读到；driving 正在替你填；stopped 填到一半停手；
   *  left 终端上的这一题已经不在了、记录还没给结果（只说「正在确认结果」，不先下结论）。 */
  phase?: 'loading' | 'driving' | 'stopped' | 'left'
  /** 正在（或刚刚）替你填的这一次。 */
  drive?: { requestId: string; step?: number; reason?: string }
  /** 记录给出的回答从哪来：card 本卡；terminal 有人在终端里答的；agent 另一个智能体经工具代答；message 原生面板已不在、答复作为消息发过去的。 */
  answeredVia?: 'card' | 'terminal' | 'agent' | 'message'
  /** 这张卡现在还能走原生作答（native），还是原生面板已经不在了、作答会作为一条消息发给它（message）。缺省按 native 看。 */
  answerBy?: 'native' | 'message'
  /** 卡被收起的原因（只放码）：user_moved_on = 你之后自己发了别的消息。 */
  closeReason?: string
  // note
  noteKind?: ConvNoteKind
}
/** 一道题：header 是页签上的短名，text 是题干；multi 可多选；free 允许自己填写。answer 是已答（含终端里答的）的结果。 */
export interface ConvQuestion {
  header: string
  text: string
  multi?: boolean
  free?: boolean
  /** preview：选项的预览原文，等宽显示；只有单选题带，daemon 已截到 ≤ 40 行、≤ 4096 字节，截过的以「…」收尾。 */
  options: { index: number; label: string; hint?: string; preview?: string }[]
  answer?: { picks?: number[]; text?: string; raw?: string }
}
/** 提问卡上最近一次答复的状态：queued 等这一轮结束后发送（可撤回）/ written 已发给智能体 / failed 没送到 / not_confirmed 可能已发出没能确认 / delivered 已收下。 */
export interface ConvReply {
  deliveryId: string
  attempt: number
  state: 'queued' | 'waiting' | 'written' | 'failed' | 'not_confirmed' | 'delivered'
  reason?: string
  cancellable: boolean
  answer?: string
  /** 所选项按选项顺序、填写原文；不含题面，多题以空行分隔。 */
  answerShown?: string
}
/** 对一张提问卡的作答（web → relay → daemon）有三种形态：answers 按 questions 顺序作答（可带 replaces 重答）；discuss 放弃原生提问组、回到输入框；DSH 还允许只带 replaces，沿用本人上次未送达且未撤回的原答复。 */
export interface ConvAnswer {
  sessionId: string
  waitId: string
  requestId: string
  answers?: { picks?: number[]; text?: string }[]
  discuss?: boolean
  /** 再发一次：上一次答复的送达编号。 */
  replaces?: string
}
/** conv.answer 的结局：applied 已交给那台电脑去填（结果以对话记录为准）；stopped 填到一半停手；failed 原因码按码查文案。 */
export interface ConvAnswerResult {
  sessionId: string
  waitId: string
  requestId: string
  result: 'applied' | 'stopped' | 'failed' | 'forwarded'
  /** 只在 forwarded 时给：答复作为消息的那一行送达编号（reply:<waitId>:<n>）。 */
  deliveryId?: string
  step?: number
  reason?: string
}
/** conv.event 的载荷：一次变化。网页应用快照后只收 rev 比快照大的变化；见到不认识的 epoch 就丢旧状态重取快照。 */
export interface ConvDelta {
  sessionId: string
  /** hide 和 stored 不参与纪元或版本连续性判断。 */
  epoch?: string
  rev?: number
  op: 'upsert' | 'retract' | 'live' | 'compacting' | 'hide' | 'stored'
  hides?: { from: number; to: number }[]
  item?: ConvItem // upsert
  id?: string // retract
  /** 非空 = 「这一帧之后进行中层就是这份」，与 item 同一帧同一个 rev；缺省 = 进行中层没变。op=live 只换进行中层。 */
  live?: ConvLive
  /** 只在 op=compacting 时看：带它 = 对话级压缩状态设成它；不带 = 撤除。 */
  compacting?: ConvCompacting
}

/** Daemon-to-relay conversation store open. Existing only probes a retained stream. */
export interface ConvStreamOpen {
  sessionId: string
  vendor: string
  agentVersion: string
  existing?: boolean
  hasHistory?: boolean
  incomplete?: string
  title?: string
  workspace?: string
  committedAfterSeq?: number
}

export interface ConvHideRange {
  gen: number
  fromSeq: number
  toSeq: number
}

/** Daemon-to-relay conversation ingest, including the old generation's range on a rebuild. */
export interface ConvIngest {
  sessionId: string
  batch: number
  gen: number
  items?: { item: ConvItem; src: { file: number; pos: number }; navW: number; paths?: string[] }[]
  hides?: { from: number; to: number }[]
  hideFromSrc?: { file: number; pos: number }
  rebuild?: { newGen: number }
  hide?: ConvHideRange
  through: number
  cursor: { gen: number; files: string[] | null; file: number; readOff: number; anchor?: string }
  support?: ConvSupport
  caughtUp?: boolean
  end?: { endedAt: number; outcome: ConvRecordOutcome; complete: boolean }
}
/** 记录还没落盘的进行中工具：只描述开着的这一轮里「已经开始、记录里还没有」的工具，不含正文与结果。 */
export interface ConvLive {
  turnId: string
  actions: ConvItem[]
  /** 智能体自己的排队里还有几句、此刻能不能强制送达；只有 Claude 会给，其余家恒缺省。 */
  queue?: ConvQueue
  /** 只供读会话的 MCP 工具用，网页不显示。 */
  outputSince?: number
  outputSource?: 'request' | 'tool_end' | 'turn_start' | 'last_record'
}
/**
 * 物化后的当前对话（不是事件日志）。olderSeq>0：items 之前还有更早的；more：afterSeq 请求没取完；
 * turn：最近一轮的条目（往上翻的请求不带）。一轮可以长到窗口放不下它的开头，「正在工作」只看这一条，所以窗口之外也带上。
 */
export interface ConvSnapshot {
  requestId?: string
  sessionId: string
  epoch: string
  rev: number
  lastSeq: number
  support: ConvSupport
  items: ConvItem[]
  olderSeq?: number
  more?: boolean
  stored?: boolean
  storedThrough?: number
  tail?: boolean
  through?: number
  turn?: ConvItem
  /** 与 rev 取自同一时刻的进行中层。 */
  live?: ConvLive
  /** 对话级的压缩标记，总是出现：null = 没在压缩。全量快照与增量应答都带，收到就整体替换对话级压缩状态（有一轮开着时压缩标记挂在那一轮的 compacting 上）。 */
  compacting: ConvCompacting | null
  /** true = 增量应答：items 只含 sinceRev 之后变过的条目，retracted 是这期间撤回的编号；false = 整窗，整份替换。 */
  delta?: boolean
  /** 只在 delta 时有意义：这期间撤回的条目编号。 */
  retracted?: string[]
  /** 只在记录视图（request.record=true）时有值：这段记录的元信息。直播快照不带。 */
  record?: ConvRecordMeta
  /** 请求带 index / indexOnly 且支持时才有。 */
  index?: ConvIndex
}
/** daemon → relay only（暂存队列出队靠它）；不转发给网页。 */
export interface ConvTurn {
  sessionId: string
  turnKey: string
  turnId: string
  state: ConvTurnState
  at?: number
}
/** 忙时暂存（relay → web，帧 session.staged，整份推送）：一个会话最多先存几条，与 Go 的 wire.StagedMax 同一个数。 */
export const STAGED_MAX = 20
export type StagedMode = 'auto' | 'held' | 'ended'
/** 暂存被拒的原因码：按码查文案、必有兜底，界面上不出现码本身。 */
export const STAGED_REJECT_REASONS = [
  'stale', 'full', 'sent', 'void', 'missing', 'editing', 'mixed_mentions',
  'too_few', 'empty', 'not_held', 'ended',
] as const
export type StagedRejectReason = typeof STAGED_REJECT_REASONS[number]
export interface StagedAttachment {
  path: string
  name?: string
  mime?: string
  size?: number
}
export interface StagedItem {
  id: string
  text: string
  /** 最终送达的正文；expandMentions 决定 text 中的占位是否有提及语义。旧服务端可缺省。 */
  displayText?: string
  expandMentions?: boolean
  attachments?: StagedAttachment[]
  at: number
  from?: string
  fromName?: string
  fromRole?: string
  editing?: boolean
  leaseUntil?: number
}
export type SendNowMode = 'join' | 'turn_end' | 'terminal_queue' | 'none'

export interface StagedList {
  sessionId: string
  rev: number
  mode: StagedMode
  owed?: boolean
  items: StagedItem[]
  undoMerged?: string
  max: number
  waitFor?: 'update'
  updateUntil?: number
  /** 对方此刻在跑一轮（取自会话阶段）：按钮叫「立即发送」还是「发送」据此，不看对话记录。 */
  busy: boolean
  /** 这家能在一轮中途收下消息（Claude Code / Codex 终端为 true；DeepSeek 为 false）。 */
  sendNow: boolean
  sendNowMode?: SendNowMode
}
/** daemon → relay only（审计线索）；fatal=这个会话已降级成只能看终端。 */
export interface ConvShape {
  sessionId: string
  vendor: string
  version: string
  recordType: string
  field?: string
  fatal?: boolean
  count?: number
}
/** 按动作编号取「这一次编辑」的差异；index 是该动作里第几处改动（从 0 起）。 */
export interface ConvEditRequest { sessionId: string; requestId?: string; actionId: string; index?: number }
export interface ConvEdit {
  sessionId: string
  requestId?: string
  actionId: string
  index?: number
  ok: boolean
  reason?: string
  path?: string
  /** 统一差异格式，文件头写原路径。 */
  patch?: string
}
/** 取一个子任务自己的过程；actionId 是派出它的那条动作（带 subtask 的条目）的编号。beforeSeq 与 sinceRev 互斥，都不填 = 最新一窗。 */
export interface ConvSubtaskRequest { sessionId: string; requestId?: string; actionId: string; beforeSeq?: number; sinceRev?: number; epoch?: string; limit?: number }
/** 子任务过程的回包；items 在子任务自己的 seq 空间里，不并入主对话。reason 是码（not_found / unavailable / outdated / ended），前端按码查文案并必须有兜底。 */
export interface ConvSubtaskProcess {
  sessionId: string
  requestId?: string
  actionId: string
  ok: boolean
  reason?: string
  epoch?: string
  rev?: number
  lastSeq?: number
  olderSeq?: number
  items?: ConvItem[]
  delta?: boolean
  retracted?: string[]
  /** 原生记录太大，最前面一段没有读。 */
  headOmitted?: boolean
}
export interface ConvWatch { sessionIds: string[] }
/** 都不填：最新一窗；afterSeq：seq 之后的条目（断线重连）；beforeSeq：seq 之前最新的 limit 条（往上翻）；sinceRev+epoch：自某个版本以来变过的条目（增量）。afterSeq / beforeSeq 与 sinceRev 互斥。 */
/** aroundSeq 与 afterSeq / beforeSeq / sinceRev 互斥；indexOnly 与 turnOnly 互斥（items 回空数组）。 */
export interface ConvSnapshotRequest { sessionId: string; requestId?: string; afterSeq?: number; afterSeqSet?: boolean; beforeSeq?: number; limit?: number; epoch?: string; sinceRev?: number; record?: boolean; turnOnly?: boolean; tail?: boolean; restoredWaits?: ConvItem[]; restoreId?: string; restorePart?: number; restoreParts?: number; aroundSeq?: number; index?: boolean; indexOnly?: boolean; indexSinceSeq?: number }
export interface SessionWaits { sessionId: string; epoch: string; rev: number; items: ConvItem[]; snapshotId?: string; part?: number; parts?: number }
// 否定回答：同一请求重发多少次结果都一样，收到就直接落状态，不重试（其余码是限流 / 忙，退避后重发）。
// record_pending / record_failed / record_missing 只对记录视图出现。
/**
 * 刚结束的对话，记录最长多久内会到（毫秒）。与 Go `wire.ConvRecordArrivalWindowMillis` 同源，改一处改两处：
 * relay 的「刚结束」窗口、网页自动重读的总跨度（最后一次重读必须晚于它）、Skill 里智能体的重读次数都锚在它上面。
 */
export const CONV_RECORD_ARRIVAL_WINDOW_MS = 60000
export const CONV_SNAPSHOT_NEGATIVE_REASONS = ['machine_offline', 'session_gone', 'conversation_unsupported', 'record_pending', 'record_failed', 'record_missing'] as const
export type ConvUnavailableReason = (typeof CONV_SNAPSHOT_NEGATIVE_REASONS)[number]
/** 对话还在启动：relay 在门口挡住快照请求（暂时态，不在否定码表里）。与 Go `wire.ConvSnapshotDeniedSessionStarting` 同名同值。 */
export const CONV_SNAPSHOT_DENIED_SESSION_STARTING = 'session_starting'
// 只回给发起请求的那条连接；reason 是码不是文案，前端自己映射并必须有兜底。
export interface ConvSnapshotDenied { sessionId: string; requestId?: string; reason: string }
/** 会话记录：schema 名 kite.conv-record，版本 1；加字段不升版本，改语义或删字段才升。 */
/** 记录来源：native = daemon 用投影定格；legacy = relay 从旧归档补算；legacy_text = 只有终端明文。 */
export type ConvRecordSource = 'native' | 'legacy' | 'legacy_text'
/** 会话结局：code 是 session.done 的结束码（按 session.end.* 查文案），note 是结局原文（只在会话主对话上填）。 */
export interface ConvRecordOutcome { code?: string; note?: string }
/** 记录里的条目计数（按种类）；textBytes 是文本字段的字节数。 */
export interface ConvRecordCounts { messages: number; actions: number; questions: number; textBytes: number }
/** 记录视图的元信息（conv.snapshot.record）：没有正文，记录栏与三种提示据此画。 */
export interface ConvRecordMeta { version: number; source: ConvRecordSource; complete: boolean; startedAt: number; endedAt: number; outcome: ConvRecordOutcome; counts: ConvRecordCounts }
/** 一份完整的会话记录。items 按 seq 升序，不含 provisional 条目。 */
export interface ConvRecord {
  schema: string
  version: number
  sessionId: string
  taskId?: string
  machineId: string
  machineName?: string
  vendor: string
  agentVersion?: string
  workspace?: string
  startedAt: number
  endedAt: number
  outcome: ConvRecordOutcome
  source: ConvRecordSource
  /** false：更早的内容没进投影（daemon 只读了末尾 32 MiB / 重启后只续读）。 */
  complete: boolean
  items: ConvItem[]
  lastSeq: number
  counts: ConvRecordCounts
}
export interface SessionViewers {
  sessionId: string
  hasViewer: boolean
  hasConversationViewer?: boolean
  hasConversationSubscriber?: boolean
}
export interface JourneyAck { ids: string[]; rejectedIds?: string[] }

// relay/daemon member notice facts (not arbitrary terminal input).
export interface MemberNotice { entries?: { id: string; text: string }[]; sessionId: string; noticeId: string; text: string; generation?: string; join?: boolean; nativeQueue?: boolean }
export interface MemberNoticeReceipt { sessionId: string; noticeId: string; status: 'injected' | 'busy' | 'draft' | 'unknown_screen' | 'ended' | 'failed'; generation?: string }
export interface SessionQuiet { sessionId: string; since: string; quiet: boolean }
/** daemon→relay：这一轮没结束、但看到了模型侧容量类信号；relay 只留痕与计熔断。 */
export interface SessionModelSignal { sessionId: string; vendor: string; signal: 'review_capacity' | 'review_deadline' | 'login_ok'; at: string }

/** 发布步骤条里的一步。界面按 stage（与 minutes）出中英文，title 只作兜底。 */
export interface ReleaseStepView {
  stage: string
  title: string
  /** 观察阶段的分钟数。 */
  minutes?: number
  state: 'done' | 'current' | 'todo' | 'skipped' | 'failed'
  summary?: string
}

/** 发布时间线里的一条。界面按 code（与 params）出中英文，message 只作兜底。 */
export interface ReleaseEventView {
  seq: number
  at: string
  kind: string
  stage?: string
  message: string
  code?: string
  params?: Record<string, string>
}

/** 密钥请求状态变化提示（WS secret.requests.changed 的载荷）；不带任何秘密或元数据细节。 */
export interface SecretRequestsChanged {
  requestId?: string
  status?: string
}

/** 一次发布（GET /v1/releases/runs/:id、POST …/pause|resume|rollback 与 WS release.updated 的载荷）。 */
export interface ReleaseRunView {
  runId: string
  product: string
  displayName: string
  version: string
  commit: string
  quoteId: string
  milestoneId?: string
  rollbackPoint?: string
  /** 候选版本号（已存在的 RC 标签）。 */
  rc?: string
  state: string
  stage?: string
  steps: ReleaseStepView[]
  pauseRequested?: boolean
  pausedBy?: string
  pauseKind?: string
  cooldownUntil?: string
  waitingReason?: string
  rollbackRequested?: boolean
  /** 智能体请你确认退回的时刻（只请求，不能代确认）。 */
  rollbackRequestedAt?: string
  rollbackRequestedBy?: string
  waitingSince?: string
  outcome?: string
  confirmedBy?: string
  confirmedAt?: string
  queuedAt?: string
  startedAt?: string
  revision?: number
  createdAt: string
  updatedAt?: string
  finishedAt?: string
  events?: ReleaseEventView[]
}

// Native counters are disjoint; context usage is never spent token usage.
export interface SessionUsage {
  sessionId: string
  nativeSessionId: string
  eventId: string
  kind: string
  source: string
  model?: string
  effort?: string
  usage?: Usage
  estimatedUsd?: number
  contextUsed?: number
  contextWindow?: number
  at: string
}

/** DSH 用量的来源名（SessionUsage.source，与 internal/wire/usage_segment.go 逐字一致）。 */
export const USAGE_SOURCE_DSH_PROJCACHE = 'dsh.projcache'
export const USAGE_SOURCE_DSH_SEGMENT = 'dsh.segment'
/** DSH 一段同模型同深度的用量增量；不确定的段（certain=false）只计 token、不计价。与 Go `wire.UsageSegment` 逐字段对齐。 */
export interface UsageSegment {
  /** 会话内从 1 递增；段的身份。 */
  seq: number
  /** 段内唯一；不确定段可为空。 */
  model: string
  effort?: string
  /** 起点水位的确认时刻（毫秒）。 */
  startAt: number
  /** 0 / 缺省 = 仍开着。 */
  endAt?: number
  input: number
  cacheRead: number
  cacheCreation: number
  output: number
  certain: boolean
  /** 不确定的原因：watermark_timeout / version_gate / regress。 */
  reason?: 'watermark_timeout' | 'version_gate' | 'regress'
}

// Daemon process telemetry; absent when unsupported or unavailable.
export interface FileDescriptorUsage {
  nearLimit: boolean
  count: number
  softLimit: number
}

export interface TermInputResult {
 sessionId: string
 requestId: string
 result: 'written' | 'failed' | 'unconfirmed'
 reason?: string
}

export interface DeliverAttachment {
  path: string
  name?: string
  mime?: string
  size?: number
}

export interface TermDeliver {
  sessionId: string
  deliveryId: string
  text: string
  source: string
  queuePolicy?: string
  generation?: string
  attachments?: DeliverAttachment[]
  whenBusy?: 'queue' | 'interject'
  onQuestion?: 'wait' | 'dismiss'
  initial?: boolean
  /**
   * relay 发帧时离截止还剩的毫秒数（所有会话均填）。
   * 缺省（undefined）：旧 relay，无截止；≤ 0：已到期；> 0：剩余毫秒数。注意 0 与缺省不同，不能用 `||` 判断。
   */
  deadlineInMs?: number
  /** 无人值守自动续接的守卫；网页发送不填。Go 侧见 internal/wire/term_delivery.go DeliverGuard。 */
  guard?: DeliverGuard
  /** 忙时「立即发送」：把这条写进当前轮，不开新一轮、不等空闲。 */
  join?: boolean
  /** 送达类别：缺省是普通消息；command 是斜杠命令（不开轮，写进去即算送到）。 */
  kind?: 'command'
}

export interface DeliverGuard {
  noWait?: boolean
  noInputAfter?: string
}
/** outcome=waiting 时 reason 的取值（与 internal/wire/term_delivery.go 的 Wait* 逐字一致；waiting_turn 对应 internal/wire/dsh_contract.go 的 WaitTurn）。都不是失败，画面一变就重判。 */
export type TermWaitCode = 'waiting_previous' | 'waiting_start' | 'waiting_answer' | 'waiting_terminal' | 'waiting_draft' | 'waiting_busy' | 'waiting_turn'
/**
 * DSH 送达的结果原因（TermDelivered.reason，与 internal/wire 的 DeliverReason* 逐字一致）：
 * uncertain 挂在 not_confirmed 上，其余挂在 failed 上。
 */
export type DshDeliverReason = 'uncertain' | 'rejected' | 'not_sent' | 'invalid' | 'key_missing' | 'agent_error'
/** 模型选项状态码（ModelsRead.code，与 internal/wire/dsh_contract.go 的 DSHKeyMissing / DSHUpdateRequired 逐字一致）。 */
export type DshModelsCode = 'dsh_key_missing' | 'dsh_update_required' | 'catalog_stale'
/** 命令类已在终端里开始运行（outcome=delivered 的原因，不是失败）。与 Go wire.DeliverReasonShellRunning 同值。 */
export const DELIVER_REASON_SHELL_RUNNING = 'shell_running'
/** 已交给智能体，在下一次工具调用结束或这一轮结束时读到（waiting 的原因）：可撤回、可强制送达。与 Go wire.WaitTool 同值。 */
export const DELIVER_REASON_WAITING_TOOL = 'waiting_tool'
export interface TermDelivered {
  sender?: string
  sessionId: string
  deliveryId: string
  outcome: string
  /** outcome=delivered 时可为 DELIVER_REASON_SHELL_RUNNING；其余取值见 TermWaitCode / DshDeliverReason。 */
  reason?: string
  failedAttachments?: AttachmentFailure[]
  generation?: string
  notSubmitted?: boolean
  erased?: boolean
  returnedToStaged?: boolean
  attempt?: number
  via?: 'pty' | 'queue' | 'acp'
  /** relay 广播给网页时填的送达结论：pending / waiting / committed / queued / delivered / not_confirmed / failed。 */
  receipt?: 'pending' | 'waiting' | 'committed' | 'queued' | 'delivered' | 'not_confirmed' | 'failed'
  /** 谁发起的这次送达：提示只给 kind=page 且 pageId 是本页的那一次。 */
  origin?: { kind: 'page' | 'session' | 'system'; pageId?: string; requestId?: string; sessionId?: string }
  /** 想按图片交付、实际降为文件路径行的附件路径。 */
  asFile?: string[]
  /** 来源会话的标题与角色（relay 补；没有就是网页或系统发的）。 */
  fromName?: string
  fromRole?: 'host' | 'member' | 'session'
}
export interface AttachmentFailure {
  id: string
  name?: string
  code: string
}
export interface TermDeliveryCancel {
  sessionId: string
  deliveryId: string
}

// Connection metadata used by the action device view.
export interface DaemonRestart {
  dispatchSeq?: number
  remoteCommandIds: string[]
  reason?: string
  mode?: 'now' | 'drain' | 'cancel'
  targetRequestId?: string
  sessionIds: string[]
  requestId?: string
}
export interface ActiveRemoteCommand { id: string; summary: string; startedAt: string }
export interface DaemonRemoteWorkSnapshot { startedAt: string; sequence: number; activeRemoteCommands: ActiveRemoteCommand[] }
export interface DaemonRemoteWork { startedAt: string; sequence: number; command: ActiveRemoteCommand; ended: boolean }
export interface DaemonRestartAttempt { requestId: string; phase: string; cancelRequestIds?: string[] | null }
export interface DaemonStartMetadata {
  restartOutboxKnown?: boolean
  restartOutboxPending?: RestartOutboxPending[]
  restartAttemptKnown?: boolean
  restartAttempt?: DaemonRestartAttempt | null
  activeRemoteCommands: ActiveRemoteCommand[]
  remoteWorkSequence: number
  startedAt?: string
  restartResumableSessions?: string[]
}

export interface DaemonRestartResult {
 startedAt: string; requestId: string; status: 'accepted'|'rejected'|'draining'|'exiting'|'canceled'; reason?: string }

export interface RestartOutboxPending { requestId: string; startedAt: string }
export interface DaemonRestartOutbox { restartOutboxKnown: boolean; restartOutboxPending: RestartOutboxPending[]; restartAttemptKnown: boolean; restartAttempt: DaemonRestartAttempt | null; restartSeenThrough: number }

// Reliable event ACK; only this explicit authenticated refusal drops a restart receipt.
export interface DaemonEventAck {
  deliveryId: string
  accepted?: boolean
  reason?: string
  reasonCode?: string
}
const AGENT_KEY_FRAME_TYPES = [
  'agent.key.release',
  'agent.key.ready',
  'agent.key.failed',
  'agent.key.delivered',
  'agent.key.confirmed',
  'agent.key.lease',
  'agent.key.close',
  'agent.key.release.ended',
  'agent.key.state',
] as const
export type AgentKeyFrameType = typeof AGENT_KEY_FRAME_TYPES[number]

export type AgentKeyStateCause = 'hello' | 'changed' | 'retired' | 'stopped' | 'reconcile'

export type KeySupportAccountState = 'ready' | 'unavailable' | 'unknown'

export type KeySupportAccountReason = 'keytail_not_configured' | 'keytail_unreachable' | 'keytail_contract_missing' | 'scope_missing' | 'not_connected' | 'private_tier'

export type KeySupportInjectState = 'ready' | 'unavailable'

export type KeySupportMachineReason = 'daemon_update_required' | 'offline' | 'guard_unavailable' | 'clock_unavailable'

export interface AgentKeyRelease {
  keyVersion?: AgentKeyVersion
  reqId: string
  agent: string
  recipientPk: string
  verifier: string
  locator: string
  bootId: string
}

export interface AgentKeyReady {
  sealed?: { suite: string; enc: string; ct: string }
  keyVersion?: AgentKeyVersion
  reqId: string
  releaseId: string
  bindingId: string
  authSeq: number
  itemGeneration: number
  machineEpoch: number
}

export interface AgentKeyFailed {
  reqId: string
  code: AgentKeyFailureCode
  retryAfterSeconds?: number
}

export interface AgentKeyDelivered {
  reqId: string
  releaseId: string
  bootId: string
}

export interface AgentKeyLease {
  releaseId: string
  leaseSeconds: number
  hardRemainingSeconds: number
}

export interface AgentKeyClose {
  releaseId: string
  reason: string
}

export interface AgentKeyReleaseEnded {
  releaseId: string
  reason: string
}

export interface AgentKeyCurrent {
  bindingId: string
  authSeq: number
}

export interface AgentKeyState {
  ownerKeySeq: number
  current: AgentKeyCurrent | null
  retired: string[]
  cause: AgentKeyStateCause
  causeBindingId?: string
}

export interface KeySupport {
  agentKey?: AgentKeySupport
  account: KeySupportAccount
  binding: KeySupportBinding
  actions: KeySupportActions
  machines: KeySupportMachine[]
}

export interface KeySupportAccount {
  state: KeySupportAccountState
  reason?: KeySupportAccountReason
}

export interface KeySupportBinding {
  active: boolean
  bindingId?: string
  authSeq?: number
  stoppedLocally?: boolean
}

export interface KeySupportActions {
  canSetup: boolean
  canReplace: boolean
  canStop: boolean
}

export interface KeySupportMachine {
  machineId: string
  inject: KeySupportInjectState
  reason?: KeySupportMachineReason
}

/** 机器的密钥状态。网页通过 code 选择文案，由 actions 决定按钮。 */
export type MachineKeyCode =
  | 'machine_offline' | 'daemon_update_required' | 'injection_update_required' | 'private_tier' | 'machine_unavailable'
  | 'key_retrying' | 'machine_login_required' | 'key_unusable' | 'models_loading' | 'saved_key_provided'
  | 'local_config' | 'key_missing' | 'models_unavailable' | 'key_sync_pending'
  | 'local_unverified' | 'local_key_missing' | 'saved_key_unavailable' | 'none_needed'
export type MachineKeyActionName = 'update' | 'manage_keytail' | 'retry' | 'setup' | 'replace' | 'stop' | 'refresh_models' | 'login'
export interface MachineKeyResult {
  uiRow: 1 | 2 | 3 | 4 | 5 | 6 | 13 | 7 | 8 | 9 | 10 | 11 | 12
  code: MachineKeyCode
  actions: MachineKeyActionName[]
}

/** 「等你决定」中用于填写或停止使用 DeepSeek 密钥的卡片。 */
export type AgentKeyDecisionStatus = 'pending' | 'completed' | 'declined' | 'expired' | 'superseded'
export interface AgentKeyDecisionTarget {
  /** 第一次填写时没有授权：bindingId 为 null、authSeq 为 0。 */
  bindingId: string | null
  authSeq: number
}
export interface AgentKeyDecision {
  id: string
  kind: 'agent_key.fill' | 'agent_key.stop'
  status: AgentKeyDecisionStatus
  agent: string
  /** 只有填写卡有。 */
  intent?: 'setup' | 'replace'
  target: AgentKeyDecisionTarget
  createdAt: string
  expiresAt: string
  /** 只有停止卡有：受影响的电脑数。 */
  affectedMachineCount?: number
}

export type AgentKeyFailureCode = 'no_binding' | 'managed_tier_required' | 'ai_access_none' | 'not_permitted' | 'keytail_unreachable' | 'rate_limited' | 'machine_not_owned' | 'superseded' | 'contract_error' | 'machine_login_required'

export interface ModelsRead {
  cliVer?: string
  reading?: boolean
  status: string
  code?: string
  at?: string
}

/** Codex 对话与终端的对应状态：following = 对得上；paused = 分不清终端里正在进行的是哪个对话（网页对话记录暂停更新）。 */
export type SyncState = 'following' | 'paused'

/** session.sync_state：daemon → relay。网页不直接收这一帧，看会话快照里的 syncState。 */
export interface SessionSyncState {
  sessionId: string
  state: SyncState
  observedAtMs: number
}

export interface SessionLiveState {
  sessionId: string
  lastCommand?: LastCommand
  syncState?: SyncState
  syncObservedAtMs?: number
  effortState?: string
  toolsAttached?: boolean
  mcpState?: Record<string, string>
  convShapes?: ConvShape[]
}

export interface DisconnectInfo {
  reason: string
  uptimeMs: number
  errText?: string
}

// 与 Go agent_install.go 同步。未知值保留为 string，由消费者走兜底。
export type AgentInstallState = 'absent' | 'preparing' | 'repairing' | 'ready' | 'updating' | 'updateFailed' | 'failed' | (string & {})
export type AgentInstallReason = 'node_missing' | 'download_failed' | 'integrity_mismatch' | 'install_failed' | 'self_check_failed' | 'switch_failed' | 'disk_space' | 'blocked_by_security' | 'platform_unsupported' | 'permission_denied' | 'runtime_unavailable' | 'lock_mismatch' | (string & {})
export type AgentInstallPlatform = 'arch' | 'libc' | 'os_too_old' | 'not_verified' | (string & {})

export interface InstallAgent {
  agent: string
  requestId?: string
  retry?: boolean
  /** relay 只对声明了 agent.install.v2 的电脑携带：预览时读到的锁定版本；与本机不同则回 lock_mismatch。 */
  version?: string
}

export interface AgentInstallProgress {
  /** 本次安装尝试实际已下载的字节，只增不减；总量已知时不超过总量。 */
  doneBytes: number
  /** 本次要下载的字节；0 = 总量未知（只报已下载量）；doneBytes == totalBytes > 0 = 下载已完成、正在完成安装。 */
  totalBytes: number
}

export interface AgentInstallPlan {
  downloadBytes: number
  diskBytes: number
}

export interface AgentInstallResult {
  agent: string
  requestId?: string
  trigger: 'user' | 'agent' | 'upgrade' | 'repair' | (string & {})
  ok: boolean
  reason?: AgentInstallReason
  bytes: number
  millis: number
}

/** Requested means dispatched, before the daemon reports progress. Unknown values retain fallback. */
export type AgentInstallStatus = 'requested' | 'installing' | 'failed' | (string & {})

export type UpdateDownloadMode = 'delta' | 'compressed' | 'full'
export interface UpdateDownload {
  version: string
  mode: UpdateDownloadMode
  bytes: number
}

export interface AgentLogin {
  where: 'tui' | 'shell'
  command: string
}

export interface PermissionModeInfo {
  mode: string
  kind?: string
  native?: string
  limits?: string[]
}

export interface AgentQuotaCap {
  read: 'yes' | 'no'
  reason?: string
}

export interface AgentSayHiCap {
  offered: boolean
  reason?: string
}

export interface AgentCaps {
  /** 这家能不能当自动化用、怎么跑；不能时缺省。 */
  automation?: AgentAutomationCap
  resumeKeepsContext?: boolean
  opaqueBackground?: boolean
  nativeSelectionCopy?: boolean
  login?: AgentLogin
  permissionModeInfo?: PermissionModeInfo[]
  quota?: AgentQuotaCap
  sayHi?: AgentSayHiCap
  phaseShape?: string
  readOnlyWork?: boolean
  perModelEfforts?: boolean
  dispatchable: boolean
  resume: boolean
  joinRunningTurn: boolean
  sendNowMode?: SendNowMode
  status: 'full' | 'basic' | 'quiet'
  permissionModes: string[] | null
  unattendedWrite: boolean
  imageGenerate: boolean
  secretDelivery: boolean
  acp: boolean
  /** 这台电脑上这家智能体能接收存好的密钥的权限档（含 default / attended）；旧 daemon 不报。 */
  secretModes?: string[]
  /** 默认是否免逐条批准：auto 自动 / allow_all 全部放行 / native 本来就不逐条问 / ask 只能逐条确认；缺省 = 不确定。旧 daemon 不报。 */
  autoApproval?: 'auto' | 'allow_all' | 'native' | 'ask'
  /** 这个智能体本身的默认就不逐条询问（对话里「智能体自己的默认」那一行据此区分写法）。 */
  nativeNoPrompt?: boolean
}

export interface CustomAgent {
  id: string
  display: string
  argv: string[]
}

/** 这台电脑上某智能体的「沙箱支持」状态；不需要时整个字段缺省。与 Go wire.AgentSandbox 逐字对齐。 */
export interface AgentSandbox {
  state: 'suggested' | 'enabled' | 'stale' | 'failed'
}

export interface AgentInfo {
  tier?: '' | 'custom'
  sandbox?: AgentSandbox
  custom?: CustomAgent
  caps?: AgentCaps
  accountStatus?: 'detected' | 'not_logged_in' | 'unsupported' | 'unavailable'
  installDownload?: UpdateDownload
  /** True only when lifecycle frames echo runId; absent/false means legacy. */
  runIdEcho?: boolean
  readiness?: boolean
  terminal?: boolean
  deliveredOn?: DeliveredOn
  runtimeKey?: AgentRuntimeKeyFacts
  conversation?: ConvSupport
  diagnostic?: { agent: string; found: boolean; lookup: string; wrapper: string; executable: string; versionStatus: string; version?: string; authentication: string; durationMs: number }
  name: string
  vendor: string
  installed: boolean
  path?: string
  version?: string
  reportChannel?: string
  models?: string[]
  efforts?: string[]
  modelEfforts?: Record<string, string[]>
  modelLabels?: Record<string, string>
  defaultModel?: string
  defaultEffort?: string
  leadCapable?: string
  modelsRead?: ModelsRead
  selfInstall?: boolean
  install?: AgentInstallStatus
  installReason?: AgentInstallReason
  installState?: AgentInstallState
  installProgress?: AgentInstallProgress
  installPlan?: AgentInstallPlan
  installNeedBytes?: number
  installPlatform?: AgentInstallPlatform
  installRetryAt?: number
  installVersion?: string
  /** 这一家现在用的是云鸢装的（managed）还是用户自己装的（self）；缺省 = 旧版电脑没报。 */
  installSource?: 'managed' | 'self'
  status?: string
  features?: Record<string, string>
}
export interface AuthReject {
  error: string
  reason?: string
}

export interface DaemonUpgrade {
  targetVersion: string
  runId?: string
  reason?: 'user-forced'
  expiresAt?: string
  delaySeconds?: number
  force?: boolean
  maxDeferSeconds?: number
  cancel?: boolean
}

export interface Heartbeat {
  legacyData?: string[]
  nativeTelemetryFailuresTotal?: number
  reconnectsTotal?: number
  heartbeatFailuresTotal?: number
  cpuPercent?: number
  memUsedPercent?: number
  diskUsedPercent?: number
  disks?: DiskMetric[]
  fileDescriptors?: FileDescriptorUsage
  upgradeBlockersKnown?: boolean
  upgradeBlockers?: UpgradeBlocker[]
  upgradeInProgress?: boolean
  upgradeRunId?: string
  upgradeTarget?: string
}

export interface UpdateWaitReason {
  code?: string
  scope?: string
  sessionId?: string
  jobId?: string
  runId?: string
  target?: string
  minVersion?: string
  version?: string
  cause?: string
  count?: number
  since?: string
  nextAt?: string
  nextAtSource?: 'send' | 'relay' | 'daemon'
}

export interface DaemonUpgradeStatus {
  downloadMode?: UpdateDownloadMode
  downloadBytes?: number
  targetVersion?: string
  event: string
  level?: string
  detail?: string
  runId?: string
}

export interface AdminRunAvailability {
  available: boolean
  reason?: 'platform_unsupported' | 'terminal_off' | 'container' | 'sudo_missing' | 'extra_auth'
  templates: AdminTemplateInfo[]
  commands?: boolean
}

export interface AdminTemplateInfo {
  name: string
  summary: Record<'zh' | 'en', string>
  params: AdminTemplateParam[]
}

export interface AdminTemplateParam {
  name: string
  values: string[]
}

export interface RunningRun {
  sessionId: string
  runId: string
  ready: boolean
}

export interface Hello {
  legacyData?: string[]
  customAgentsRev?: number
  lastUpdateDownload?: UpdateDownload
  eventOutboxEpoch?: string
  eventOutboxPendingKnown?: boolean
  eventOutboxPendingSessions?: string[]
  upgradeRunId?: string
  upgradeInProgress?: boolean
  bootId?: string
  adminRun?: AdminRunAvailability
  restartOutboxKnown: boolean
  restartOutboxPending: RestartOutboxPending[] | null
  restartAttemptKnown: boolean
  restartAttempt: DaemonRestartAttempt | null
  activeRemoteCommands: ActiveRemoteCommand[] | null
  remoteWorkSequence: number
  startedAt?: string
  restartResumableSessions?: string[]
  machineId: string
  hostname?: string
  os?: string
  agents?: AgentInfo[]
  workspace?: string
  version?: string
  buildRef?: string
  caps?: string[]
  runningSessions?: string[]
  runningRuns?: RunningRun[]
  startingRuns?: RunningRun[]
  sessionStates?: SessionLiveState[]
  failedVersions?: string[]
  launcherRecovery?: { reason?: string; vanishedVersion?: string; evidence?: string }
  failedVersionReasons?: Record<string, string>
  hasRunningSessions?: boolean
  endedSessions?: string[]
  resumableSessions?: string[]
  lastDisconnect?: DisconnectInfo
  allowShell?: boolean
  fsAuthPending?: string[]
  credFileFallback?: boolean
  secretUnavailable?: string
  addonHost?: AddonHostHello
}

export interface AgentsUpdated {
  customAgentsRev?: number
  agents?: AgentInfo[]
}

// S1c: K is identity only. Hello.bootId independently declares each process boot.
export interface AgentRuntimeKeyIdentity {
  ownerSub: string
  bindingId: string
  authSeq: number
  itemGeneration: number
  machineId: string
  machineEpoch: number
  bootId: string
}
export type AgentRuntimeKeyAcquireState = 'idle' | 'in_progress' | 'usable' | 'failed'
export interface AgentRuntimeKeyAcquire {
  state: AgentRuntimeKeyAcquireState
  code?: AgentKeyFailureCode
  key?: AgentRuntimeKeyIdentity
}
export type AgentRuntimeKeyProbeSource = 'key' | 'local'
export interface AgentRuntimeKeyProbe {
  source: AgentRuntimeKeyProbeSource
  key?: AgentRuntimeKeyIdentity
  at: string
}
export type AgentRuntimeKeyMachineReason = 'clock_unavailable' | 'guard_unavailable'
export type AgentRuntimeKeyLocalState = 'unverified' | 'verified' | 'missing'
export interface AgentRuntimeKeyFacts {
  /** Missing on older daemons; does not prove the local key is usable. */
  local?: AgentRuntimeKeyLocalState
  inject: boolean
  acquire: AgentRuntimeKeyAcquire
  probe?: AgentRuntimeKeyProbe
  machineReason?: AgentRuntimeKeyMachineReason
}
export interface UsageTokens {
  input: number
  output: number
  cacheRead: number
  cacheWrite: number
}
export interface SessionUsageReport {
  sessionId: string
  nativeSessionId: string
  source: string
  ledgerEpoch: string
  prevRevision?: number
  revision: number
  mode: string
  final: boolean
  coverage: string
  tokens: UsageTokens
  messages: number
  estimatedUsd?: number
  firstAt: string
  lastAt: string
  at: string
}
export interface SessionUsageResync {
  sessionId: string
  nativeSessionId: string
  ledgerEpoch: string
  haveRevision: number
}

export type AgentKeySource = 'saved' | 'local'
export interface AgentKeyVersion {
  bindingId: string
  vaultVersion: number
}
export interface AgentKeyConfirmed {
  reqId: string
  releaseId: string
}
export interface AgentKeySupport {
  account: AgentKeyAccount
  machines: AgentKeyMachine[]
  actions: AgentKeyActions
}
export interface AgentKeyAccount {
  state: 'A0' | 'A1' | 'A2' | 'A3'
  code?: string
  checkedAt: string
  keyVersion?: AgentKeyVersion
}
export interface AgentKeyMachine {
  machineId: string
  state: 'M0' | 'M1' | 'M2' | 'M3'
  code?: string
  local?: AgentRuntimeKeyLocalState
}
export interface AgentKeyActions {
  canSetup: boolean
  canReplace: boolean
  canStop: boolean
  canManage: boolean
  canRetry: boolean
}

/** Relay-authored model-read plan, aligned with wire.AgentRunOptionsRequest. */
export interface AgentRunOptionsRequest {
  reqId: string
  agent: string
  keySource?: AgentKeySource
  keyVersion?: AgentKeyVersion
}

// DSR v1 contract. These declarations do not enable lifecycle or readiness behavior.
export type SessionPhaseValue = 'preparing' | 'ready' | 'turn_running' | 'turn_failed' | 'ended'
export type DeliveredOn = 'record' | 'response'
export const AGENT_READINESS_VERSION = 1
export const DAEMON_GENERATION_PREFIX = 'd:'
export interface TurnFailure {
  code: number
  message: string
  data?: unknown
  /** 结束原因是「这个账号用不了这个模型」时的模型名（填进文案的 {model}）。 */
  model?: string
  /** 原生那一行原文；网页放进「详情」折叠并截前 200 字，relay 不拼文案。 */
  detail?: string
}

export interface FailureData {
  failure?: ProviderFailure
}

export interface ProviderFailure {
  code: string
  status?: number
  providerRetryAfterMs?: number
  requestId?: string
}

export interface SessionUpgradeDrain {
  sessionId: string
  runId: string
  shutdown?: boolean
}

export interface SessionPhase {
  sessionId: string
  runId: string
  phase: SessionPhaseValue
  waiting: boolean
  generation?: string
  code?: string
  failure?: TurnFailure
  /** Claude Code 对话：这一轮答完后还在跑的后台任务数（只给声明了能力位的 daemon 的对话；不改 phase，只用于显示）。 */
  backgroundShells?: number
  at: number
}

export interface AgentReadiness {
  version: number
  checkId: string
  machineId: string
  agent: string
  checkedAt: number
  expiresAt: number
  ready: boolean
  items: ReadinessItem[]
  catalog?: ReadinessCatalog
}

export interface ReadinessKeySource {
  kind: 'bound' | 'local'
  credentialId?: string
  keyVersion?: AgentKeyVersion
}

export interface AgentReadinessCheck {
  checkId: string
  sessionId?: string
  agent: string
  provider: string
  keySource: ReadinessKeySource
  keyBalanceOnly?: boolean
  version: number
}

export interface ReadinessItem {
  id: ReadinessItemID
  state: ReadinessState
  code?: string
  detail?: ReadinessDetail
}

export interface ReadinessDetail {
  version?: string
  currency?: string
  amount?: string
}

export interface ReadinessCatalog {
  digest: string
  default: ReadinessSelection
  models: ReadinessModel[]
}

export interface ReadinessSelection {
  model: string
  effort: string
}

export interface ReadinessModel {
  provider?: string
  family?: string
  id: string
  label: string
  efforts: string[]
  image: ImageSupport
}

export interface SessionAttachmentRequest {
  sessionId: string
  files: AttachmentFile[]
}

export interface StagedAttachmentRequest {
  files: AttachmentFile[]
}

export interface AttachmentFile {
  name: string
  mime: string
  size: number
}

export interface SessionAttachmentResponse {
  attachmentId: string
  path: string
  name: string
}

export interface StagedAttachmentResponse {
  stagedId: string
  name: string
  expiresAt: number
}

export { DSR_PROVIDER_FAILURE_CODES } from './dsrDF'

export type ReadinessState = 'ok' | 'failed' | 'unknown' | 'not_applicable'
export type ImageSupport = 'yes' | 'no' | 'unknown'
export type ReadinessItemID = 'runtime' | 'key_bound' | 'key_exchange' | 'key_valid' | 'balance' | 'catalog'

export interface SessionAttachmentsResponse {
  attachments: SessionAttachmentResponse[]
}
export interface StagedAttachmentsResponse {
  attachments: StagedAttachmentResponse[]
}

/** 已结束对话「能不能接上」的现查结果（GET /v1/sessions/:id/continue 与 read_conversation 的 continue 字段）。 */
export interface HistoryContinue {
  available: boolean
  /** not_main / not_found / machine_offline / checked_by_flag / check_timeout / resuming / session_not_ended / no_record / unsupported / workspace_missing / native_missing */
  reason?: string
}
/** 检索结果的一行：命中在哪一栏与命中处的片段。旧归档没有会话时 taskId 为空，落到只读记录视图。 */
export interface HistorySearchItem {
  taskId?: string
  sessionId?: string
  archiveId?: string
  title: string
  outcome?: string
  endedAt?: number
  historyAt?: number
  hit: { field: 'title' | 'outcome' | 'content'; snippet?: string }
}
export interface HistorySearchPage { items: HistorySearchItem[]; next?: string }
/** 历史会话里的一个对话；record 是这个对话的记录状态：ready / pending / failed / none。 */
export interface HistoryConversation {
  sessionId: string
  role?: string
  machineId?: string
  agent?: string
  startedAt?: number
  endedAt?: number
  record: 'ready' | 'pending' | 'failed' | 'none'
}
/** 历史分组里的一条会话（顺序与左栏一致：historyAt 倒序）。 */
export interface HistorySessionItem {
  actionId?: string
  title: string
  outcome?: string
  endedAt?: number
  historyAt?: number
  conversations: HistoryConversation[]
}
export interface HistorySessionPage { items: HistorySessionItem[]; next?: string; legacyRecords?: import('./fileTree').LegacyRecordProgress }
/** read_conversation 的返回：进行中取 daemon 窗口（与网页同一快照），已结束取记录。 */
export interface ConversationRead {
  sessionId: string
  source: 'live' | 'record'
  support?: ConvSupport
  record?: ConvRecordMeta
  items: ConvItem[]
  olderSeq?: number
  lastSeq?: number
  continue?: HistoryContinue
  /** 读取这一刻，条目里出现的文件路径还在不在（只对 kind=file 的 embeds 与附件）。 */
  fileChecks?: ConvFileCheck[]
}
export interface ConvFileCheck { path: string; presence: 'present' | 'missing' | 'outside' | 'machine_offline' | 'unknown'; readWith?: string }
/** 旧归档链接的落点：有会话的落到会话，没有会话的旧归档落到记录视图。 */
export interface ArchiveLocate { taskId?: string; sessionId?: string; archiveId?: string; record?: 'ready' | 'pending' | 'failed' | 'none' }

export interface ConvSubtaskSummary {
  sessionId: string
  running: number
  done: number
  failed: number
  stopped: number
  longestRunningSince?: number
}

/** Owner-scoped cloud server update; mirrors wire.ServerState. */
export interface ServerState {
  serverId: string
  name: string
  state: string
  code?: string
  accessMode: string
  provider: string
  host: string
  port: number
  username: string
  hostKeyFp?: string
  keyMode: string
  passwordLoginDisabled: boolean
  machineId?: string
  purpose?: string
  /** 云鸢一键创建的（云厂商那边有对应实例）：卡片上可以「释放…」。 */
  kiteManaged?: boolean
  updatedAt: number
}

/** Owner-scoped container update; mirrors wire.ContainerState. */
export interface ContainerState {
  containerId: string
  name: string
  nameCustom?: boolean
  restarting?: boolean
  agent: string
  channel: string
  purpose: string
  state: string
  code?: string
  machineId?: string
  idleDeadline?: number
  archiveDeadline?: number
  savedAt?: number
  savedBytes?: number
  blocksCharged: number
  disk?: ContainerDisk
}

export interface ContainerDisk {
  limitGB: number
  usedGB: number
  sampledAt?: number
  nearFull: boolean
}

export interface ContainerPrice {
  pointsPerBlock: number
  blockMinutes: number
  priceVersion: number
}

export interface ContainerAgentCapability {
  agent: string
  sessionAgent?: string
  persistsAgentAccounts?: boolean
  channels: string[]
  hostedRun: boolean
}

/** 运营开关的改动：首版只有 containerPlatform。 */
export interface OpsSwitchAsk {
  name: string
  value: boolean
}

export interface ContainerFeatures {
  cloudServers: boolean
  dshContainers: boolean
  containerPower?: boolean
  containerPlatform: boolean
  platformModelFiling: { model: string; filingNo: string } | null
  containerPrice: ContainerPrice
  containerAgents: ContainerAgentCapability[]
}

// Contract only; creator UI consumes Lumi job views.
export interface AppRunPhase { runId: string; phase: string; at: string }

export interface AppRunStep { phase: string; at: string }
export interface AppUploadSlot { key: string; url: string; method: string; headers: Record<string, string> }
export interface AppWorkTicket { v: number; kind: string; expiresAt: string; maxBytes?: number; uploads?: AppUploadSlot[]; token?: string }
export interface AppRunRequest { runId: string; kind: string; agent: string; skill: string; locale: string; input: unknown; workTicket: AppWorkTicket }
export interface AppRunImage { key: string; width: number; height: number }
export interface AppRunResult { runId: string; state: string; endCode: string; agentVersion?: string; images?: AppRunImage[] }
export interface AppRunCancel { runId: string }
export interface AppRunReceipt { runId: string; received: boolean }

export interface ReviewAttempt { round: number; state: 'capturing' | 'done' | 'failed' | 'blocked'; code?: string; planned: number; done: number; startedAt: string }
export interface DecisionViewReview {
  imagesPurged?: boolean
  state: 'waiting' | 'capturing' | 'ready' | 'partial' | 'failed' | 'submitted' | 'closed' | (string & {})
  round: number; itemCount: number; planned: number; attempt?: ReviewAttempt; shotCount: number; thumbIds?: string[]
  stale?: 'page_updated' | 'aged'; reviewing?: boolean; updateOffered?: boolean; capturedAt?: string; submittedAt?: string; verdict?: 'approved' | 'changes'
}
export interface ReviewItem { index: number; text: string; path?: string }
export interface ReviewShot {
  id: string; round: number; items: number[]; path: string; viewport: string; state: 'ok' | 'failed'; code?: string; httpStatus?: number; redirectedTo?: string
  width: number; height: number; dpr: number; cssWidth: number; truncated?: boolean; bytes: number; mime?: string; url?: string; thumbUrl?: string; urlExpiresAt?: string
}
export interface ReviewMark {
  id: string; seq: number; shotId: string; kind: 'ellipse' | 'arrow' | 'pen' | 'text'; color: 'red' | 'yellow' | 'blue'; width: 1 | 2 | 3
  x: number; y: number; w: number; h: number; x2: number; y2: number; points?: [number, number][]; text?: string
}
export interface ReviewAnnotated { shotId: string; imageId?: string; width: number; height: number; uploadRef?: string }
export interface ReviewItemFeedback { index: number; verdict: '' | 'ok' | 'change'; comment: string; marks: ReviewMark[]; annotated?: ReviewAnnotated[] }
export interface ReviewBody { comment: string; items: ReviewItemFeedback[] }
export interface ReviewDraft { version: number; round: number; updatedAt: string; body: ReviewBody }
export interface ReviewFeedback extends ReviewBody { verdict: 'approved' | 'changes'; round: number; submittedAt: string; submittedVia: 'app' | 'web'; imagesPurged?: boolean }
export interface ReviewDoc extends DecisionViewReview { decisionId: string; title: string; note?: string; agent?: string; machineLabel?: string; expiresAt: string; items: ReviewItem[]; shots: ReviewShot[]; draft?: ReviewDraft; feedback?: ReviewFeedback }

// ── 插件（/v1/plugins）：与 Go 一侧 wire/plugins.go 逐字段对齐 ─────────────────────────────

export type PluginSource = 'official' | 'builtin' | 'third_party' | 'custom'
export type PluginKind = 'package' | 'custom_tools' | 'custom_guide'

export interface PluginRunOn {
  kind: 'remote' | 'cloud' | 'machine'
  machineId?: string
  machineName?: string
}

export interface PluginTool {
  name: string
  label: LocalText
  risk: 'read' | 'write' | 'cost' | 'delete' | 'unrated'
  confirmWrite?: boolean
}

export interface PluginPermissions {
  tools: PluginTool[]
  credentials?: PluginCredentials
  hosts: string[]
  runOptions: string[]
}

export interface PluginCredentials {
  fields: OpsCredField[]
  help: LocalText
}

export interface PluginRiskChange {
  tool: string
  field: 'risk' | 'confirmWrite' | 'previewTool' | 'internal' | 'server'
  from: string
  to: string
}

export interface PluginDiff {
  added: PluginTool[]
  removed: PluginTool[]
  changed: PluginRiskChange[]
  credentialsChanged: boolean
  hostsChanged: string[]
  serversChanged: boolean
  widens: boolean
}

export interface PluginCard {
  id: string
  position: 'plugin_detail' | 'ops_connection'
  kind: 'status' | 'metric' | 'list' | 'actions'
  title: LocalText
}

export interface PluginView {
  installId: string
  kind: PluginKind
  name: string
  toolPrefix?: string
  displayName: LocalText
  description: LocalText
  category: string
  version?: string
  source: PluginSource
  publisher?: string
  scope: MCPSource
  state: 'installing' | 'active' | 'disabled' | 'revoked' | 'broken' | 'failed'
  code?: string
  runOn: PluginRunOn
  serviceId?: string
  skillId?: string
  credentialState: 'ready' | 'needs_binding' | 'expired' | 'revoked' | 'none'
  credentialLabel?: LocalText
  policy?: OpsPolicy
  availableVersion?: string
  availableDiff?: PluginDiff
  missingTools?: string[]
  permissions: PluginPermissions
  cards: PluginCard[]
  lastUse?: PluginLastUse
  custom?: PluginCustom
  editable: boolean
}

export interface PluginLastUse {
  at: string
  tool: LocalText
  countToday: number
}

export interface PluginCustom {
  endpointHost?: string
  authKind?: 'none' | 'token' | 'oauth'
  egress?: OpsEgress
  audience: PluginAudience
  when?: string
  body?: string
  toolRefs?: PluginToolRef[]
}

export interface PluginAudience {
  scope: 'user' | 'team'
  name?: string
  members?: number
}

export interface PluginToolRef {
  plugin: LocalText
  tool: LocalText
  name: string
  ref: string
}

export interface PluginListing {
  name: string
  displayName: LocalText
  description: string
  category: string
  version: string
  source: PluginSource
  installId?: string
}

export interface PluginInstallPreview {
  inspectId: string
  listing: PluginListing
  permissions: PluginPermissions
  signed: boolean
  sha256: string
  previewHash: string
}

export interface PluginCardData {
  id: string
  status: 'ok' | 'empty' | 'unreachable' | 'permission_denied' | 'unsupported'
  data?: unknown
  at: string
}

export interface PluginInstallResult {
  status: 'installed' | 'needs_confirmation' | 'already_installed' | 'upgraded'
  plugin?: PluginView
  callId?: string
  decisionIds?: string[]
  preview?: OpsPreview
  connectCard?: string
}

export interface PluginCatalogPage {
  items: PluginListing[]
  nextCursor?: string
}

export const CapAddonHost = 'addon.host.v1'
export const TypeAddonPrepare = 'addon.prepare'
export const TypeAddonReady = 'addon.ready'
export const TypeAddonFailed = 'addon.failed'
export const TypeAddonInvoke = 'addon.invoke'
export const TypeAddonResult = 'addon.result'
export const TypeAddonStop = 'addon.stop'

export interface AddonHostHello {
  platform: string
  recipientPk: string
}

export interface AddonArtifact {
  url: string
  sha256: string
}

export interface AddonPrepare {
  installId: string
  prepareId: string
  name: string
  version: string
  artifact: AddonArtifact
  signed: boolean
}

export interface AddonReady {
  installId: string
  prepareId: string
  version: string
  code?: string
}

export type AddonFailed = AddonReady

export interface AddonSealedCredentials {
  suite: string
  enc: string
  ct: string
}

export interface AddonInvoke {
  reqId: string
  installId: string
  version: string
  server: string
  tool: string
  arguments: Record<string, unknown>
  meta: Record<string, unknown>
  sealedCredentials?: AddonSealedCredentials
  timeoutMs: number
}

export type AddonResult = { reqId: string } & (
  | { result: unknown; code?: never }
  | { result?: never; code: string }
)

export interface AddonStop {
  installId: string
  remove: boolean
}

// ── 运维（/v1/ops/*，/v1/servers/*）：与 Go 一侧 wire/ops.go 逐字段对齐 ─────────────────────────────

/** 中英两份文案；界面按当前语言取，缺的那份回落另一份。 */
export interface LocalText { zh: string; en: string }
/** 金额：最小货币单位（分）+ ISO 4217 币种。 */
export interface Money { amountMinor: number; currency: string }
export type OpsRisk = 'read' | 'write' | 'cost' | 'delete' | 'unrated'
export type OpsProvide = 'billing' | 'resources' | 'health' | 'activity'
export type OpsHealth = 'ok' | 'partial' | 'credential_expiring' | 'balance_low' | 'needs_you' | 'needs_binding' | 'auth_failed' | 'unreachable' | 'disabled'
export type OpsBlockStatus = 'ok' | 'permission_denied' | 'unreachable' | 'unsupported' | 'empty'
export type OpsWriteMode = 'direct' | 'ask'
export interface OpsPolicy {
  read: 'direct' | 'off'
  write: OpsWriteMode | 'off'
  cost: 'ask' | 'off'
  delete: 'ask' | 'off'
  unrated: 'ask' | 'off'
}
export type OpsScope = 'user' | 'team' | 'org'

export interface OpsCredField { key: string; label: LocalText; secret: boolean }
export interface OpsToolView { name: string; label: LocalText; risk: OpsRisk }
export interface OpsCatalogEntry {
  id: string
  name: LocalText
  blurb: LocalText
  source: 'official' | 'kite'
  pluginSource?: string
  authKind: string
  fields: OpsCredField[]
  provides: OpsProvide[]
  tools: OpsToolView[]
  help: LocalText
  /** 能一键开云服务器的服务：连接时还要在保管应用里准备一份登录密钥对。 */
  cloudServers?: boolean
}
export interface OpsEgress { machineId: string; machineName: string; online: boolean }
export interface OpsBillItem { label: string; amount: Money }
export interface OpsBilling {
  status: OpsBlockStatus
  balance?: Money
  monthToDate?: Money
  forecast?: Money
  lastMonth?: Money
  items?: OpsBillItem[]
  fetchedAt: string
}
export type OpsResourceAction = 'start' | 'stop' | 'release' | 'edit' | 'delete' | 'open_device'
export interface OpsTerminal {
  state: 'ready' | 'not_joined' | 'joining' | 'needs_fix' | 'stopped'
  serverId?: string
  kind?: 'ssh' | 'host'
  address: string
  name?: string
  joinable: boolean
}
export interface OpsResource {
  terminal?: OpsTerminal
  publicAddresses?: string[]
  id: string
  kind: string
  name: string
  state: string
  region?: string
  monthly?: Money
  detail?: string
  deviceId?: string
  kiteManaged?: boolean
  actions: OpsResourceAction[]
}
export interface OpsKindCount {
  kind: string
  status: 'ok' | 'not_activated' | 'unreachable'
  count?: number
}
export interface OpsResources {
  kinds?: OpsKindCount[]
  status: OpsBlockStatus
  code?: string
  total: number
  rows: OpsResource[]
  next?: string
  fetchedAt: string
  access?: 'not_allowed'
  name?: string
  policy?: OpsPolicy
}
export interface OpsPolicyAdjustment {
  tier: 'delete'
  requested: 'direct'
  applied: 'ask'
  message: LocalText
}
export interface OpsConnection {
  policy: OpsPolicy
  policyAdjustment?: OpsPolicyAdjustment
  policyEditable: boolean
  access?: 'not_allowed'
  serviceId: string
  catalogId: string
  name: string
  account: string
  scope: OpsScope
  health: OpsHealth
  healthCode?: string
  expiresAt?: string
  egress?: OpsEgress
  billing?: OpsBilling
  resources?: OpsResources
  writeMode: OpsWriteMode
}
export interface OpsOverview { connections: OpsConnection[] }

/** kind=automation：自动化在你不在时想做的事；name 是自动化名，botId / runId / runAt 指向那一次运行（卡上「看这次运行」）。 */
export interface OpsActor { kind: 'me' | 'agent' | 'member' | 'kite' | 'automation'; name: string; sessionId?: string; actionId?: string; actionName?: string; botId?: string; runId?: string; runAt?: string }
export interface OpsPreviewItem { kind: string; name: string; detail?: LocalText; note?: LocalText; cost?: Money; costPer?: 'hour' | 'day' | 'month' }
export interface OpsQuote { unit: Money; per: 'hour' | 'month' | 'once'; bandwidth?: Money; bandwidthPer?: 'GB'; monthlyEstimate?: Money; revalidatedAt?: string }
export interface OpsPreview {
  summary: LocalText
  lines: LocalText[]
  quote?: OpsQuote
  deletes?: OpsPreviewItem[]
  keepsBilled?: OpsPreviewItem[]
  keepsFree?: OpsPreviewItem[]
  reason?: string
  previewHash: string
}
/** 「等你决定」运维卡（kind=ops_call）与操作记录共用的一行。 */
export interface OpsCallView {
  callId: string
  serviceId: string
  serviceName: string
  tool: string
  toolLabel: string
  risk: OpsRisk
  status: string
  code?: string
  kind: 'call' | 'connect' | 'checkin_failed'
  who: OpsActor
  preview?: OpsPreview
  priorUnknown?: boolean
  settledBy?: string
  catalogId?: string
  serverId?: string
  createdAt: string
  decidedAt?: string
  finishedAt?: string
  expiresAt?: string
  /** 只在 kind=connect 的卡上有：智能体建议用的那份凭据（编号、名称、适用程度；没有值）。 */
  credential?: { id: string; name: string; fit: 'matched' | 'untagged' }
}
export interface OpsCallsPage { calls: OpsCallView[]; next?: string }
/** 释放前清单：三组资源 + 本月已花（POST /v1/servers/:id/release 前的 GET release-preview）。 */
export interface OpsReleasePreview extends OpsPreview { monthToDate?: Money; serverName: string; provider: LocalText }

// ── 群聊：relay → web 的 group.event 与群聊接口返回的视图。字段与 contracts/group-wire-v1.json 逐一对应（dsrContract.test.ts 比对）。──
export type GroupEventKind = 'group' | 'member' | 'topic' | 'message' | 'file' | 'removed'
export type GroupTopicState = 'discussing' | 'paused' | 'ending' | 'ended'
export type GroupPauseReason = 'owner' | 'rounds' | 'budget'
/** full 全部成员都报了用量；partial 部分成员只按轮数计；rounds_only 全按轮数计。 */
export type GroupUsageMode = 'full' | 'partial' | 'rounds_only'
/** 成员此刻的显示状态（服务端读时计算）。 */
export type GroupMemberState = 'joining' | 'join_failed' | 'writing_minutes' | 'idle' | 'paused' | 'thinking' | 'queued' | 'failed' | 'skipped' | 'read'
export type GroupJoinState = '' | 'starting' | 'failed'
export type GroupMessageKind = 'say' | 'skip' | 'system' | 'minutes'
export type GroupAuthorKind = 'owner' | 'member' | 'human' | 'system'
/** agent 是群里的智能体成员；human 是外部成员（只有加了真人的版本才会出现）；bot 是自动化成员（没有会话，只发言）。 */
export type GroupMemberKind = 'agent' | 'human' | 'bot'

export interface GroupMemberView {
  createdForGroup?: boolean
  ended?: boolean
  /** kind=bot 时：这个成员是哪个自动化。 */
  botId?: string
  memberId: string
  sessionId?: string
  machineId: string
  name: string
  agent: string
  /** 智能体种类：头像取它自己的标识。 */
  vendor: string
  state: GroupMemberState
  offline: boolean
  waitingSince?: string
  deliveryState?: string
  deliveryReason?: string
  pendingReason?: string
  joinedAt: string
  /** 拉人进群时写的角色与要求。 */
  role: string
  /** 群主允许它拉人（每次仍要群主确认）。 */
  canInvite: boolean
  joinState: GroupJoinState
  joinFailCode?: string
  model?: string
  effort?: string
  kind: GroupMemberKind
  /** 外部成员在群里显示的名字。 */
  displayName?: string
}
export interface GroupTopicView {
  topicId: string
  title: string
  state: GroupTopicState
  pauseReason?: GroupPauseReason
  round: number
  maxRounds: number
  budgetUsd: number
  usedUsd: number
  usageMode: GroupUsageMode
  writerMemberId?: string
  minutesLink?: string
  draftActionId?: string
  planDocUrl?: string
  startedAt: string
  endedAt?: string
}
export interface GroupView {
  groupId: string
  name: string
  purpose: string
  maxChars: number
  moderatorMemberId?: string
  members: GroupMemberView[]
  topic?: GroupTopicView
  nextSeq: number
  rev: number
  createdAt: string
  /** 这个网页连接还没看的新发言条数。 */
  unread?: number
  /** 最近一次动静的时间：左栏按它排序。 */
  latestAt: string
  /** 最近一份纪要（话题结束后才有）。 */
  latestMinutes?: GroupLatestMinutesView
}
export interface GroupMinutesView {
  path: string
  version: number
  /** 摘要各行：结论、分歧、待定。 */
  summary: string[]
}
export interface GroupLatestMinutesView extends GroupMinutesView {
  topicId: string
  title: string
}
export interface GroupMessageView {
  seq: number
  topicId: string
  kind: GroupMessageKind
  authorKind: GroupAuthorKind
  authorMemberId?: string
  /** 系统消息的正文是事件码，参数在 meta 里；界面按码取文案。 */
  text: string
  truncated: boolean
  fullLink?: string
  mentions?: string[]
  toAll: boolean
  meta?: Record<string, string>
  at: string
  /** 纪要消息带：纪要文件、版本、摘要。 */
  minutes?: GroupMinutesView
}
export interface GroupFileView {
  path: string
  version: number
  sha256: string
  size: number
  writerKind: string
  writerId?: string
  link: string
  createdAt: string
}
export interface GroupEvent {
  groupId: string
  rev: number
  kind: GroupEventKind
  group?: GroupView
  member?: GroupMemberView
  topic?: GroupTopicView
  message?: GroupMessageView
  file?: GroupFileView
}
// ── 自动化：relay → web 的 bot.event 与 /v1/bots* 返回的视图。字段与 contracts/bot-wire-v1.json 逐一对应（dsrContract.test.ts 比对）。──
export type BotTriggerKind = 'daily' | 'weekly' | 'interval' | 'once' | 'event'
export type BotEventName = 'group_mention' | 'session_waiting' | 'session_ended' | 'review_requested' | 'ci_failed' | 'session_stalled'
export type BotState = 'enabled' | 'paused' | 'paused_limit'
export type BotRunState = 'queued' | 'running' | 'delivering' | 'done' | 'failed' | 'retrying' | 'missed' | 'skipped'
export type BotRunSource = 'schedule' | 'event' | 'try' | 'catch_up'
export type BotEventKind = 'bot.changed' | 'run.changed' | 'bot.deleted'

export interface BotTrigger {
  kind: BotTriggerKind
  /** "08:30"，账号时区；daily / weekly。 */
  time?: string
  /** 1..7 = 周一..周日；weekly。 */
  weekdays?: number[]
  /** interval：60..1440，按整点对齐。 */
  everyMinutes?: number
  /** once："2026-12-20T09:00"，账号时区。 */
  at?: string
  event?: BotEventName
  /** event=group_mention 必填。 */
  groupId?: string
  /** 其余事件可选：只看这一场会话；空 = 任一。 */
  taskId?: string
}
export interface BotDelivery {
  groupId?: string
  decide: boolean
  notify: boolean
}
export interface BotLimits {
  runUsdMicros: number
  monthUsdMicros: number
  runMinutes: number
  monthRuns: number
}
/** 那台电脑上报的这家智能体做自动化时能做到什么；界面能力行、模型下拉、「能用的服务」都据它写。 */
export interface AgentAutomationCap {
  carrier: 'oneshot' | 'acp'
  /** 首期恒为 readOnly：做不到只看不改的家不进清单。 */
  files: 'readOnly'
  tools: boolean
  cost: boolean
  model: boolean
  effort: boolean
  resume: boolean
}
export interface BotRunBrief {
  runId: string
  state: BotRunState
  at: string
}
export interface BotDeliveryReceipt {
  target: 'group' | 'decide' | 'notify'
  ref?: string
  error?: string
}
export interface BotConfirmBrief {
  confirmId: string
  risk: 'write' | 'cost' | 'delete'
  summary: string
  state: 'pending' | 'done' | 'failed' | 'rejected' | 'expired'
}
export interface BotView {
  botId: string
  name: string
  brief: string
  triggers: BotTrigger[]
  machineId: string
  agent: string
  model?: string
  effort?: string
  workdir: string
  offline: 'skip' | 'catch_up'
  services: string[]
  deliver: BotDelivery
  limits: BotLimits
  state: BotState
  pauseKind?: 'month' | 'run'
  resumeAt?: string
  nextAt?: string
  running: boolean
  lastRun?: BotRunBrief
  monthUsdMicros: number
  monthRuns: number
  costReported: boolean
  agentCap?: AgentAutomationCap
  waitingConfirms: number
  machineOnline: boolean
  rev: number
  createdAt: string
  updatedAt: string
}
export interface BotRunView {
  runId: string
  botId: string
  source: BotRunSource
  event?: BotEventName
  sourceRef?: string
  slotAt?: string
  state: BotRunState
  reason?: string
  attempt: number
  maxAttempts: number
  retryAt?: string
  lateMs?: number
  missedCount?: number
  createdAt: string
  startedAt?: string
  finishedAt?: string
  durationMs?: number
  /** 缺省 = 这家不报花费（或这次还没结算）。 */
  costUsdMicros?: number
  summary?: string
  resultRef?: string
  delivered?: BotDeliveryReceipt[]
  unapplied?: string[]
  carrier: 'oneshot' | 'acp'
  sessionId?: string
  blocked?: string[]
  mergedCount?: number
  quiet?: boolean
  followUpSessionId?: string
  confirms?: BotConfirmBrief[]
}
export interface BotEvent {
  kind: BotEventKind
  botId: string
  bot?: BotView
  run?: BotRunView
}

export interface PlanSourceView {
  kind: string
  groupId?: string
  groupName?: string
  topicId?: string
}
export interface PlanSummaryView {
  planId: string
  project: string
  title: string
  version: number
  from: PlanSourceView
  savedAt: string
}
export interface PlanDocView {
  planId: string
  project: string
  title: string
  version: number
  from: PlanSourceView
  savedAt: string
  markdown: string
}

import { config } from './config'
import { accountOptions, mockPersonalFeed } from '@lumenlanai/kite-web/hooks'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t, locale } from '../i18n'
import { parseJsonObject } from '../util/jsonObject'
import type { MessageKey } from '../i18n/messages'
import type { DecisionView, UnappliedDetail } from '../wire/events'

export type ActionProjectState =
  | 'draft'
  | 'running'
  | 'waiting_decision'
  // 等待可用名额：**活跃**状态，不是暂停——
  // 它的意思正是「还想派、只是暂时没名额」。
  | 'waiting_resource'
  | 'paused'
  | 'completed'
  | 'failed'
  | 'cancelled'

export type WorkOrderState =
  | 'queued'
  | 'dispatching'
  | 'running'
  | 'reported'
  | 'accepted'
  | 'changes_requested'
  | 'needs_review'
  | 'blocked'
  | 'failed'
  | 'cancelled'

export interface ActionContextRef {
  projectId: string
  documentId: string
  version: number
}

export interface ActionProject {
  id: string
  title: string
  objective: string
  /**
   * 给人读的那一段（≤200 字）。
   *
   * 三者各司其职：title 是标题位短名、brief 是「这件事要做什么、做完什么样」、
   * objective 是机读任务书。委托方没给 brief 时渲染层从 objective 收敛出前三行——
   * 截得再好也只是凑，所以来源本身也要好读。
   */
  brief?: string
  contextRefs: ActionContextRef[]
  contractRef: ActionContextRef
  /**
   * 领队快照。 其它产品以 direct / route 委托来的行动没有领队，服务端不下发这一项——
   * 读它的地方一律判空，不许假设每场行动都有领队。
   */
  orchestratorProfileSnapshot?: {
    machineId: string
    agent: string
    workspace: string
    methodologyRef: {
      provider: string
      id: string
      version: string
      sha256: string
    }
  }
  limitsSnapshot: {
    maxParallelWorkers: number
    maxAttemptsPerWorkOrder: number
    maxDelegationDepth: number
  }
  orchestratorSessionId?: string
  state: ActionProjectState
  revision: number
  createdAt: string
  updatedAt: string
  // 领队账号额度用尽导致的暂停。两个都在才说明「这次暂停是额度导致的、并且会自动恢复」：
  // quotaPausedAt 是暂停时刻，quotaResumeAt 是预计恢复时刻（用来显示「预计 HH:MM 自动恢复」）。
  // 其它原因的 paused（如领队会话结束）两个字段都不下发，UI 也就不会承诺自动恢复。
  quotaPausedAt?: string
  quotaResumeAt?: string
  // 等待可用名额的痕迹。只在 waiting_resource 上有意义，
  // 离开这个状态就清干净——留着会让界面显示一段早已过去的等待。
  resourceWaitSince?: string
  resourceWaitReason?: string
  resourceWaitDetail?: string
  resourceWaitAttempts?: number
  // 这场行动是谁委托建出来的。
  // displayName 已按当前语言解析好，给人看；appId 给程序用，**不上界面**。
  delegateSource?: { appId?: string; displayName?: string }
  /** 委托方式：direct / route 没有领队与计划，只有工单；managed 照常由领队编排。 */
  delegateMode?: 'direct' | 'route' | 'managed'
  /**
   * 交给用户的结论。
   *
   * 它不是计划摘要（那说的是「这一版改了什么」），也不是某一步的报告，而是这场行动
   * 跑完之后领队交出去的东西本身。空 = 领队没给（老数据、被取消的行动、还没跑完）——
   * 那时终局只显示原来那一行，**不编**。
   */
  finalAnswer?: string
}

export type ActionPlanNodeState =
  | 'pending'
  | 'dispatching'
  | 'running'
  | 'done'
  | 'failed'
  | 'skipped'

export interface ActionPlanTarget {
  machineId: string
  agent: string
}

export interface ActionPlan {
  projectId: string
  revision: number
  objective: string
  origin: string
  originDetail?: string
  createdAt: string
}

export interface ActionPlanNode {
  projectId: string
  planRevision: number
  id: string
  /** 这一步的名字：领队单独起的短名。存量计划由服务端从 objective 首行兜底补出。 */
  title: string
  objective: string
  acceptanceCriteria: string[]
  concurrencySafe: boolean
  /**
   * 这一步要用的模型与思考深度（都可空 = 没要求）。
   *
   * 取值是**目标机上那家 CLI 自己那套**（claude 收 `opus`，codebuddy 收 `glm-5.3`），
   * 云鸢与界面都不认识它们，原样显示即可——不要试图翻译或归一化。
   */
  model?: string
  effort?: string
  /** 这一步需要人在旁边看着（默认 false：行动派出去的活跑在无人值守通道上）。 */
  attended?: boolean
  /**
   * 这一步属于哪一类活（可空 = 领队没标）。
   *
   * 值是**用户自己在机器设置里写过的词**（「长周期完整规划」…），领队只能从那份词表里挑。
   * 所以界面上**原样显示、不翻译、不归一化**。
   */
  taskKind?: string
  recommendedTargets: ActionPlanTarget[]
  fallbackTargets: ActionPlanTarget[]
  dependsOn: string[]
  state: ActionPlanNodeState
  workOrderId?: string
  createdAt: string
  updatedAt: string
}

/**
 * 一次领队调用的记录。
 *
 * 调用上界默认不限，**可见性就是唯一的护栏**：用户要能看到累计问了几次、每次花在哪个节点上。
 * 只报总数的界面，看到「37 次」除了心慌之外什么也做不了。
 */
export interface LeadInvocation {
  projectId: string
  seq: number
  purpose: string
  nodeIds?: string[]
  planRevision?: number
  attempts: number
  durationMs: number
  outcome: string
  reasonCode?: string
  deadline?: string
  finishedAt?: string
  bodyReceived?: boolean
  createdAt: string
}

export interface ActionAttemptReceipt {
  projectId: string
  workOrderId: string
  attempt: number
  kind: string
  actualMachine: string
  actualAgent: string
  startedAt: string
  deadline: string
  finishedAt?: string
  result: 'running' | 'succeeded' | 'failed' | 'timed_out' | 'stopped'
  failureCode?: string
  bodyReceived: boolean
  reportReceived: boolean
  createdAt: string
  updatedAt: string
  /**
   * 这次派发**依据了哪一版计划**，以及那一版里说好的目标。
   *
   * 计划会改版而工单只有一份：不把依据钉在回执上，事后就只剩「实际是谁」，
   * 「照计划派的」与「换了目标」从证据上分不开。计划没写目标（由云鸢在派发时按策略补齐）
   * 时这两项为空，那本身也是一条要能读出来的事实。
   */
  planRevision?: number
  plannedMachine?: string
  plannedAgent?: string
}

/** 执行智能体的一轮过程留存。 */
export interface ActionWorkerTurn {
  projectId: string
  workOrderId: string
  attempt: number
  seq: number
  sessionId?: string
  machineId?: string
  agent?: string
  text: string
  truncated?: boolean
  /** 后面还有内容，没有留存——一次执行的轮数有上界，到顶不静默停记。 */
  overflow?: boolean
  code?: string
  createdAt: string
}

export interface WorkOrder {
  id: string
  projectId: string
  parentId?: string
  dependencyIds: string[]
  objective: string
  scope: string[]
  acceptanceCriteria: string[]
  targetMachine: string
  targetAgent: string
  model?: string
  effort?: string
  attended?: boolean
  /**
   * 要求了但没生效的可选项（如 `model` / `effort`）。
   *
   * 目标机跑完后回报：那台机器上的那一家没有已核实的写法。界面必须**如实说出来**——
   * 静默丢会让用户以为一直按他的要求跑着。
   */
  unappliedOptions?: string[]
  /** 与上面同一批码，另带各自没生效的原因；老电脑不发，缺省就按旧码说。 */
  unappliedDetails?: UnappliedDetail[]
  workspace: string
  /**
   * 这个工作目录**是怎么来的**：
   * `caller` 调用方给死的 / `memory` 账号记着的 / `scan` 现场扫出来的 /
   * `clone` 这一次取过来的 / `pending` 还在确定。
   *
   * 🔴 「调用方给错了路径」与「云鸢挑错了工作副本」后果完全不同，界面上要分得出来。
   * 缺省（本版之前的工单）按 `caller` 处理。
   */
  workspaceSource?: string
  resourcePlan?: {
    taskKind?: string
    readOnly?: boolean
    gitRef?: string
    exclusiveResources?: string[]
    canonicalWorkspace?: string
    repoFingerprint?: string
  }
  mode: string
  /** 这张工单属于哪个计划节点。空 = 不属于任何计划（委托任务与历史数据）。 */
  planNodeId?: string
  sessionId?: string
  attempt: number
  state: WorkOrderState
  resultSchema: string
  revision: number
  createdAt: string
  updatedAt: string
}

export interface WorkReport {
  projectId: string
  workOrderId: string
  attempt: number
  sessionId?: string
  schema: string
  completionState: 'done' | 'partial' | 'blocked'
  summary: string
  result?: unknown
  changes: Array<{ repo: string; ref: string; summary: string }>
  evidenceRefs: string[]
  decisionRequests: string[]
  followUps: string[]
  /**
   * 截断前正文有多少字；0 / 缺省 = 没截断。
   *
   * 「报告被截了」是一个事实，不是一段可以塞进正文的话。上一版 relay 把一句中文说明
   * 拼在 summary 末尾——那句话是写给领队的（措辞也是对机器说的），却原样出现在用户的
   * 时间线里，英文界面的人只会看到一段看不懂的字。现在正文就是正文，这句话由界面
   * 按当前语言自己组。
   */
  summaryTotalRunes?: number
  /** 截断前的全文，只在真的截过时才有；界面用它做「展开全文」。 */
  summaryFull?: string
  revision: number
  createdAt: string
  updatedAt: string
}

export interface DecisionInboxEvent {
  seq: number
  id: string
  projectId: string
  workOrderId?: string
  attempt?: number
  type: string
  payload: {
    reportRevision?: number
    completionState?: string
    summary?: string
    decisionRequests?: string[]
    question?: string
    options?: string[]
    // 云鸢自己发问时给码，界面按码查文案；领队/执行体自己写的问话仍走上面的原文。
    questionCode?: string
    questionParams?: Record<string, string>
    optionCodes?: string[]
    /**
     * 这个问题该用什么控件来答（空 = 就用上面那几个选项）。
     * `workspace`：领队定不了这一步在哪儿做——界面弹目录选择器，先机器后仓库，**不许手填**。
     */
    answerKind?: string
    reason?: string
    /** 用户中途说的那句话原文（只对 user_message 有意义）。 */
    text?: string
    /**
     * 用户对这条提问的答复原文。
     *
     * 它同时是「已结清」的两种情形的判据：有答复 = 真的有人答过；
     * 空答复而已结清 = 这条问题随它那一步一起失去了意义，没有人答过它。
     */
    answer?: string
    /**
     * 这个问的**前提已经不成立了**，云鸢自己把它作废掉了。
     *
     * 与 answer 区分开是必要的：两者都会让 ackedAt 落下去、都让待回复计数归零，
     * 但一个是「有人答过」，另一个是「不必再答」。说成前者等于替用户认领了一次他没做过的回答。
     */
    superseded?: boolean
    /** 执行体自己声明的等待截止时刻（服务端时钟）。作废缘由沿用上面的 reason：worker_gave_up = 它没等到答复，自己按保守做法继续了。 */
    expiresAt?: string
  }
  ackedAt?: string
  createdAt: string
}

export interface ActionResourceTarget {
  machineId: string
  agent: string
  vendor: string
  accountId?: string
  accountLabel?: string
  accountDiscoveryStatus?: 'detected' | 'not_logged_in' | 'unsupported' | 'unavailable'
  accountLimit?: number
  online: boolean
  installed: boolean
  running: number
  // 这台机器上这个智能体**不占执行名额**的在跑会话数（用户自己开的终端、领队自己的会话）。
  // 它们照常占用账号并发，但不参与名额仲裁，界面必须与 running 分开展示——否则用户会把
  // 「我自己开着一个终端」误读成「名额被任务占满了」。relay 回滚到上一版时不带这个字段，
  // 所以这里按可选读，缺失当 0。
  otherRunning?: number
  reserved: number
  available: number
  effectiveLimit: number
  quotaStatus: 'fresh' | 'stale' | 'unsupported' | 'unavailable'
  quotaFetchedAt?: string
  quotaBuckets?: Array<{
    id?: string
    name?: string
    windows: Array<{
      source?: string
      windowDurationMins?: number
      usedPercent: number
      resetsAt?: number
      unlimited?: boolean
    }>
  }>
  quotaScopeConfidence: string
  priority: number
  suitedFor?: string[]
  avoidFor?: string[]
  routingNotes?: string
  reason?: string
  capacities: Partial<Record<ActionCapacityScope, ActionCapacity>>
  blocker?: ActionCapacityBlocker
}

export type ActionCapacityScope = 'owner' | 'project' | 'machine' | 'agent' | 'account'

export interface ActionCapacity {
  used: number
  reserved: number
  limit: number
  remaining: number
  unlimited?: boolean
}

export interface ActionCapacityBlocker {
  scope: ActionCapacityScope
  code: string
  used: number
  reserved: number
  limit: number
  remaining: number
}

export interface ActionResourceSnapshot {
  projectId: string
  profileRevision: number
  accountConcurrent: number
  /** 账号并发不限（此时 accountConcurrent 为 0）；有限档没有这个字段。 */
  accountUnlimited?: boolean
  projectConcurrent: number
  accountRunning: number
  accountReserved: number
  // 该账号名下不占执行名额的在跑会话总数。accountRunning 是计费口径（统计全部在跑会话），
  // 两者并列才能把「同时在跑的会话用了多少」和「执行名额用了多少」分开讲清楚。
  otherRunning?: number
  projectRunning: number
  projectReserved: number
  capturedAt: string
  targets: ActionResourceTarget[]
  exclusiveResources: Array<{
    key: string
    projectId: string
    workOrderId: string
    attempt: number
    leaseUntil: string
  }>
  routingRules?: Array<{
    id: string
    taskKinds: string[]
    preferredTargets: Array<{ machineId: string; agent: string }>
    fallback: 'next' | 'queue' | 'ask'
  }>
}

export interface ActionProjectDetail {
  project: ActionProject
  workOrders: WorkOrder[]
  workReports: WorkReport[]
  attemptReceipts?: ActionAttemptReceipt[]
  queuePositions: Record<string, number>
  /**
   * 在跑的那几张工单**最近一次有动静**是什么时候（工单 id → RFC3339）。
   *
   * 🔴 一个只会变大的计时器，跟正在努力干活长得一模一样。用户 2026-08-25 的原话：
   * 「状态依然没有任何变化，看起来还以为进行的很顺利呢」。跑完的工单不在这里——
   * 判活只对在跑的有意义。拿不到就没有这一项，界面什么都不说，不编一个时间出来。
   */
  lastTurnAt?: Record<string, string>
  /** 没有计划的行动（委托任务、本版之前的历史行动）这几个字段就是空——不是错。 */
  plan?: ActionPlan
  planNodes?: ActionPlanNode[]
  planProgress?: { done: number; total: number }
  leadInvocations?: LeadInvocation[]
  /** afterSeq 之后的安全增量事件；nextSeq 原样带回下一次查询。 */
  events?: DecisionInboxEvent[]
  nextSeq?: number
  /** 用户新建这场行动时贴的图：只有清单，字节按需拉。 */
  images?: ActionImage[]
}

export interface ActionProjectCreateInput {
  title: string
  objective: string
  /** 这次行动的工作目录（绝对路径）。省略 = 沿用默认领队的工作区。 */
  workspace?: string
}

export interface ActionProjectStartResult {
  project: ActionProject
  sessionId: string
}

export interface ActionIntakeInput {
  message: string
  idempotencyKey: string
  /** 随这句话贴的截图：只带引用，字节已先上到 relay 暂存。 */
  images?: { dataRef: string; name?: string }[]
}

/** 跟着一场行动走的图。字节按需走 /action/projects/:id/images/:imageId。 */
export interface ActionImage {
  id: string
  name?: string
  mime: string
  size: number
  createdAt: string
}

/**
 * 一次受理的回执。
 *
 * 🔴 它只回答一件事：**这件事已经存在了，它在这里**。上一版这里有三种去处——就地回一句、
 * 跳去一个会话、建一场行动——于是同一件事的不同规模在界面上分裂成三种形态，而按下发送到
 * 判断返回之间最长 45 秒界面上什么都没有、刷新即丢。现在只剩一条：拿 projectId 把左栏
 * 那一行就地定型，规模差异由领队的第一版安排去讲。
 */
export interface ActionIntakeResult {
  projectId?: string
  title?: string
}

/** 「换个方式办」：改这场行动怎么执行（[判据 C4]）。 */
export interface ActionArrangementInput {
  revision: number
  machineId?: string
  agent?: string
  workspace?: string
  replan?: boolean
}

export interface ActionArrangementResult {
  project: ActionProject
  /** 领队正在重新拆——那是一次真实的远程往返，在后台进行。 */
  replanning: boolean
  /** 这次改判发生在已经派出活之后，于是这场行动按暂停语义停下了。 */
  paused: boolean
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

// 行动启动/调度的稳定拒绝码只在行动中心解释，避免 scope_denied 等跨业务码污染全局错误文案。
const ACTION_ERROR_KEYS: Record<string, MessageKey> = {
  action_no_lead: 'actionCenter.say.noLeadError',
  orchestrator_unavailable: 'actionCenter.startError.orchestratorUnavailable',
  methodology_hash_mismatch: 'actionCenter.startError.methodologyInvalid',
  methodology_unknown: 'actionCenter.startError.methodologyInvalid',
  methodology_invalid: 'actionCenter.startError.methodologyInvalid',
  workspace_invalid: 'actionCenter.startError.workspaceInvalid',
  session_start_rate_limited: 'actionCenter.startError.rateLimited',
  workspace_changed: 'actionCenter.startError.workspaceChanged',
  invalid_project: 'actionCenter.startError.invalidProject',
  invalid: 'actionCenter.startError.invalidProject',
  invalid_state: 'actionCenter.startError.projectChanged',
  conflict: 'actionCenter.startError.projectChanged',
  scope_denied: 'actionCenter.startError.scopeDenied',
  workspace_jail_required: 'actionCenter.startError.workspaceJailRequired',
  // 工作目录解析：relay 只回码，这里把每一种说成人话。
  // 五种失败的下一步动作完全不同——「先告诉云鸢这是哪个项目」和「那台机器现在问不到」
  // 混成一句「派不出去」，用户就无从下手。
  workspace_unresolved: 'actionCenter.startError.workspaceUnresolved',
  workspace_unidentified: 'actionCenter.startError.workspaceUnidentified',
  workspace_remote_unknown: 'actionCenter.startError.workspaceRemoteUnknown',
  workspace_clone_failed: 'actionCenter.startError.workspaceCloneFailed',
  workspace_clone_unsupported: 'actionCenter.startError.workspaceCloneUnsupported',
  workspace_machine_unreachable: 'actionCenter.startError.workspaceMachineUnreachable',
  // 设备用途：环境机 / 生产机不开新会话、不接派活（relay 只回码）。
  machine_kind_not_dispatchable: 'actionCenter.startError.machineKind',
  dispatch_machine_kind_not_dispatchable: 'actionCenter.startError.machineKind',
  machine_kind_unavailable: 'actionCenter.startError.machineKindUnavailable',
  auth_unavailable: 'actionCenter.startError.authUnavailable',
  concurrent_limit: 'actionCenter.startError.concurrentLimit',
  target_denied: 'actionCenter.startError.targetDenied',
  dispatch_machine_denied: 'actionCenter.startError.targetDenied',
  dispatch_agent_denied: 'actionCenter.startError.targetDenied',
  dispatch_machine_offline: 'actionCenter.startError.orchestratorUnavailable',
  dispatch_agent_unavailable: 'actionCenter.startError.orchestratorUnavailable',
  // 「没装」和「装了但交不回结果」要分开说：用户要做的事完全不同（前者去装，后者去改派）。
  dispatch_no_report_channel: 'actionCenter.startError.noReportChannel',
  dispatch_read_only_unsupported: 'actionCenter.startError.readOnlyUnsupported',
  agent_cannot_take_work_order: 'actionCenter.startError.noReportChannel',
  dispatch_outside_schedule: 'actionCenter.startError.outsideSchedule',
  dispatch_quota_threshold: 'actionCenter.startError.quotaThreshold',
  dispatch_quota_stale: 'actionCenter.startError.quotaUnavailable',
  dispatch_quota_unavailable: 'actionCenter.startError.quotaUnavailable',
  dispatch_decision_required: 'actionCenter.startError.decisionRequired',
  dispatch_concurrency_limit: 'actionCenter.startError.concurrentLimit',
  dispatch_project_concurrency_limit: 'actionCenter.startError.projectConcurrentLimit',
  dispatch_machine_concurrency_limit: 'actionCenter.startError.machineConcurrentLimit',
  dispatch_agent_concurrency_limit: 'actionCenter.startError.agentConcurrentLimit',
  dispatch_account_concurrency_limit: 'actionCenter.startError.accountConcurrentLimit',
  dispatch_start_cooldown: 'actionCenter.startError.startCooldown',
  resource_busy: 'actionCenter.startError.resourceBusy',
  admission_unavailable: 'actionCenter.startError.admissionUnavailable',
  relay_busy: 'actionCenter.startError.relayBusy',
  machine_upgrading: 'actionCenter.startError.machineUpgrading',
  route_unavailable: 'actionCenter.startError.routeUnavailable',
  // 同一句话正在被受理 / 上一次没能受理完。受理变快之后这两条更容易撞上，
  // 而它们不是「操作失败」，是「再发一次就好」——不给映射就会渲染成一句英文原文。
  intake_in_progress: 'actionCenter.intakeInProgress',
  idempotency_conflict: 'actionCenter.intakeConflict',
  action_failed: 'actionCenter.intakeRetry',
  // 答复投不到领队会话（它已经结束 / 那台机器离线）。relay 此时一个字都不改：待决策留在
  // 收件箱里、项目也不假装在跑，所以这里要如实说清没送到，而不是一句「操作失败」。
  lead_unreachable: 'actionCenter.decisionNotDelivered',
  // 说话的稳定拒绝码。它们不是「失败」，是规则：结束了的行动没有人会再读这句话。
  //
  // 在跑时的那条拒绝码已随「照收、排队」退役。
  action_finished: 'actionCenter.say.finishedError',
  invalid_message: 'actionCenter.say.invalidError',
  // 想撤回的那句已经交给领队了——它已经在读了，说「撤回成功」就是骗人。
  message_already_delivered: 'actionCenter.say.alreadyDeliveredError',
}

/**
 * 从服务端的错误原文里取出那个稳定码（取不出时给空串）。
 *
 * 界面偶尔要按**码**分支，而不只是把它翻成一句话：比如受理被判死之后必须换一把幂等键
 * （见 ActionCenterView 的 submitCompose）。文案与判断因此共用同一处解析。
 */
function actionCenterErrorCode(raw: string): string {
  const value = raw.trim()
  const parsed = parseJsonObject(value)
  if (!parsed) return value
  return typeof parsed.error === 'string' ? parsed.error.trim() : ''
}

export function humanizeActionCenterError(raw: string, fallback: string): string {
  const value = raw.trim()
  const code = actionCenterErrorCode(value)
  if (parseJsonObject(value) && !code) return fallback
  const key = ACTION_ERROR_KEYS[code] ?? accountOptions().actionStartErrors?.[code]
  if (key) return t(key)
  // 🔴 不是稳定码就别把它当文案。生产回滚只回 relay、不回 web 时，新版网页打一个上一版
  // 还没有的接口，拿回来的是 gin 的 `404 page notready` 这类英文原文——把它渲染出来，
  // 用户读到的是一句不知所云的英文，还以为是自己做错了什么。
  if (!/^[a-z][a-z0-9_]*$/.test(code)) return fallback
  return humanizeError(raw, fallback)
}

/**
 * 行动中心的请求错误：给人看的那句话在 message 里，给代码判断的稳定码在 code 上。
 *
 * 🔴 两者必须分开带。message 已经被翻成用户语言，拿它去比对稳定码在换一种语言之后就不成立了。
 */
export interface ActionCenterRequestError extends Error {
  code?: string
}

/** 取一次请求失败的稳定码；不是行动中心的错误时给空串。 */
export function errorCodeOf(e: unknown): string {
  return e instanceof Error ? ((e as ActionCenterRequestError).code ?? '') : ''
}

async function requestJSON<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = {
    ...(await authHeaders()),
    ...(init.body ? { 'Content-Type': 'application/json' } : {}),
    ...(init.headers ?? {}),
  }
  const resp = await fetch(`${config.apiBase}${path}`, { ...init, headers })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    const error: ActionCenterRequestError = new Error(
      humanizeActionCenterError(text, t('actionCenter.requestFailed')),
    )
    error.code = actionCenterErrorCode(text)
    throw error
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json()) as T
}

const mockProject: ActionProject = {
  id: 'ap_demo',
// i18n-allow-block: mock 样本，只在 dev 的 mock 分支存在，生产构建会摇掉
  title: locale.value === 'en' ? 'Cross-repo release prep' : '跨仓发布准备',
  objective: locale.value === 'en' ? 'Finish the changes, collect evidence and review before release' : '完成变更、证据收集与发布前审查',
  contextRefs: [],
  contractRef: { projectId: 'demo', documentId: 'contract', version: 1 },
  orchestratorProfileSnapshot: {
    machineId: 'PC-A',
    agent: 'codex',
    workspace: '/workspace/kite',
    methodologyRef: { provider: 'builtin', id: 'lumenlan-dev-v1', version: '1', sha256: 'demo' },
  },
  limitsSnapshot: { maxParallelWorkers: 4, maxAttemptsPerWorkOrder: 2, maxDelegationDepth: 1 },
  orchestratorSessionId: 's_lead_demo',
  state: 'running',
  revision: 3,
  createdAt: new Date().toISOString(),
  updatedAt: new Date().toISOString(),
}
// 示例里的四张委托任务卡：三种「云鸢自己在目标机上挑的目录」各一张，
// 外加一张调用方给死路径的作对照——那一张**不该**出现来历说明。
// i18n-allow-block: mock 样本，只在 dev 的 mock 分支存在，生产构建会摇掉
function mockDelegateOrder(
  id: string, objective: string, workspace: string, workspaceSource: string,
): WorkOrder {
  const now = new Date().toISOString()
  return {
    id, projectId: 'ap_demo', dependencyIds: [], objective,
    scope: [], acceptanceCriteria: [],
    targetMachine: 'PC-A', targetAgent: 'codex',
    workspace, workspaceSource,
    resourcePlan: {}, mode: 'unattended', attempt: 1, state: 'running',
    resultSchema: 'kite.work-report.v1', revision: 3,
    createdAt: now, updatedAt: now,
  } as WorkOrder
}

let mockWorkOrders: WorkOrder[] = [
  mockDelegateOrder('wo_ws_memory', locale.value === 'en' ? 'Continue in the folder from memory' : '按记忆里的目录继续做', '/home/you/Projects/kite', 'memory'),
  mockDelegateOrder('wo_ws_scan', locale.value === 'en' ? 'A folder found on the target machine' : '在目标机上现找的目录', '/d/works/kite', 'scan'),
  mockDelegateOrder('wo_ws_clone', locale.value === 'en' ? 'The one fetched from that machine this time' : '这一次取到那台机器上的', '/home/you/kite-projects/kite', 'clone'),
  mockDelegateOrder('wo_ws_caller', locale.value === 'en' ? 'A path hard-coded by the caller' : '调用方自己给死了路径', '/workspace/kite', 'caller'),
]
let mockWorkReports: WorkReport[] = []
let mockInboxEvents: DecisionInboxEvent[] = []
// 验收现场一律经 sessionStorage 中转，不只留在模块变量里：
// dev 下的模块热替换会让「喂数据的那份模块」和「界面用的那份」不是同一个实例，
// 只写模块变量的话表现成「明明设了却没生效」，而且时有时无最难查。
function saveValidationState<T>(key: string, value: T) {
  if (typeof sessionStorage === 'undefined') return
  sessionStorage.setItem(`kite.validation.${key}`, JSON.stringify(value))
}

function loadValidationState<T>(key: string, fallback: T): T {
  if (typeof sessionStorage === 'undefined') return fallback
  const raw = sessionStorage.getItem(`kite.validation.${key}`)
  if (!raw) return fallback
  try {
    return JSON.parse(raw) as T
  } catch {
    return fallback
  }
}

// ── ?criticalmock —— 把那张授权卡支到眼前（仅 mock 模式）───────────
//
// 「交付前把改动支给用户当场看」需要一个**光凭地址就能打开**的入口：视觉门靠
// sessionStorage 喂数据，那条路用户点不到。所以这里照 `?winmock` 的先例开一个查询参数：
//
//   /actions?mock=1&project=ap_demo&criticalmock=1      声明了「合并、发布」的那一屏
//   /actions?mock=1&project=ap_demo&criticalmock=plain  同一步没有声明时的那一屏（今天的样子）
//
// 🔴 **在模块顶层取值**（与 winmock 同款纪律）：写成函数里现读 location.search 的话，
// 路由进入 /actions 之后 query 会被整个清掉，支出去的链接打开就是普通 mock
// （实撞过一次，视觉门因为绕开了真实那条路而看不见）。
const initialCriticalMock =
  typeof location === 'undefined' ? '' : (new URLSearchParams(location.search).get('criticalmock') ?? '')

function seedCriticalApprovalDemo(variant: string) {
  const declared = variant !== 'plain'
  const params: Record<string, string> = {
    nodeId: 'n_release',
    scopes: 'release',
    step: '对齐发布分支',
    machine: 'PC-A',
    workspace: '/home/you/Projects/robin',
  }
  if (declared) params.actions = 'merge,release'
  saveValidationState('actionProjectPatch', {
    id: 'ap_demo',
    title: '跨仓发布准备',
    state: 'waiting_decision',
    resourceWaitReason: 'needs_human',
    resourceWaitSince: new Date(Date.now() - 10 * 60 * 1000).toISOString(),
  })
  mockInboxEvents = [{
    id: 'inb_approve_demo',
    seq: 1,
    projectId: 'ap_demo',
    type: 'decision_requested',
    payload: {
      questionCode: 'action.approve.critical',
      questionParams: params,
      optionCodes: ['action.approve.grant', 'action.approve.deny'],
    },
    createdAt: new Date(Date.now() - 5 * 60 * 1000).toISOString(),
  } as DecisionInboxEvent]
  saveValidationState('actionInbox', mockInboxEvents)
}

if (config.mock && initialCriticalMock) seedCriticalApprovalDemo(initialCriticalMock)

// 每次读都现拼一份新的：就地改那个模块级对象会绕过响应式代理，
// 改了也不重渲，验收时表现成「明明设了却没显示」。
function currentMockProject(): ActionProject {
  return { ...mockProject, ...loadValidationState<Partial<ActionProject>>('actionProjectPatch', {}) }
}

function currentMockWorkReports(): WorkReport[] {
  return loadValidationState<WorkReport[]>('actionWorkReports', mockWorkReports)
}

// 排队中的那几句话与「在跑的那次调用」都是本轮视觉门要拍的东西，
// 走与上面同一条 sessionStorage 通道喂进来。
function currentMockInbox(): DecisionInboxEvent[] {
  if (!mockPersonalFeed()) return []
  return loadValidationState<DecisionInboxEvent[]>('actionInbox', mockInboxEvents)
}

function saveMockInbox(events: DecisionInboxEvent[]) {
  mockInboxEvents = events
  saveValidationState('actionInbox', events)
}

function nextMockInboxSeq(): number {
  return currentMockInbox().reduce((max, event) => Math.max(max, event.seq), 0) + 1
}

function appendMockInboxEvent(event: DecisionInboxEvent) {
  saveMockInbox([...currentMockInbox(), event])
}

function removeMockInboxEvent(seq: number) {
  saveMockInbox(currentMockInbox().filter((event) => event.seq !== seq))
}

function mockInterruptOutcome(): ActionInterruptOutcome {
  return loadValidationState<ActionInterruptOutcome>('actionInterruptOutcome', 'aborted')
}

function currentMockWorkOrders(): WorkOrder[] {
  if (typeof sessionStorage === 'undefined') return mockWorkOrders
  const raw = sessionStorage.getItem('kite.validation.actionWorkOrders')
  if (!raw) return mockWorkOrders
  try {
    const parsed = JSON.parse(raw)
    return Array.isArray(parsed) ? parsed as WorkOrder[] : mockWorkOrders
  } catch {
    return mockWorkOrders
  }
}

function saveMockWorkOrders(orders: WorkOrder[]) {
  mockWorkOrders = orders
  if (typeof sessionStorage !== 'undefined') {
    sessionStorage.setItem('kite.validation.actionWorkOrders', JSON.stringify(orders))
  }
}

// 视觉验收要看的是**长列表**：一条示例行动验不出左栏两组、状态点三态与等你回复置顶，
// 也验不出 40 行滚起来会不会溢出。这一份只在 mock 下存在，编译期就被 PROD 分支挡在外面。
const mockFleetTitlesEn = [
  'Cross-repo release prep', 'Archive cleanup', 'Fix failing unit tests', 'Relay port investigation', 'Upgrade dependencies to the latest minor',
  'Fill in migration test cases', 'Tidy the release notes', 'Fix the install command', 'Clear unused build caches', 'Merge duplicate error codes',
  'Unify time formats', 'Add empty states to long lists', 'Input box position on narrow screens', 'Rerun the acceptance script', 'Check the production digest',
  'Merge the audit trail into one', 'Fill in missing zh/en copy', 'Tidy fleet labels', 'Delete merged branches', 'Rebuild test data',
]
const mockFleetTitlesZh = [
  '跨仓发布准备', '归档清理', '修复失败单测', 'relay 端口排查', '升级依赖到最新小版本',
  '补齐迁移用例', '整理发布说明', '把安装命令改对', '清理无用的构建缓存', '收敛重复的错误码',
  '统一时间格式', '给长列表补空态', '窄屏下的输入框位置', '重跑一遍验收脚本', '核对生产 digest',
  '把审计流水合成一份', '补上缺失的中英文案', '整理机群标签', '删掉已合并的分支', '重建测试数据',
]
const mockFleetStates: ActionProject['state'][] = [
  'running', 'waiting_decision', 'waiting_resource', 'paused',
  'completed', 'failed', 'cancelled', 'running',
]

function mockFleetProjects(): ActionProject[] {
  const base = Date.parse('2026-08-19T09:00:00Z')
  const out: ActionProject[] = []
  const en = locale.value === 'en'
  const mockFleetTitles = en ? mockFleetTitlesEn : mockFleetTitlesZh
  for (let index = 0; index < 39; index += 1) {
    const state = mockFleetStates[index % mockFleetStates.length]
    const at = new Date(base - index * 7 * 60_000).toISOString()
    out.push({
      ...mockProject,
      id: `ap_demo_${index + 1}`,
      title: `${mockFleetTitles[index % mockFleetTitles.length]} ${Math.floor(index / mockFleetTitles.length) + 1}`,
      objective: en ? `${mockFleetTitles[index % mockFleetTitles.length]}: finish the change and report the verification` : `${mockFleetTitles[index % mockFleetTitles.length]}：完成变更并给出验证结果`,
      state,
      revision: 2,
      createdAt: at,
      updatedAt: at,
    })
  }
  return out
}

// 其它产品直接委托来的行动：没有领队、没有计划，只有一张工单。
// i18n-allow-block: mock 样本，只在 dev 的 mock 分支存在，生产构建会摇掉
function mockDelegatedProject(): ActionProject {
  const at = new Date(Date.now() - 18 * 60_000).toISOString()
  const { orchestratorProfileSnapshot: _lead, orchestratorSessionId: _session, ...rest } = mockProject
  return {
    ...rest,
    id: 'ap_delegated',
    title: locale.value === 'en' ? 'Check the login page for covered buttons on narrow screens' : '检查登录页在窄屏下的按钮遮挡',
    objective: locale.value === 'en'
      ? 'Check whether the keyboard covers the “Next” button on the login page at 375px wide, and give screenshots and a fix suggestion'
      : '检查登录页在 375 宽度下「下一步」按钮是否被键盘遮挡，给出截图与修复建议',
    state: 'running',
    delegateMode: 'direct',
    delegateSource: { appId: 'robin', displayName: locale.value === 'en' ? 'Planner app' : '项目管理应用' },
    createdAt: at,
    updatedAt: at,
  }
}
// i18n-allow-block-end

function mockProjectList(): ActionProject[] {
  // 内网团队版的 mock 不喂个人版的行动，列表里只有会话本身。
  if (!mockPersonalFeed()) return []
  return [mockDelegatedProject(), currentMockProject(), ...mockFleetProjects()]
}

/**
 * 行动列表，外加「哪几场还在安排」。
 *
 * 🔴 `arranging` 不是第二种状态，是同一条事实的读法：这场行动还没走到终态、领队的第一版
 * 安排也还没落下来。它由服务端一次算出，所以**刷新之后还在**——按下发送就走开、回来再看，
 * 那一行仍然写着「正在安排」，而不是变成一句语焉不详的「进行中」。
 */
// i18n-allow-block-end
export interface ActionProjectList {
  total?: number
  projects: ActionProject[]
  arranging: string[]
  /** 接着往后取更早行动的游标；缺省 / 空 = 到底了。 */
  nextCursor?: string
}

// ── ?listfail —— 行动列表读不出来时的样子（仅 mock 模式）─────────────
//
//   /actions?mock=1&listfail=1      每次读列表都失败（服务端回 503 action_runtime_unavailable）
//   /actions?mock=1&listfail=once   第一次失败、点「重试」后读出来
//   /actions?mock=1&listfail=stale  第一次读出来，之后（刷新键 / 轮询）都失败
//
// 与 criticalmock 同款纪律：在模块顶层取值，进路由后 query 被清掉也不影响。
const initialListFailMock =
  typeof location === 'undefined' ? '' : (new URLSearchParams(location.search).get('listfail') ?? '')
let mockListReads = 0

function mockListShouldFail(): boolean {
  mockListReads += 1
  if (initialListFailMock === '1') return true
  if (initialListFailMock === 'once') return mockListReads === 1
  if (initialListFailMock === 'stale') return mockListReads > 1
  return false
}

// 与 requestJSON 遇到 503 时抛出的是同一个形状。
function mockListUnavailable(): ActionCenterRequestError {
  const raw = '{"error":"action_runtime_unavailable"}'
  const error: ActionCenterRequestError = new Error(humanizeActionCenterError(raw, t('actionCenter.requestFailed')))
  error.code = actionCenterErrorCode(raw)
  return error
}

/** 行动列表一页的条数：首屏只取这一页，更早的在左栏历史分组滚到底时再取。 */
const ACTION_PROJECT_PAGE_SIZE = 50

/** 取一页行动列表（cursor 缺省 = 第一页）；nextCursor 为空 = 到底了。 */
export async function listActionProjects(cursor = ''): Promise<ActionProjectList> {
  if (config.mock) {
    if (mockListShouldFail()) {
      await new Promise((resolve) => setTimeout(resolve, 400))
      throw mockListUnavailable()
    }
    return {
      projects: mockProjectList(),
      arranging: loadValidationState<string[]>('actionArranging', []),
    }
  }
  const q = new URLSearchParams({ limit: String(ACTION_PROJECT_PAGE_SIZE) })
  if (cursor) q.set('cursor', cursor)
  const data = await requestJSON<{
    projects?: ActionProject[]; arranging?: string[]; total?: number; nextCursor?: string
  }>(`/action/projects?${q.toString()}`)
  const projects = data.projects ?? []
  return { projects, arranging: data.arranging ?? [], total: data.total ?? projects.length, nextCursor: data.nextCursor ?? '' }
}

/**
 * 取一张行动贴图，返回可直接喂给 `<img src>` 的临时 URL。
 *
 * 🔴 为什么不能直接把接口地址塞进 `src`：取图要带 Authorization，而 `<img>` 带不了 header。
 * 把 token 放进 URL 是这条链早就否掉的做法（token 不落 URL）——所以这里 fetch 到字节再换成
 * object URL。调用方**用完必须 revokeObjectURL**，否则切几场行动就把内存攒满了。
 */
export async function fetchActionImageURL(projectId: string, imageId: string): Promise<string> {
  if (config.mock) {
    // mock 下没有真字节：给一张一眼能认出「这里是图」的占位图，验收现场照样看得见形态。
    return 'data:image/svg+xml;utf8,' + encodeURIComponent(
      '<svg xmlns="http://www.w3.org/2000/svg" width="96" height="68">' +
      '<rect width="96" height="68" fill="#3a4a5a"/>' +
      '<text x="48" y="38" font-size="11" fill="#cfd8e3" text-anchor="middle">screenshot</text></svg>',
    )
  }
  const headers = await authHeaders()
  const resp = await fetch(
    `${config.apiBase}/action/projects/${encodeURIComponent(projectId)}/images/${encodeURIComponent(imageId)}`,
    { headers },
  )
  if (!resp.ok) throw new Error(humanizeError(await resp.text().catch(() => ''), 'image_unavailable'))
  return URL.createObjectURL(await resp.blob())
}

/**
 * 「换个方式办」（[判据 C4]）：改这场行动**怎么执行**——换机器与智能体、换工作目录、
 * 让领队重新拆一次。改判在执行开始之前是无损的；已经派出去的活按既有暂停语义处理。
 */
export async function rearrangeAction(
  projectId: string,
  input: ActionArrangementInput,
): Promise<ActionArrangementResult> {
  if (config.mock) {
    const snapshot = mockProject.orchestratorProfileSnapshot!
    if (input.machineId) snapshot.machineId = input.machineId
    if (input.agent) snapshot.agent = input.agent
    if (input.workspace) snapshot.workspace = input.workspace
    mockProject.revision += 1
    return { project: { ...mockProject }, replanning: Boolean(input.replan), paused: false }
  }
  return requestJSON<ActionArrangementResult>(
    `/action/projects/${encodeURIComponent(projectId)}/arrangement`,
    { method: 'POST', body: JSON.stringify(input) },
  )
}

export async function startActionProject(
  project: ActionProject,
): Promise<ActionProjectStartResult> {
  if (config.mock) {
    mockProject.state = 'running'
    mockProject.revision += 1
    mockProject.orchestratorSessionId ||= 's_lead_demo'
    return { project: { ...mockProject }, sessionId: mockProject.orchestratorSessionId }
  }
  return requestJSON<ActionProjectStartResult>(
    `/action/projects/${encodeURIComponent(project.id)}/start`,
    { method: 'POST', body: JSON.stringify({ revision: project.revision }) },
  )
}

export async function deleteActionProject(project: ActionProject): Promise<void> {
  if (config.mock) return
  await requestJSON<void>(`/action/projects/${encodeURIComponent(project.id)}`, {
    method: 'DELETE',
    body: JSON.stringify({ revision: project.revision }),
  })
}

export async function getActionProject(id: string): Promise<ActionProjectDetail> {
  if (config.mock) {
    const nodes = loadValidationState<ActionPlanNode[]>('actionPlanNodes', [])
    const invocations = loadValidationState<LeadInvocation[]>('actionLeadInvocations', [])
    // 点开长列表里的任意一行都要打开**那一行**，否则验收时每一行看起来都一样。
    const picked = mockProjectList().find((item) => item.id === id) ?? currentMockProject()
    if (picked.delegateMode === 'direct') {
      return {
        project: picked,
        workOrders: [{ ...mockDelegateOrder('wo_delegated', picked.objective, '/workspace/web-app', ''), projectId: picked.id }],
        workReports: [],
        queuePositions: {},
      } as ActionProjectDetail
    }
    return {
      project: picked,
      workOrders: currentMockWorkOrders(),
      workReports: currentMockWorkReports(),
      queuePositions: {},
      // 活性信号的验收入口：视觉门要能摆出「在跑但很久没动静」那一幕。
      lastTurnAt: loadValidationState<Record<string, string>>('actionLastTurnAt', {}),
      // 🔴 尝试回执的验收入口：视觉门要能摆出「同一张工单返工到第二次」那一幕。
      //
      // 缺这一维，门就验不了「计时按这一次尝试算」——而缺一维的门看不见那一维的问题。
      attemptReceipts: loadValidationState<ActionAttemptReceipt[]>('actionAttemptReceipts', []),
      planNodes: nodes.length ? nodes : undefined,
      planProgress: nodes.length
        ? { done: nodes.filter((node) => node.state === 'done').length, total: nodes.length }
        : undefined,
      leadInvocations: invocations.length ? invocations : undefined,
    }
  }
  return requestJSON<ActionProjectDetail>(`/action/projects/${encodeURIComponent(id)}`)
}

export async function getActionResources(id: string): Promise<ActionResourceSnapshot> {
  if (config.mock) {
    const snapshot: ActionResourceSnapshot = {
      projectId: id,
      profileRevision: 1,
      accountConcurrent: 4,
      projectConcurrent: 4,
      accountRunning: 3,
      accountReserved: 0,
      otherRunning: 2,
      projectRunning: 1,
      projectReserved: 0,
      capturedAt: new Date().toISOString(),
      targets: [{
        machineId: 'PC-A',
        agent: 'codex',
        vendor: 'codex',
        accountId: `v1_${'a'.repeat(64)}`,
        accountLabel: 'm***k@example.com',
        online: true,
        installed: true,
        running: 1,
        otherRunning: 1,
        reserved: 1,
        available: 0,
        effectiveLimit: 2,
        quotaStatus: 'fresh',
        quotaScopeConfidence: 'verified',
        priority: 50,
        capacities: {
          owner: { used: 3, reserved: 0, limit: 4, remaining: 1 },
          project: { used: 1, reserved: 0, limit: 4, remaining: 3 },
          machine: { used: 0, reserved: 0, limit: 0, remaining: -1, unlimited: true },
          agent: { used: 1, reserved: 1, limit: 2, remaining: 0 },
          account: { used: 0, reserved: 0, limit: 0, remaining: -1, unlimited: true },
        },
        reason: 'agent_concurrency_limit',
        blocker: {
          scope: 'agent', code: 'agent_concurrency_limit',
          used: 1, reserved: 1, limit: 2, remaining: 0,
        },
      }],
      exclusiveResources: [],
    }
    return {
      ...snapshot,
      ...loadValidationState<Partial<ActionResourceSnapshot>>('actionResources', {}),
    }
  }
  return requestJSON<ActionResourceSnapshot>(`/action/projects/${encodeURIComponent(id)}/resources`)
}

/**
 * 一份计划的全部修订。
 *
 * 领队每一版计划都产出过一段面向人的说明（originDetail），此前全仓没有一处渲染它。
 * 时间线要按版讲清「他当时怎么安排的、这一版与上一版差在哪」，所以要拿到每一版的节点清单。
 */
export interface ActionPlanRevisions {
  revisions: ActionPlan[]
  plan?: ActionPlan
  planNodes?: ActionPlanNode[]
}

export async function getActionPlanRevisions(id: string): Promise<ActionPlanRevisions> {
  if (config.mock) {
    const revisions = loadValidationState<ActionPlan[]>('actionPlanRevisions', [])
    return { revisions }
  }
  const data = await requestJSON<ActionPlanRevisions>(
    `/action/projects/${encodeURIComponent(id)}/plan`,
  )
  return { revisions: data.revisions ?? [], plan: data.plan, planNodes: data.planNodes }
}

export async function getActionPlanRevisionNodes(
  id: string,
  revision: number,
): Promise<ActionPlanNode[]> {
  if (config.mock) {
    const nodes = loadValidationState<ActionPlanNode[]>('actionPlanRevisionNodes', [])
    const forRevision = nodes.filter((node) => node.planRevision === revision)
    return forRevision.length
      ? forRevision
      : loadValidationState<ActionPlanNode[]>('actionPlanNodes', [])
  }
  const data = await requestJSON<{ planNodes?: ActionPlanNode[] }>(
    `/action/projects/${encodeURIComponent(id)}/plan?revision=${encodeURIComponent(String(revision))}`,
  )
  return data.planNodes ?? []
}

/**
 * 这场行动收件箱里的全部事件。
 *
 * 🔴 **必须带 includeAcked**。时间线讲的是「怎么走到这一步的」，
 * 而这条流里一多半的消息天生就是已结清的：领队的验收与打回出生即已结清，
 * 用户答过的提问在答复那一刻被结清，插话被领队读到之后也被结清。只读未结清的话，
 * 一条消息刚出现就消失——用户看到的是一条会自己删自己的流。
 */
export async function getActionInbox(id: string): Promise<DecisionInboxEvent[]> {
  if (config.mock) return currentMockInbox()
  const data = await requestJSON<{ events?: DecisionInboxEvent[] }>(
    `/action/projects/${encodeURIComponent(id)}/inbox?includeAcked=true`,
  )
  return data.events ?? []
}

export async function setActionProjectState(
  project: ActionProject,
  state: 'running' | 'paused' | 'cancelled',
): Promise<ActionProject> {
  if (config.mock) {
    mockProject.state = state
    mockProject.revision += 1
    mockProject.updatedAt = new Date().toISOString()
    return { ...mockProject }
  }
  const data = await requestJSON<{ project: ActionProject }>(
    `/action/projects/${encodeURIComponent(project.id)}/state`,
    { method: 'POST', body: JSON.stringify({ state, revision: project.revision }) },
  )
  return data.project
}

/** 打断的三种裁决。服务端说了算，界面照实说，不假装打断成功。 */
export type ActionInterruptOutcome = 'aborted' | 'already_returned' | 'not_found'

export interface ActionDecisionAnswerResult {
  project: ActionProject
  event: DecisionInboxEvent
  answered: boolean
  deliveredToLead: boolean
  /** 这句话排在本轮之后（行动正在跑、或在等名额时）。 */
  queued?: boolean
  /** 只有按了「立即发送」才有：这一轮到底被打断了没有。 */
  interrupt?: ActionInterruptOutcome
}

/**
 * 对这场行动说一句话。
 *
 * 🔴 这句话怎么处理**由服务端判**：等回复时当作那条提问的答复立刻交上去；正在跑与等名额时
 * 排在本轮之后；暂停与还没开工时收下待领；已结束拒收。前端按状态换按钮位置只是同一条规则的
 * 表达——判据在服务端，否则多开一个标签页就绕过去了。
 *
 * 传 interruptCallId 就是「立即发送，打断本轮」。打断**允许失败**：那一轮可能刚好已经结束，
 * 服务端会如实回 already_returned，界面据此说「这一轮已经结束了，你的话排在下一轮」。
 */
export async function sayToAction(
  projectId: string,
  text: string,
  options: { interruptCallId?: string } = {},
): Promise<ActionDecisionAnswerResult> {
  if (config.mock) {
    const event: DecisionInboxEvent = {
      seq: nextMockInboxSeq(), id: `evt_say_${Date.now()}`, projectId,
      type: 'user_message', payload: { text }, createdAt: new Date().toISOString(),
    }
    appendMockInboxEvent(event)
    return {
      project: { ...currentMockProject() },
      event,
      answered: false,
      deliveredToLead: false,
      queued: currentMockProject().state === 'running' ||
        currentMockProject().state === 'waiting_resource',
      interrupt: options.interruptCallId ? mockInterruptOutcome() : undefined,
    }
  }
  return requestJSON<ActionDecisionAnswerResult>(
    `/action/projects/${encodeURIComponent(projectId)}/messages`,
    {
      method: 'POST',
      body: JSON.stringify(
        options.interruptCallId
          ? { text, interruptCallId: options.interruptCallId }
          : { text },
      ),
    },
  )
}

/** 撤回一条还没交给领队的插话。已经交出去的撤不回来，服务端会说。 */
export async function withdrawActionMessage(projectId: string, seq: number): Promise<void> {
  if (config.mock) {
    removeMockInboxEvent(seq)
    return
  }
  await requestJSON<void>(
    `/action/projects/${encodeURIComponent(projectId)}/messages/${encodeURIComponent(String(seq))}/withdraw`,
    { method: 'POST' },
  )
}

/**
 * 改写一条还没交给领队的插话。
 *
 * 服务端实现是「撤回 + 重发」：改过的那句要拿一个更大的序号，领队下一轮才会真的重新读它。
 */
export async function editActionMessage(
  projectId: string,
  seq: number,
  text: string,
): Promise<ActionDecisionAnswerResult> {
  if (config.mock) {
    removeMockInboxEvent(seq)
    const event: DecisionInboxEvent = {
      seq: nextMockInboxSeq(), id: `evt_say_${Date.now()}`, projectId,
      type: 'user_message', payload: { text }, createdAt: new Date().toISOString(),
    }
    appendMockInboxEvent(event)
    return {
      project: { ...currentMockProject() }, event,
      answered: false, deliveredToLead: false, queued: true,
    }
  }
  return requestJSON<ActionDecisionAnswerResult>(
    `/action/projects/${encodeURIComponent(projectId)}/messages/${encodeURIComponent(String(seq))}/edit`,
    { method: 'POST', body: JSON.stringify({ text }) },
  )
}

export async function retryWorkOrder(projectId: string, order: WorkOrder): Promise<WorkOrder> {
  if (config.mock) return { ...order, state: 'queued', sessionId: undefined, revision: order.revision + 1 }
  const data = await requestJSON<{ workOrder: WorkOrder }>(
    `/action/projects/${encodeURIComponent(projectId)}/work-orders/${encodeURIComponent(order.id)}/retry`,
    { method: 'POST', body: JSON.stringify({ revision: order.revision }) },
  )
  return data.workOrder
}

export async function cancelWorkOrder(projectId: string, order: WorkOrder): Promise<void> {
  if (config.mock) {
    saveMockWorkOrders(currentMockWorkOrders().map((item) => item.id === order.id
      ? { ...item, state: 'cancelled', revision: item.revision + 1, updatedAt: new Date().toISOString() }
      : item))
    return
  }
  await requestJSON(
    `/action/projects/${encodeURIComponent(projectId)}/work-orders/${encodeURIComponent(order.id)}/cancel`,
    { method: 'POST', body: JSON.stringify({ revision: order.revision }) },
  )
}

/**
 * 拉一次执行的过程留存。
 *
 * 按需拉、不塞进行动详情：过程可能有两百轮，为了列表里一眼看不到的东西每次多传几百 KB 不划算。
 */
export async function fetchActionWorkOrderTurns(
  projectId: string,
  workOrderId: string,
): Promise<{ turns: ActionWorkerTurn[]; attempt: number }> {
  if (config.mock) {
    const turns = loadValidationState<ActionWorkerTurn[]>('actionWorkerTurns', [])
    return { turns: turns.filter((turn) => turn.workOrderId === workOrderId), attempt: 1 }
  }
  const data = await requestJSON<{ turns?: ActionWorkerTurn[]; attempt?: number }>(
    `/action/projects/${encodeURIComponent(projectId)}/work-orders/${encodeURIComponent(workOrderId)}/turns`,
  )
  return { turns: data.turns ?? [], attempt: data.attempt ?? 0 }
}

export async function fetchActionSessionReplay(sessionId: string): Promise<unknown[]> {
  if (config.mock) return []
  const data = await requestJSON<{ events?: unknown[] }>(
    `/sessions/${encodeURIComponent(sessionId)}/replay`,
  )
  return data.events ?? []
}

// 在跑的一次性调用。
//
// 🔴 领队评估、目标选择、无人值守执行都走一次性调用：没有会话、不在机群树、不在项目卡片上。
// 用户此前唯一能看到的是跑完之后的调用记录——那是账单，不是在跑的东西。一次卡住的调用照样
// 占着目标机的并发、照样烧额度，而用户既不知道它存在，也没法停下它。
/** 领队走过的一步。与执行体的过程留存同一类东西：可读的过程，不是终端字节。 */
export interface HeadlessLeadNote {
  /** 阶段码（reading / searching / …）。界面按码查话，认不出就只显示动作与文本。 */
  code?: string
  /** 这一刻在执行的动作原文。**界面不渲染它**：那里可能是一整行带转义符的
   *  shell 命令，本仓红线要求界面上只出现用户能懂的话。要显示就用 actionKind 查文案。 */
  action?: string
  /** 动作原文的语义归类：running / reading_files / searching_code / editing_files；认不出为空。 */
  actionKind?: string
  /** agent 自己产出的文本片段：是**内容**，不经文案表。 */
  text?: string
  at: string
}

export interface HeadlessCall {
  id: string
  projectId?: string
  workOrderId?: string
  delegatedTaskId?: string
  kind: string
  purpose?: string
  title?: string
  machineId: string
  agent: string
  attempt?: number
  startedAt: string
  deadline: string
  /**
   * 目标机报上来的进度**语义码**。界面按 LEAD_PROGRESS_KEYS 取文案，
   * 认不出的码一律不显示。
   *
   * 它是**阶段性**的：回答「现在处于哪一档」，不回答「这一刻在做什么」。
   * 一个码能覆盖十分钟，那十分钟里光靠它界面是静止的。
   */
  noteCode?: string
  /**
   * 这一刻正在执行的动作原文（命令行），与 agent 产出的文本片段。
   *
   * 🔴 它们是**内容**，不是界面文案——别拿「relay 只回码」那条规矩来套：那条管的是
   * `audit.result.dispatched` 这类**文案键**，不是 agent 的产出。agent 用哪种语言由
   * 用户决定（prompt 跟着界面语言走），与 PTY 主路把裸字节直接镜像到网页同一性质。
   * 已在目标机侧截断（动作 200 字 / 文本 500 字）。
   */
  noteAction?: string
  /** 动作原文的语义归类：running / reading_files / searching_code / editing_files。
   *  界面按它查文案；**不再渲染 noteAction 原文**——那里可能是一整行带转义符的 shell 命令。 */
  noteActionKind?: string
  noteText?: string
  /**
   * 这次调用**走过的全部步子**，按时间升序。
   *
   * 🔴 上面那两个字段只说「此刻」，每来一条就整条盖掉。用户 2026-08-28 的原话：
   * 「同步都不知道领队历史做了什么？状态应该流式向下滚」——那天领队一轮跑了 544 秒，
   * 界面上始终只有一行原地刷新的当前命令，上一秒它做了什么看不到也回不去。
   * 执行体一直有过程可看，派活的领队反而没有。
   *
   * 它跟着这次调用活：调用结束就没有了（落库回看还没做）。
   */
  notes?: HeadlessLeadNote[]
  /**
   * **上一次**同一件事失败的原因码。
   *
   * 🔴 重来一轮时计时会从头开始，用户看到「2m14s → 2s」，读起来像进度倒退。
   * attempt 说这是第几次，这个字段说上一次怎么了；两个一起，那次归零才解释得通。
   * 同样只回码，界面按码查话且**必须有兜底**。首次调用为空。
   */
  prevReason?: string
}

export async function listHeadlessCalls(): Promise<HeadlessCall[]> {
  if (config.mock) return loadValidationState<HeadlessCall[]>('actionHeadlessCalls', [])
  const data = await requestJSON<{ calls?: HeadlessCall[] }>('/action/headless')
  return data.calls ?? []
}

export async function stopHeadlessCall(id: string): Promise<void> {
  if (config.mock) return
  await requestJSON<void>(`/action/headless/${encodeURIComponent(id)}/stop`, { method: 'POST' })
}

/** 有几个行动在等人拍板。导航红点的权威来源。 */
export async function getActionAttention(): Promise<{ waiting: number; projectIds: string[] }> {
  if (config.mock) return { waiting: 0, projectIds: [] }
  const data = await requestJSON<{ waiting?: number; projectIds?: string[] }>('/action/attention')
  return { waiting: data.waiting ?? 0, projectIds: data.projectIds ?? [] }
}

// ── 「等你决定」里的行动提问（汇流 DC-1，仅 mock）────────────────────────────
// 与服务端的投影同一口径：没结清的 decision_requested 投成 aq_<行动>_<seq> 卡；答复后在原位结清（时间线读得到答复）。
export function mockActionAskDecisions(): DecisionView[] {
  if (!config.mock) return []
  const projects = mockProjectList()
  return currentMockInbox()
    .filter((event) => event.type === 'decision_requested' && !event.ackedAt)
    .map((event) => {
      const project = projects.find((item) => item.id === event.projectId) ?? currentMockProject()
      return {
        id: `aq_${event.projectId}_${event.seq}`,
        kind: 'action_ask',
        status: 'pending',
        question: event.payload.question ?? '',
        options: event.payload.options,
        asker: { kind: 'agent', name: project.title },
        createdAt: event.createdAt,
        actionAsk: {
          projectId: event.projectId,
          projectTitle: project.title,
          seq: event.seq,
          questionCode: event.payload.questionCode,
          questionParams: event.payload.questionParams,
          optionCodes: event.payload.optionCodes,
          answerKind: event.payload.answerKind,
          fromWorker: !!event.workOrderId,
        },
      } as DecisionView
    })
}

export function mockAnswerActionAsk(id: string, answer: string): DecisionView | null {
  if (!config.mock) return null
  const card = mockActionAskDecisions().find((d) => d.id === id)
  if (!card?.actionAsk) return null
  const at = new Date().toISOString()
  saveMockInbox(currentMockInbox().map((event) =>
    event.projectId === card.actionAsk!.projectId && event.seq === card.actionAsk!.seq
      ? { ...event, ackedAt: at, payload: { ...event.payload, answer } }
      : event,
  ))
  return { ...card, status: 'answered', answer, answeredAt: at, answeredBy: 'user' }
}

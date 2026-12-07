import { accountOptions } from '@lumenlanai/kite-web/hooks'
import { type ActionPlanNode, type ActionProject, type ActionResourceTarget, type WorkOrder } from '../../api/actionCenter'
import { WORKFLOW_STATUS_KEYS, WORKFLOW_TERMINAL, WORKFLOW_WAITING, type WorkflowRunSummary } from '../../api/workflows'
import { t, type MessageKey } from '../../i18n'
import { agentWorkStatus, groupAlive, groupHasNoSession, type WorkGroup } from '../../stores/agentWork'
import { formatAccountUsage } from '../../util/accountUsage'
import { WORK_ORDER_REASON_KEYS } from '../../util/actionAsk'
import { isUnattendedExecId } from '../../wire/events'
import { dateTime, hasInstant } from './timeText'
import { permanentWaitReason } from './waitText'

export type ProjectDot = 'waiting' | 'running' | 'done' | 'failed' | 'cancelled'

// 账号并发用量：账号并发不限时服务端标 accountUnlimited（accountConcurrent 为 0），界面说「不限」而不是把它当成上限。
export function accountUsageText(running: number, limit: number, unlimited?: boolean): string {
  return formatAccountUsage(t, running, limit, unlimited)
}

/** 这个节点在界面上叫什么。名字没有时退回正文——但绝不把整段正文当名字。 */
export function nodeLabel(node: ActionPlanNode): string {
  return (node.title ?? '').trim() || actionCenterShortLabel(node.objective)
}

/** 没有名字的存量节点：取正文首行、裁到一眼读得完的长度。 */
export function actionCenterShortLabel(objective: string): string {
  const line = (objective ?? '').split('\n')[0].trim()
  return line.length > 24 ? `${line.slice(0, 24)}…` : line
}

// 机器名的单一口径：交互文案里只出现用户认得的名字（displayName || hostname）。
// machine id 是后台标识，只有那台机已不在机群、没有名字可显时才作为最后回退。
export function joinForLocale(items: string[]): string {
  return items.join(t('actionCenter.listSeparator'))
}

export function translatedValue(
  value: string,
  labels: Record<string, MessageKey>,
  fallback: MessageKey,
): string {
  return t(labels[value] ?? fallback)
}

// 🔴 「等待可用名额」这个徽标在永久性阻塞上是错的。
//
// 2026-08-27 实拍同一屏：徽标写着 `Waiting for a free slot`，正文写着
// 「这一步派不出去，等下去不会自己变好，需要你来处理」，节点卡片还在
// `Setting up… 30m 44s so far` 往上计时。三处状态各说各的，而真实情况只有一个。
// 徽标是最先被读到的那个词，它说"等名额"，用户就会去等。
// 🔴 「在等人」现在有两种状态可能。
//
// 服务端把**永远等不到**的那种等待（要人拍板 / 没有授权）从 `waiting_resource` 翻成了
// `waiting_decision`——那是对的：这场行动真正在等的是人，不是名额，用户此刻说的话
// 也因此被当成答复直接送出去，而不是排进一条永远读不到的队。
//
// 徽标、卡片和消息流仍要区分哪些等待需要本人处理。
// 徽标、详情卡和消息正文使用同一判定。
// 判据改成「等待痕迹说这是一次永远等不到的等待」，两种状态都认。
export function projectWaitingOnHuman(project: {
  state: string
  resourceWaitReason?: string
  resourceWaitSince?: string
}): boolean {
  if (!permanentWaitReason(project.resourceWaitReason)) return false
  if (project.state === 'waiting_resource') return true
  // 等待痕迹在答复之后会被清掉（服务端重置 resourceWaitSince），所以它还在
  // 就说明这一轮阻塞仍然成立——不会把一个早已解决的旧阻塞一直显示成「等你处理」。
  return project.state === 'waiting_decision' && Boolean(project.resourceWaitSince)
}

// 🔴 收整个对象，不再收两个散字段：判据现在还要看等待痕迹在不在
// （见 projectWaitingOnHuman）。散着传会漏掉一个，而漏掉的后果是徽标退回旧说法。
export function projectStateLabel(project: {
  state: string
  resourceWaitReason?: string
  resourceWaitSince?: string
}): string {
  const state = project.state
  if (projectWaitingOnHuman(project)) {
    return t('actionCenter.state.waiting_human')
  }
  // 🔴 卡在工作目录上时别说「等待可用名额」。
  //
  // 2026-08-29 实拍：名额 4/16 空着，卡的是同一个目录一次只允许一步在动，
  // 而徽标是最先被读到的那个词——它说「等名额」，用户就会去调并发额度，调多少都没用。
  if (state === 'waiting_resource' &&
    (project.resourceWaitReason ?? '').trim() === 'workspace_busy') {
    return t('actionCenter.state.waiting_workspace')
  }
  return translatedValue(
    state,
    {
      draft: 'actionCenter.state.draft',
      running: 'actionCenter.state.running',
      waiting_decision: 'actionCenter.state.waiting_decision',
      waiting_resource: 'actionCenter.state.waiting_resource',
      paused: 'actionCenter.state.paused',
      completed: 'actionCenter.state.completed',
      failed: 'actionCenter.state.failed',
      cancelled: 'actionCenter.state.cancelled',
    },
    'actionCenter.state.unknown',
  )
}

// 🔴 这一步是不是正卡在「等人拍板」上。
//
// 卡在这儿的那一步服务端仍是 dispatching——它确实还没派出去，状态没有错。
// 但界面照着 dispatching 说「正在安排」并开始计时，就等于告诉用户"马上就好"。
// 2026-08-27 实拍：那个计时器走到 30m 44s，而它永远不会被派出去。
// 计时器与小云鸢是**活着的信号**，一件等着人来解的事不该有这两样。
/**
 * 工作目录**是怎么来的**。
 *
 * 🔴 只在云鸢自己解析出目录时才说话。调用方给死的（`caller`，也是本版之前所有工单的形态）
 * 不必解释——那是他自己写的路径；反过来，云鸢替他挑的那一次必须说出来，否则「挑对了」
 * 与「挑错了另一个工作副本」在界面上长得一模一样。
 */

// 🔴 这一步是不是正卡在「等人拍板」上。
//
// 卡在这儿的那一步服务端仍是 dispatching——它确实还没派出去，状态没有错。
// 但界面照着 dispatching 说「正在安排」并开始计时，就等于告诉用户"马上就好"。
// 2026-08-27 实拍：那个计时器走到 30m 44s，而它永远不会被派出去。
// 计时器与小云鸢是**活着的信号**，一件等着人来解的事不该有这两样。
/**
 * 工作目录**是怎么来的**。
 *
 * 🔴 只在云鸢自己解析出目录时才说话。调用方给死的（`caller`，也是本版之前所有工单的形态）
 * 不必解释——那是他自己写的路径；反过来，云鸢替他挑的那一次必须说出来，否则「挑对了」
 * 与「挑错了另一个工作副本」在界面上长得一模一样。
 */
export function workspaceOriginLabel(order?: { workspaceSource?: string } | null): string {
  const source = (order?.workspaceSource ?? '').trim()
  if (source === 'memory' || source === 'scan' || source === 'clone' || source === 'pending') {
    return t(`actionCenter.workspaceOrigin.${source}` as MessageKey)
  }
  return ''
}

// nodeStateText 是这一步在界面上叫什么——**只有这一个说法**。
//
// 同一个事实有两处渲染：时间线的步骤卡与右栏的计划索引。各写各的就会打架，
// 这一版正是这么被抓到的：改了步骤卡，右栏还在说「正在安排」。
/**
 * 「正在做」与「排好队等着派」在界面上要分得开。
 *
 * 🔴 2026-09-03 生产实拍：一步被打回、返工工单排队从未起跑，卡片却写着
 * 「复核沙箱阻断 · 进行中 · 已用 17m17s」，计时还从第一次尝试的起点连续累计——
 * 用户看到的是「它在跑」，实际是「它在等」。节点状态说不清这件事，工单状态说得清。
 */
export function stepIsLive(node: { state: string }, order?: WorkOrder): boolean {
  if (node.state !== 'running' && node.state !== 'dispatching') return false
  // 交回之后没有进程在跑：计时停在交回那一刻，验收是领队的事。
  if (order?.state === 'reported') return false
  return order?.state !== 'queued'
}

// 计划节点的状态词是**给用户看的**，不是枚举串。「dispatching」这种词出现在界面上，
// 用户第一反应是「这是不是报错了」。
export function planNodeStateLabel(state: string, started = true): string {
  // 一步都没派出去就红了（计划没定目标、或当时没有任何目标可用）与「做了没做完」不是一件事。
  // 说成「未完成」会让人去翻一份根本不存在的产出。
  if (state === 'failed' && !started) {
    return t('actionCenter.nodeState.notStarted')
  }
  return translatedValue(
    state,
    {
      pending: 'actionCenter.nodeState.pending',
      dispatching: 'actionCenter.nodeState.dispatching',
      running: 'actionCenter.nodeState.running',
      done: 'actionCenter.nodeState.done',
      failed: 'actionCenter.nodeState.failed',
      skipped: 'actionCenter.nodeState.skipped',
    },
    'actionCenter.state.unknown',
  )
}

export function orderStateLabel(state: string): string {
  return translatedValue(
    state,
    {
      queued: 'actionCenter.state.queued',
      dispatching: 'actionCenter.state.dispatching',
      running: 'actionCenter.state.running',
      reported: 'actionCenter.state.reported',
      accepted: 'actionCenter.state.accepted',
      changes_requested: 'actionCenter.state.changes_requested',
      needs_review: 'actionCenter.state.needs_review',
      blocked: 'actionCenter.state.blocked',
      failed: 'actionCenter.state.failed',
      cancelled: 'actionCenter.state.cancelled',
    },
    'actionCenter.state.unknown',
  )
}

function rejectionLabel(reason?: string): string {
  if (!reason) return t('actionCenter.rejection.ready')
  return translatedValue(
    reason,
    {
      ...accountOptions().targetRejections,
      machine_denied: 'actionCenter.rejection.machine_denied',
      agent_denied: 'actionCenter.rejection.agent_denied',
      machine_offline: 'actionCenter.rejection.machine_offline',
      agent_unavailable: 'actionCenter.rejection.agent_unavailable',
      outside_schedule: 'actionCenter.rejection.outside_schedule',
      quota_threshold: 'actionCenter.rejection.quota_threshold',
      quota_stale: 'actionCenter.rejection.quota_stale',
      quota_unavailable: 'actionCenter.rejection.quota_unavailable',
      decision_required: 'actionCenter.rejection.decision_required',
      concurrency_limit: 'actionCenter.rejection.concurrency_limit',
      project_concurrency_limit: 'actionCenter.rejection.project_concurrency_limit',
      machine_concurrency_limit: 'actionCenter.rejection.machine_concurrency_limit',
      agent_concurrency_limit: 'actionCenter.rejection.agent_concurrency_limit',
      account_concurrency_limit: 'actionCenter.rejection.account_concurrency_limit',
      start_cooldown: 'actionCenter.rejection.start_cooldown',
    },
    'actionCenter.state.unknown',
  )
}

export function targetStatusLabel(target: Pick<ActionResourceTarget, 'reason'>): string {
  return rejectionLabel(target.reason)
}

// 「在跑的会话」和「被任务占掉的名额」是两回事，界面必须分开讲：
// 用户自己开的终端、领队自己的会话照样在跑、照样占着能同时跑的会话总数，但**不吃执行名额**。
export function targetSlotLabel(target: ActionResourceTarget): string {
  const limit = Math.max(0, target.effectiveLimit)
  if (limit <= 0) return t('actionCenter.targetSlotsClosed')
  const used = Math.min(limit, Math.max(0, target.running) + Math.max(0, target.reserved))
  const free = Math.max(0, Math.min(limit - used, target.available))
  return free > 0
    ? t('actionCenter.targetSlots', { used, limit, free })
    : t('actionCenter.targetSlotsFull', { used, limit })
}

export function targetOtherRunning(target: ActionResourceTarget): number {
  return Math.max(0, target.otherRunning ?? 0)
}

// 界面只读额度池，永不为一个数字去打一轮往返。
// 读到的不是最新的就如实说清截至何时。
export function targetQuotaAsOf(target: ActionResourceTarget): string {
  if (target.quotaStatus === 'fresh' || !hasInstant(target.quotaFetchedAt)) return ''
  return t('actionCenter.quotaAsOf', { time: dateTime(target.quotaFetchedAt) })
}

// 任务类别是**给用户看的词**，不是枚举串：界面上出现「code」用户会以为那是个代号。
export function taskKindLabel(kind: string): string {
  return translatedValue(
    kind.toLowerCase(),
    {
      code: 'actionCenter.kind.code',
      test: 'actionCenter.kind.test',
      docs: 'actionCenter.kind.docs',
      documentation: 'actionCenter.kind.docs',
      review: 'actionCenter.kind.review',
      research: 'actionCenter.kind.research',
    },
    'actionCenter.kind.other',
  )
}

export function workOrderReasonLabel(reason: string): string {
  return translatedValue(reason, WORK_ORDER_REASON_KEYS, 'actionCenter.workOrderReason.review')
}

// 左栏只分两组：「当前」与「历史」。
//
// 上一版为「等你回复」「已暂停」各开一组，于是同一件事按状态散在四处，扫一眼数不清手上有几件。
// 本版把状态收进行内那一个点（金＝等你回复、青＝在跑、空心＝已结束），分组只回答一个问题：
// 这件事还在办，还是已经过去了。**等你回复的置顶**——它是唯一「非人不能继续」的。
// 「当前」= 还没走到终态的一切（running / waiting_decision / waiting_resource / paused / draft）。
// 判据按「不是终态」来分而不是逐个点名：将来多一个中间状态时，它会落进「当前」而不是悄悄消失在「历史」里。
export const terminalStates = ['completed', 'failed', 'cancelled']

export function projectDot(project: ActionProject): ProjectDot {
  if (project.state === 'waiting_decision') return 'waiting'
  if (project.state === 'failed') return 'failed'
  if (project.state === 'cancelled') return 'cancelled'
  if (terminalStates.includes(project.state)) return 'done'
  return 'running'
}

export function projectDotLabel(project: ActionProject): string {
  const dot = projectDot(project)
  if (dot === 'waiting') return t('actionCenter.dot.waiting')
  if (dot === 'failed') return t('actionCenter.dot.failed')
  if (dot === 'cancelled') return t('actionCenter.dot.cancelled')
  if (dot === 'done') return t('actionCenter.dot.done')
  return t('actionCenter.dot.running')
}

export function projectDotStill(project: ActionProject): boolean {
  return project.state === 'paused' || project.state === 'draft'
}

export function canStopProject(project: ActionProject): boolean {
  return !terminalStates.includes(project.state)
}

// decision：这场行动有决策卡在等你（由调用方从「等你决定」的牌堆里对出来）。
export function taskDot(g: WorkGroup, decision = false): string {
  // 没人主持算「等你」：金点 + 扩散环，提醒你去选一台电脑接着做。
  if (decision || g.waiting || (g.codename && g.recordStatus === 'unhosted')) return 'waiting'
  if (g.codename && g.recordStatus === 'draft') return 'done'
  // 进行中却没有任何对话：没有东西在动，圆点安静地灰着，不呼吸（与页头一致）。
  if (groupAlive(g) && groupHasNoSession(g)) return 'idle'
  return groupAlive(g) ? 'running' : 'done'
}

// 行首圆点的读屏说法：第二行空着时（代号行动没人等你）也要说出它此刻的状态。
export function taskDotLabel(g: WorkGroup, decision = false): string {
  const dot = taskDot(g, decision)
  if (dot === 'waiting') return t('actionCenter.dot.waiting')
  if (dot === 'done') return t('actionCenter.dot.done')
  return t('actionCenter.dot.running')
}

// 列表上只讲活跃的：几个在等你、几个在跑；已结束的是次要信息，展开后在「已结束」小组里。
// 代号行动（以及不止一个对话的行动）不在这里数人头：有主持在，第二行只说是不是在等你，没有就空着；几路在跑只看行尾的叠点「n 路」。
// 说法沿用全站已有的两个：有决策卡在等 →「等你决定」（与顶栏入口同名）；只是有人停着等你回话 →「等你回复」（与会话行同名）；两样都有时写「等你决定」。
export function taskStateText(g: WorkGroup, decision = false): string {
  if (g.codename && g.recordStatus === 'draft') return t('actionCodename.meta.draft')
  if (g.codename && g.recordStatus === 'unhosted') return t('actionCodename.meta.unhosted')
  // 行尾已经有叠点「n 路」的（代号行动、不止一个对话的行动），结束了只写「已结束」，不再数一遍对话。
  if (!groupAlive(g)) return taskShowsCrew(g) || g.codename ? t('actionCenter.dot.done') : t('tasks.listMetaEnded', { n: g.total })
  // 进行中却没有任何对话（对话没能启动起来）：不管有没有代号，都如实说还没有对话，别落到「都已结束」。
  if (groupHasNoSession(g)) return t('actionNav.list.noSession')
  // 轻量行动（还没有代号、至多一个对话）：直接说这个对话此刻的状态；没有任何对话的如实说没有。
  if (!g.codename && g.sessions.length <= 1) {
    const only = g.sessions[0]
    return only ? t(`agentWork.status.${agentWorkStatus(only)}` as MessageKey) : t('actionNav.list.noSession')
  }
  // 代号行动与不止一个对话的行动：不数人头，只说是不是在等你；几路在跑看行尾的叠点「n 路」。
  return decision ? t('actionCenter.dot.waiting') : g.waiting ? t('actionNav.list.waitReply') : ''
}

// 行尾叠点「n 路」：代号行动与不止一个对话的行动都给；单个对话的行动第二行不动，不给。
export function taskShowsCrew(g: WorkGroup): boolean {
  return g.members.length > 0 && (!!g.codename || g.sessions.length > 1)
}

export function workflowDot(run: WorkflowRunSummary): ProjectDot {
  if (WORKFLOW_WAITING.includes(run.status)) return 'waiting'
  if (run.status === 'failed') return 'failed'
  if (run.status === 'cancelled') return 'cancelled'
  if (run.status === 'completed') return 'done'
  return 'running'
}

export function workflowStateText(run: WorkflowRunSummary): string {
  const base = t(WORKFLOW_STATUS_KEYS[run.status] ?? 'workflow.status.executing')
  if (!WORKFLOW_TERMINAL.includes(run.status) && run.tasksTotal > 0) {
    return t('workflow.list.progress', { state: base, done: run.tasksDone, total: run.tasksTotal })
  }
  return base
}

// 这一步有没有终端可进。
//
// 🔴 2026-08-25 用户：「明明是 headless，行动卡片还存在进入会话、播放回放，这不合理吧」。
// 说得对：无人值守执行体的 `sessionId` 是 `ux_` 前缀的**执行标识**——relay 那边的注释
// 写着「这不是一个会话，界面上查不到、也不该被当成会话去恢复或接管」。它没有 PTY、
// 没有可镜像的字节、跑完也没有录像，那两个入口点进去只会是空。
//
// 「看过程」不在此列：工单的 turns 对无人值守同样成立，那条留着。
export function hasTerminal(order: WorkOrder): boolean {
  return !!order.sessionId && !isUnattendedExecId(order.sessionId)
}

export function canRetry(order: WorkOrder): boolean {
  return ['needs_review', 'blocked', 'failed'].includes(order.state)
}

export function canCancel(order: WorkOrder): boolean {
  return ['queued', 'dispatching', 'running', 'changes_requested', 'needs_review', 'blocked'].includes(
    order.state,
  )
}

/** 没有领队的行动（其它产品 direct / route 委托来的）：按委托方式判，快照缺失也算。 */
export function isLeadless(p?: ActionProject | null): boolean {
  return !!p && (p.delegateMode === 'direct' || p.delegateMode === 'route' || !p.orchestratorProfileSnapshot)
}

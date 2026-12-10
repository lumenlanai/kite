import { defineStore } from 'pinia'
import { computed, reactive, ref, watch } from 'vue'
import { useFleetStore } from './fleet'
import { useAuthStore } from './auth'
import { ownTerminal, terminalOpen } from './terminalDock'
import { useSessionStore } from './session'
import { phaseOf } from './sessionPhase'
import { sessionTreeLabel } from '../util/format'
import { isForeignSession } from '../util/sessionCodename'
import { t, locale, type MessageKey } from '../i18n'
import type { ModelStopView, Session, SessionTask } from '../wire/view'
import { listCompanionTasks, listEndedCompanionTasks, type TaskListItem } from '../api/tasks'
import { markTaskOpened } from '../api/history'

// 侧栏按任务、主对话、任务对话三级展示智能体的工作。
// 点任何一行就是打开那个会话，不再先跳「等你决定」页、再展开、再点「打开终端」（用户 2026-10-02 反馈）。
//
// 归组口径（都只认 relay 权威字段）：
//   - 有 task 的会话按 task.id 归组：role=main 是主对话，member 是任务对话，former 是交接前的主对话；
//   - 老 relay 只给 dispatchedBy.sessionId、不给 task 时，把「派它的那个会话」当主对话归成一组（看起来与新的一样）；
//   - 由已接入的外部智能体派出的（dispatchedBy.credential）没有主对话，按那个智能体归组。

export type AgentWorkStatus = 'waiting' | 'stopped' | 'failed' | 'working' | 'starting' | 'background' | 'roundDone' | 'offline' | 'ended'

/**
 * 会话所属的行动（归组口径）：有 task 编号就用 task（标题、阶段等字段都在它上面），没有时再用 action 合成。
 * 轻量行动没有代号和标题，只有编号与角色；归组只需要这三样。
 */
function taskOf(s: Pick<Session, 'task' | 'action'>): SessionTask | undefined {
  if (s.task?.id) return s.task
  const a = s.action
  if (!a?.id) return undefined
  return { id: a.id, role: a.role, codename: a.codename }
}

function isDispatchedSession(s: Pick<Session, 'dispatchedBy'> | null | undefined): boolean {
  return !!s?.dispatchedBy
}

/**
 * 这个对话此刻「停下了」的读回：快照上最近一次因模型侧报错停下的记录（登录、额度等，class=general），
 * 没有已经恢复，也不是下一轮已经又跑起来。只认 relay 随机群快照推送的 session.modelStop。
 */
export function stoppedStopOf(s: Pick<Session, 'id' | 'modelStop' | 'phase' | 'phaseWaiting' | 'phaseAt' | 'backgroundShells'>): ModelStopView | null {
  const stop = s.modelStop
  if (!stop || stop.class !== 'general' || stop.recoveredAt) return null
  return phaseOf(s).phase === 'turn_running' ? null : stop
}

// 成员此刻的状态：只认 relay 权威字段（结束 / 挂起 / 运行 / 卡住 / 模型停下，以及经 phaseOf 取到的阶段、等待、后台任务数），
// 判定按序、命中即停。智能体自己报的「完成」不参与：答完一轮不一定会自己报。
export function agentWorkStatus(s: Session): AgentWorkStatus {
  const p = phaseOf(s)
  if (s.endedAt || p.phase === 'ended' || (!s.running && !s.suspendedAt)) return 'ended'
  if (s.suspendedAt) return 'offline'
  if (s.blocked || (p.phase === 'turn_running' && p.waiting)) return 'waiting'
  if (stoppedStopOf(s)) return 'stopped'
  if (p.phase === 'turn_failed') return 'failed'
  if (p.phase === 'turn_running') return 'working'
  if (p.phase === 'preparing') return 'starting'
  if (p.phase === 'ready') return p.shells > 0 ? 'background' : 'roundDone'
  return s.running ? 'working' : 'ended'
}

/** 悬停提示 / 读屏里的状态段：比行尾小标说得完整（小标受窄栏限制，等你只写「等你」）。 */
export function agentWorkTip(st: AgentWorkStatus): string {
  if (st === 'waiting') return t('tasks.tip.waiting')
  if (st === 'failed') return t('tasks.tip.failed')
  if (st === 'background') return t('tasks.tip.background')
  return t(`agentWork.status.${st}` as MessageKey)
}

const STATUS_RANK: Record<AgentWorkStatus, number> = { waiting: 0, stopped: 1, failed: 2, working: 3, starting: 4, background: 5, roundDone: 6, offline: 7, ended: 8 }

export function compareAgentWork(a: Session, b: Session): number {
  const ra = STATUS_RANK[agentWorkStatus(a)]
  const rb = STATUS_RANK[agentWorkStatus(b)]
  if (ra !== rb) return ra - rb
  if (a.updatedAt !== b.updatedAt) return a.updatedAt < b.updatedAt ? 1 : -1
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

// 分路成员用服务端投影的分路名；普通会话保持目标优先。
export function agentWorkLabel(s: Session): string {
  if (s.task?.codename?.trim() && s.task?.lane?.trim()) return sessionTreeLabel(s)
  return s.goal?.trim() || sessionTreeLabel(s)
}

// 上下文用量（0–1）；读不到就是 null（不估算）。
export function contextRatio(s: Pick<Session, 'context'>): number | null {
  const c = s.context
  if (!c || !(c.window > 0) || !(c.used >= 0)) return null
  return Math.min(1, c.used / c.window)
}

// token 数给人看：中文按「万」、英文按「k」。
export function formatTokens(n: number): string {
  if (locale.value === 'en') return t('tasks.context.tokens', { n: String(Math.round(n / 1000)) })
  return t('tasks.context.tokens', { n: n >= 10000 ? (n / 10000).toFixed(1).replace(/\.0$/, '') : (n / 10000).toFixed(2) })
}

// 主对话上下文到这个比例就提示交接（再往上，智能体自己会开始压缩前文，细节开始丢）。
export const CONTEXT_HANDOFF_HINT = 0.7

// 上下文水位档：与智能体额度同一套三档配色（ok / low / critical，见 MeterRing）。
// 阈值是上下文自己的：过交接提示线即「偏多」，90% 起「快满了」。
export function contextLevel(ratio: number | null | undefined): 'ok' | 'low' | 'critical' {
  const r = ratio ?? 0
  if (r >= 0.9) return 'critical'
  if (r >= CONTEXT_HANDOFF_HINT) return 'low'
  return 'ok'
}

export interface WorkGroup {
  key: string
  /** task：有主对话的任务；agent：外部智能体派出的一组（没有主对话）。 */
  kind: 'task' | 'agent' | 'terminal'
  terminalArchives?: TaskListItem[]
  name: string
  /** relay 的任务号（老 relay 推出来的组没有，不能交接）。 */
  taskId?: string
  main?: Session
  members: Session[]
  former: Session[]
  /** 组里全部会话（主对话、任务对话、交接前的主对话）。 */
  sessions: Session[]
  total: number
  /** 还在跑的会话数（含主对话、停下来等你的）。 */
  active: number
  /**
   * 还在跑的成员数（不含主对话和交接前的主对话，含停下来等你的）。左栏卡片的「N 个在跑」、行动页头「同时 N 路 · 在跑 M」的 M、
   * 下面列出的成员行数都用这一个口径（relay 判「最多同时几路」的在跑数同样是它）。有实时会话的行动按实时会话现算，
   * 行动记录只给没有实时会话的行动（草稿、无人主持、历史）兜底。
   */
  runningMembers: number
  /**
   * 正在启动 / 恢复的成员数（服务端占位，来自行动记录），**按会话号与实时会话去重**：占位的会话一旦在实时会话里跑起来
   * 就不再算「启动中」（恢复沿用旧会话号：旧的已结束会话还在列表里时占位仍算启动中），不会把不同时刻的两个计数相加。占着名额，但还没有成员行。
   */
  startingMembers: number
  waiting: number
  working: number
  latest: string
  /** 历史分组的排序时间（ISO）：最近一次打开（或结束）的时刻，缺省按 latest；行上显示的时间仍是 latest。 */
  historyAt?: string
  recordStatus?: 'active' | 'ended' | 'draft' | 'unhosted'
  /** 行动代号（牵线 J4）：有代号的行动用它作标题；name 已经是代号。 */
  codename?: string
  /** 一句话简介，列表悬浮用。 */
  brief?: string
  /** 档案修订号：变了就说明目标、文件、待办、记录有更新，页面据此重读。 */
  dossierRev?: number
}

function newGroup(key: string, kind: WorkGroup['kind'], name: string, taskId?: string): WorkGroup {
  return { key, kind, name, taskId, members: [], former: [], sessions: [], total: 0, active: 0, runningMembers: 0, startingMembers: 0, waiting: 0, working: 0, latest: '' }
}

function tally(g: WorkGroup, s: Session) {
  g.sessions.push(s)
  g.total++
  if (s.running) g.active++
  // 分组计数口径不随成员行放宽：「等你」只认卡在原生提示的，待批准 / 待回答问题的成员不让行动行变「等你」。
  if (s.running && s.blocked) g.waiting++
  else if (s.running && agentWorkStatus(s) !== 'stopped') g.working++
  if (s.updatedAt > g.latest) g.latest = s.updatedAt
}

// 行动的「最近动静」：实时会话的最近动静、记录里的结束与创建时刻，取最晚的一个。
// 记录的结束 / 创建时刻不能盖掉实时会话——进行中的行动否则永远显示创建那一刻。
function latestOf(live: string, r: { createdAt?: string; endedAt?: string }): string {
  const at = (v?: string) => (v && Number.isFinite(Date.parse(v)) ? Date.parse(v) : -Infinity)
  let best = live
  for (const v of [r.createdAt, r.endedAt]) {
    if (v && at(v) > at(best)) best = v
  }
  return best
}

const terminalGroupKey = ({ serverId, machineId }: { serverId?: string; machineId?: string }) =>
  serverId ? `term:srv:${serverId}` : machineId ? `term:pc:${machineId}` : ''
const isTerminalRecord = (r: TaskListItem) => r.kind === 'ssh' || r.kind === 'shell'

// groupWork：纯函数，便于单测。fallbackTask / fallbackAgent 是查不到名字时的兜底。
function groupWork(
  sessions: Session[], fallbackTask: string, fallbackAgent: string,
  canGroupTerminal: (session: Session) => boolean,
  terminalName: (session: Session) => string,
  records: TaskListItem[] = [],
): { groups: WorkGroup[]; absorbedTasks: Set<string> } {
  const byId = new Map(sessions.map((s) => [s.id, s]))
  const by = new Map<string, WorkGroup>()
  const placed = new Set<string>()
  const ensure = (key: string, make: () => WorkGroup) => {
    let g = by.get(key)
    if (!g) {
      g = make()
      by.set(key, g)
    }
    return g
  }
  // ⓪ 终端按机器归并。代号行动的成员仍留在原行动里。
  const namedTasks = new Set(records.filter((r) => r.codename?.trim()).map((r) => r.id))
  for (const s of sessions) {
    const task = taskOf(s)
    if (task?.codename?.trim()) namedTasks.add(task.id)
  }
  const absorbedTasks = new Set<string>()
  for (const s of byId.values()) {
    const task = taskOf(s)
    if (!canGroupTerminal(s) || s.action?.kind === 'codename' || (task && namedTasks.has(task.id))) continue
    const key = terminalGroupKey(s)
    if (!key) continue
    const group = ensure(key, () => newGroup(key, 'terminal', terminalName(s)))
    group.sessions.push(s)
    group.total++
    if (terminalOpen(s)) group.active++
    const commandAt = s.lastCommand?.at
    const commandTime = typeof commandAt === 'number' && Number.isFinite(commandAt) && Math.abs(commandAt) <= 8.64e15
      ? new Date(commandAt).toISOString() : typeof commandAt === 'string' ? commandAt : undefined
    group.latest = latestOf(latestOf(group.latest, { createdAt: s.startedAt, endedAt: s.endedAt }), { createdAt: commandTime })
    placed.add(s.id)
    if (task) absorbedTasks.add(task.id)
  }
  for (const r of records) {
    if (r.status !== 'ended' || r.codename || !isTerminalRecord(r) || absorbedTasks.has(r.id)) continue
    const key = terminalGroupKey(r)
    if (!key) continue
    const group = ensure(key, () => newGroup(key, 'terminal', terminalName({
      id: '', machineId: r.machineId ?? '', serverId: r.serverId, kind: r.kind === 'ssh' ? 'ssh' : 'shell',
      agent: '', vendor: '', workspace: '', running: false, startedAt: r.createdAt, updatedAt: r.endedAt ?? r.createdAt,
    })))
    ;(group.terminalArchives ??= []).push(r)
    group.total++
    group.latest = latestOf(group.latest, r)
  }
  // ① relay 给了任务归属的。
  for (const s of sessions) {
    const task = taskOf(s)
    if (!task || placed.has(s.id)) continue
    const g = ensure(`task:${task.id}`, () => newGroup(`task:${task.id}`, 'task', task.codename?.trim() || task.title?.trim() || '', task.id))
    if (task.codename?.trim()) {
      g.codename = task.codename.trim()
      g.name = g.codename
    } else if (!g.name && task.title?.trim()) g.name = task.title.trim()
    if (task.role === 'main' && !g.main) g.main = s
    else if (task.role === 'former') g.former.push(s)
    else g.members.push(s)
    tally(g, s)
    placed.add(s.id)
  }
  // ② 老 relay：派出的会话没有任务归属，按派它的会话推出一组。
  for (const s of sessions) {
    if (placed.has(s.id) || !s.dispatchedBy) continue
    const d = s.dispatchedBy
    if (d.sessionId) {
      const parent = byId.get(d.sessionId)
      const parentTaskId = parent ? taskOf(parent)?.id : undefined
      const parentTask = parentTaskId ? by.get(`task:${parentTaskId}`) : undefined
      const g = parentTask ?? ensure(`session:${d.sessionId}`, () => newGroup(`session:${d.sessionId}`, 'task', ''))
      if (!parentTask && parent && !placed.has(parent.id)) {
        g.main = parent
        tally(g, parent)
        placed.add(parent.id)
      }
      if (!g.name) g.name = (parent && parent.title?.trim() ? sessionTreeLabel(parent) : '') || d.name?.trim() || ''
      g.members.push(s)
      tally(g, s)
    } else {
      const key = `agent:${d.key || d.name?.trim() || ''}`
      const g = ensure(key, () => newGroup(key, 'agent', d.name?.trim() || fallbackAgent))
      g.members.push(s)
      tally(g, s)
    }
    placed.add(s.id)
  }
  const groups = [...by.values()]
  for (const g of groups) {
    if (!g.name) g.name = (g.main && sessionTreeLabel(g.main)) || fallbackTask
    g.members.sort(compareAgentWork)
    g.former.sort((a, b) => (a.updatedAt < b.updatedAt ? 1 : -1))
    g.runningMembers = g.members.filter((m) => m.running).length
  }
  // 有人等你的组在前，其次有活在做的，再按最近动静。
  groups.sort((a, b) => {
    if (!!a.waiting !== !!b.waiting) return a.waiting ? -1 : 1
    if (!!a.working !== !!b.working) return a.working ? -1 : 1
    if (a.latest !== b.latest) return a.latest < b.latest ? 1 : -1
    return a.key < b.key ? -1 : a.key > b.key ? 1 : 0
  })
  return { groups, absorbedTasks }
}

// 一组「还在动」：有在跑（或挂起待恢复）的对话。手动结束过的行动、以及里面的对话都已结束的行动，
// 都算过去了——它们归进「历史」、置灰（此前只要没点过「结束」就一直挂在「当前」，
// 列表上一串「都已结束」却亮着绿点）。对话被恢复、重新跑起来时，它会自己回到「当前」。
// 本地会话列表还没同步到（例如刚刷新页面）时，以行动记录里的在跑 / 等待计数为准。
export function groupAlive(g: WorkGroup): boolean {
  if (g.recordStatus === 'ended' || g.recordStatus === 'draft') return false
  if (g.sessions.some((s) => s.running || (!!s.suspendedAt && !s.endedAt))) return true
  // 没有任何会话的未结束行动（主对话没能起来：机器离线、额度满……）：后台仍是进行中，就在进行中一栏，
  // 不因为「没有活着的会话」被当成已经过去；要结束它得有人看见它、点结束。
  if (g.recordStatus === 'active' && g.sessions.length === 0) return true
  return g.recordStatus === 'active' && (g.active > 0 || g.waiting > 0)
}

/** 没有任何会话、后台却还没结束的行动（进行中，页面上要给「结束行动」）。 */
export function groupHasNoSession(g: WorkGroup): boolean {
  return g.sessions.length === 0 && g.recordStatus === 'active'
}

/** 轻量行动：没有代号的行动（升级成代号行动之前）。 */
export function isLightGroup(g: WorkGroup): boolean {
  return g.kind === 'task' && !g.codename
}

/**
 * 单纯会话：没有代号、也没派出过成员（含正在启动的）的会话。它只有会话级的操作（停止、结束会话、升级为行动）；
 * 「结束这条行动」「交接」「查看目标」这些行动级入口，要升级为行动或派出第一个成员之后才出现。
 */
export function isPlainSession(g: WorkGroup): boolean {
  return isLightGroup(g) && g.members.length === 0 && g.former.length === 0 && g.startingMembers === 0
}

/**
 * 这位账号此刻能不能结束这条行动里的会话：有行动编号、还有活着的对话、且不是别的账号发起的（点了必失败，入口一并收起）。
 * 行动页头的「结束会话」「结束这条行动」与会话舞台里「关闭会话」收不收起，共用这一个判断。
 */
export function groupEndable(g: WorkGroup): boolean {
  if (!g.taskId || !groupAlive(g) || groupHasNoSession(g)) return false
  const m = g.main ?? g.sessions[0]
  return !(m && isForeignSession(m))
}

/** 远程智能体凭据起的行动：返回来源（凭据键 + 显示名）；不是凭据起的返回 null。 */
export function groupSource(g: WorkGroup): { key: string; name: string } | null {
  for (const s of [g.main, ...g.sessions]) {
    const d = s?.dispatchedBy
    if (d?.credential) return { key: d.key || d.name?.trim() || '', name: d.name?.trim() || '' }
  }
  return null
}

/** 这条行动是哪个应用替用户发起的（应用码）；本人发起的返回空串。 */
export function groupLaunchClient(g: WorkGroup): string {
  for (const s of [g.main, ...g.sessions]) {
    const c = s?.launchClient?.trim()
    if (c) return c
  }
  return ''
}

const EXPAND_KEY = 'kite.tasks.expanded'

function readExpanded(): Record<string, boolean> {
  try {
    const raw = localStorage.getItem(EXPAND_KEY)
    const v = raw ? JSON.parse(raw) : {}
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, boolean>) : {}
  } catch {
    return {}
  }
}
function writeExpanded(v: Record<string, boolean>) {
  try {
    localStorage.setItem(EXPAND_KEY, JSON.stringify(v))
  } catch {
    /* 隐私模式 / 存储被禁：只是记不住展开状态，不影响使用 */
  }
}

/**
 * 行动在左栏落进哪一组（牵线 J4）：带代号的行动按它自己的状态分——进行中 / 没人主持 / 先存下未启动 / 历史；
 * 没有代号的陪同行动沿用「还在动 / 已过去」两档。
 */
export type ActionSection = 'running' | 'unhosted' | 'draft' | 'history'
export function actionSection(g: WorkGroup): ActionSection {
  if (g.kind === 'terminal') return g.active > 0 ? 'running' : 'history'
  if (g.codename) {
    if (g.recordStatus === 'draft') return 'draft'
    if (g.recordStatus === 'unhosted') return 'unhosted'
    if (g.recordStatus === 'ended') return 'history'
    return groupAlive(g) || g.recordStatus === 'active' ? 'running' : 'history'
  }
  return groupAlive(g) ? 'running' : 'history'
}

const STARTING_POLL_MS = 5000
const STARTING_RETRY_MS = 10000

/** 记录里启动中的成员数：有会话号就按会话号去掉已经在跑的实时会话（占位转成了成员）；旧服务端没有会话号就按计数。 */
function startingOf(r: TaskListItem, liveIds: Set<string>): number {
  if (r.startingSessionIds) return r.startingSessionIds.filter((id) => !liveIds.has(id)).length
  return r.starting ?? 0
}

export const useAgentWorkStore = defineStore('agentWork', () => {
  const fleet = useFleetStore()
  const auth = useAuthStore()

  const dispatched = computed(() => fleet.sessions.filter(isDispatchedSession))

  const records = ref<TaskListItem[]>([])
  // 本机刚打开过的历史会话（任务号 → 时刻）：点开先本地排到历史最前，再由服务端记下；服务端值更新时以更新者为准。
  const localOpened = reactive<Record<string, string>>({})
  /** 打开了一条历史会话：本地立刻排到最前，并通知服务端记成「最近打开」。失败不回滚，下次刷新以服务端为准。 */
  function markOpened(taskId: string) {
    localOpened[taskId] = new Date().toISOString()
    void markTaskOpened(taskId)
  }
  // 已结束的行动按页取：刷新时拿到「没结束的全部 + 最近结束的一页」，更早的在历史分组滚到底时再取（loadMoreEnded）。
  // 翻页开始后，已显示过的已结束记录在后续刷新里继续保留（刷新只带最新一页）：游标停在更早的位置，
  // 被新结束的行动挤出第一页的行不会再被翻到，丢了就只能整页重载。没结束的行动以刷新为准（取不到 = 已被删或已结束）。
  const endedNext = ref('')
  const endedPaging = ref<'idle' | 'loading' | 'error'>('idle')
  const pagingStarted = ref(false)
  const hasMoreEnded = computed(() => endedNext.value !== '')
  /** 翻过页并且翻到底：历史分组尾部说一句「没有更早的了」。 */
  const endedExhausted = computed(() => pagingStarted.value && endedNext.value === '')
  let lastRecordsAt = 0
  // 「启动中」只有服务端占位知道：拉记录之后，只要还有启动中的就隔几秒再拉，直到它们起来 / 被取消；
  // 拉失败（保持上一份）也隔一会儿重试——不会因为一次失败就让一个已经取消的占位一直显示下去。
  let retryTimer: ReturnType<typeof setTimeout> | undefined
  const hasStarting = () => records.value.some((r) => r.status !== 'ended' && (r.starting ?? 0) > 0)
  async function refreshRecords() {
    lastRecordsAt = Date.now()
    clearTimeout(retryTimer)
    try {
      const list = await listCompanionTasks()
      const fresh = new Set(list.map((r) => r.id))
      const kept = pagingStarted.value ? records.value.filter((r) => r.status === 'ended' && !fresh.has(r.id)) : []
      records.value = kept.length ? [...list, ...kept] : [...list]
      if (!pagingStarted.value) endedNext.value = list.endedNext ?? ''
      if (hasStarting()) retryTimer = setTimeout(() => void refreshRecords(), STARTING_POLL_MS)
    } catch {
      /* Keep the last successful list on a transient failure. */
      if (hasStarting()) retryTimer = setTimeout(() => void refreshRecords(), STARTING_RETRY_MS)
    }
  }
  /** 取下一页更早已结束的行动记录。失败不清已显示的，状态落 error，由页脚「重试」再取。 */
  async function loadMoreEnded() {
    if (endedPaging.value === 'loading' || !hasMoreEnded.value) return
    endedPaging.value = 'loading'
    try {
      const page = await listEndedCompanionTasks(endedNext.value)
      const have = new Set(records.value.map((r) => r.id))
      const fresh = page.items.filter((r) => !have.has(r.id))
      if (fresh.length) records.value = [...records.value, ...fresh]
      pagingStarted.value = true
      endedNext.value = page.next
      endedPaging.value = 'idle'
    } catch {
      endedPaging.value = 'error'
    }
  }
  // 行动档案的修订号（group.dossierRev）靠任务记录带给各行动页：relay 每写一次档案（主持更新条件、你勾待办、
  // 你确认申请……）都会推一份机群快照，快照到了就（节流）重读一次记录，行动页据修订号静默刷新概览，
  // 不用等 3 分钟的兜底轮询。只在真有人需要时才拉，免得白白多出对 relay 的负载：
  //   - 只有行动页开着（trackRecords 登记过）才拉，离开行动页就不拉；
  //   - 标签页在后台不拉，期间来过快照的，切回可见时补拉一次；
  //   - 两次拉取至少隔 10 秒，连发的快照合并成一次。
  const RECORDS_THROTTLE_MS = 10_000
  let consumers = 0
  let missedWhileHidden = false
  let recordsTimer: ReturnType<typeof setTimeout> | undefined
  const pageHidden = () => typeof document !== 'undefined' && document.hidden
  function scheduleRecords() {
    if (recordsTimer) return
    const wait = Math.max(0, lastRecordsAt + RECORDS_THROTTLE_MS - Date.now())
    recordsTimer = setTimeout(() => {
      recordsTimer = undefined
      // 等的这段时间里页面被藏起来了、或已离开行动页：不拉，回来时再补。
      if (!consumers) return
      if (pageHidden()) { missedWhileHidden = true; return }
      void refreshRecords()
    }, Math.max(wait, 400))
  }
  watch(
    () => fleet.snapshotSeq,
    () => {
      if (!consumers) return
      if (pageHidden()) { missedWhileHidden = true; return }
      scheduleRecords()
    },
  )
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', () => {
      if (document.hidden || !missedWhileHidden || !consumers) return
      missedWhileHidden = false
      scheduleRecords()
    })
  }
  /** 行动页（及左栏的行动列表）打开时登记，返回的函数在离开时调用；没有人登记，快照就不触发拉取。 */
  function trackRecords(): () => void {
    consumers++
    let released = false
    return () => {
      if (released) return
      released = true
      consumers--
      if (!consumers) {
        clearTimeout(recordsTimer)
        recordsTimer = undefined
        missedWhileHidden = false
      }
    }
  }
  const groups = computed(() => {
    // 只有「已经在跑」的实时会话才说明占位转成了成员；恢复（resume）沿用旧会话号，旧的已结束会话还在列表里，
    // 这时占位仍是真实的「启动中」，不能因为会话号存在就当成重复去掉。
    const liveIds = new Set(fleet.sessions.filter((x) => x.running).map((x) => x.id))
    const machines = new Map(fleet.machines.map((machine) => [machine.id, machine]))
    const { groups: list, absorbedTasks } = groupWork(
      fleet.sessions, t('tasks.fallbackName'), t('tasks.fallbackAgent'),
      (s) => ownTerminal(s, auth.user?.id ?? '', machines.get(s.machineId)?.owned),
      (s) => s.target?.name || machines.get(s.machineId)?.displayName || machines.get(s.machineId)?.hostname ||
        t(s.serverId ? (s.kind === 'ssh' ? 'terminal.kind.ssh' : 'terminal.kind.host') : 'terminal.kind.device'),
      records.value,
    )
    for (const r of records.value) {
      let g = list.find((item) => item.taskId === r.id)
      if (!g && (absorbedTasks.has(r.id) || (isTerminalRecord(r) && !r.codename))) continue
      if (!g) { g = newGroup(`task:${r.id}`, 'task', r.title || t('tasks.fallbackName'), r.id); list.push(g) }
      g.recordStatus = r.status
      const opened = localOpened[r.id]
      const served = r.historyAt ? new Date(r.historyAt).toISOString() : undefined
      g.historyAt = opened && (!served || opened > served) ? opened : served
      if (r.codename?.trim()) { g.codename = r.codename.trim(); g.name = g.codename }
      if (r.brief) g.brief = r.brief
      if (r.dossierRevision != null) g.dossierRev = r.dossierRevision
      if (g.sessions.length === 0) {
        // 没有实时会话（草稿、无人主持、历史、刚刷新页面）：行动记录兜底。
        g.total = r.members
        // 记录里的 running / waiting 只数成员（不含主对话），与实时口径一致，这里不能再当「全部在跑的对话」用。
        g.runningMembers = r.status === 'ended' ? 0 : r.running
        g.active = g.runningMembers
        g.startingMembers = r.status === 'ended' ? 0 : startingOf(r, liveIds)
        g.waiting = r.status === 'ended' ? 0 : r.waiting
        g.latest = latestOf(g.latest, r)
      } else {
        // 已经拿到实时会话：在跑数 / 等你数按实时会话现算，与下面列出的成员同源；
        // 记录只用来校准总数（成员开始或结束时去抖补拉一次）。记录是旧的也不能把实时数盖回去。
        g.total = Math.max(r.members, g.sessions.length)
        g.startingMembers = r.status === 'ended' ? 0 : startingOf(r, liveIds)
        if (r.status === 'ended') { g.active = 0; g.runningMembers = 0; g.waiting = 0 }
        g.latest = latestOf(g.latest, r)
      }
    }
    return list
  })

  // 成员开始或结束时，隔一小会儿补拉一次行动记录，用来校准总数（计数本身按实时会话现算，不等这次拉取）。
  // 只看「哪些会话在行动里、跑没跑」的变化；记录刷新不会再触发它，不会循环。
  const liveSignature = computed(() =>
    fleet.sessions
      .filter((x) => !!taskOf(x))
      .map((x) => `${taskOf(x)!.id}:${x.id}:${x.running ? 1 : 0}`)
      .sort()
      .join('|'),
  )
  let calibrateTimer: ReturnType<typeof setTimeout> | undefined
  watch(liveSignature, (now, before) => {
    if (before === undefined || now === before) return
    clearTimeout(calibrateTimer)
    calibrateTimer = setTimeout(() => void refreshRecords(), 1500)
  })

  // 归进「任务」的会话：机群树里不再重复列。
  const groupedIds = computed(() => {
    const ids = new Set<string>()
    for (const g of groups.value) for (const s of g.sessions) ids.add(s.id)
    return ids
  })

  function groupOf(sessionId: string): WorkGroup | undefined {
    return groups.value.find((g) => g.sessions.some((s) => s.id === sessionId))
  }

  // 任务对话里停下来等你的（进「等你决定」）。主对话就是你自己在聊的那个会话，它停下来你本就看得见，不重复算。
  const waitingSessions = computed(() =>
    groups.value
      .flatMap((g) => g.members)
      .filter((s) => s.running && !!s.blocked)
      .sort(compareAgentWork),
  )
  // 进「等你决定」牌堆的只有能在网页上直接作答的：停下来的那一处网页认出了选项（term.menu）。
  // 认不出选项、只能「打开终端看看」的停顿不进牌堆、不计数（它们有「需要你回复」的通知和会话列表上的「等待输入」标记）。
  // 认出状态随菜单帧实时变：菜单出现 → 进牌堆；选完 / 菜单消失 / 会话不再等 → 立刻离开。
  const sessionStore = useSessionStore()
  const answerableSessions = computed(() => waitingSessions.value.filter((s) => !!sessionStore.menuOf(s.id)))

  // 展开状态：在动的组默认展开、全结束的默认收起；用户手动切过的记在本机（属个人便利，换设备不跟随）。
  const override = ref<Record<string, boolean>>(readExpanded())
  function isExpanded(g: WorkGroup): boolean {
    const v = override.value[g.key]
    return v === undefined ? groupAlive(g) : v
  }
  function toggle(g: WorkGroup) {
    override.value = { ...override.value, [g.key]: !isExpanded(g) }
    writeExpanded(override.value)
  }
  function expand(g: WorkGroup) {
    if (isExpanded(g)) return
    override.value = { ...override.value, [g.key]: true }
    writeExpanded(override.value)
  }
  // 定位到某个会话所在的组并展开。返回是否找到。
  function focusSession(sessionId: string): boolean {
    const g = groupOf(sessionId)
    if (!g) return false
    expand(g)
    return true
  }

  return { refreshRecords, markOpened, endedNext, endedPaging, hasMoreEnded, endedExhausted, loadMoreEnded, trackRecords, dispatched, groups, groupedIds, groupOf, waitingSessions, answerableSessions, isExpanded, toggle, expand, focusSession }
})

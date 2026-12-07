// 行动概览「办公室场景」的数据模型：把概览已经拿到的档案、机群会话、「等你决定」整理成一份场景快照，
// 并算出座位、造型，以及两份快照之间「看到了什么变化」。场景里的每样东西都只由这里推出，画布与覆盖层只管画。
// 状态口径复用侧栏：成员姿态只由 agentWorkStatus(session) 决定；读不到会话的路按「在岗」画。
import type { ActionLane, ActionLogEntry, ActionWorkRecord, DossierView } from '../../../api/actionDossier'
import { groupBoundCriteria } from '../../../api/actionDossier'
import { agentWorkStatus, type WorkGroup } from '../../../stores/agentWork'
import type { Session } from '../../../wire/view'
import type { TaskWaiting } from '../../../composables/useWaitingCount'
import { assignLooks, type SceneStatus } from './scenePersona'

/** 桌数上下限与「首帧没读到上限」时的兜底（新建行动的默认上限）。 */
export const MIN_DESKS = 1
export const MAX_DESKS = 20
export const FALLBACK_LIMIT = 10
/** 一次变化超过这个数就不逐个播，直接落到新状态。 */
export const MAX_PLAYED_CHANGES = 6
/** 目标板最多画 16 张条件卡；多于 16 条时画前 14 张，再加一张占两格的「+N」。 */
export const CRITERIA_CARDS = 16
export const CRITERIA_CARDS_WITH_MORE = 14
/** 派出记录与新会话进门在这个间隔内先后到达，算同一次进门。 */
export const DISPATCH_PAIR_MS = 10_000

export type CardState = 'idle' | 'active' | 'met'
export interface GoalCard {
  state: CardState
  /** 0–100；只有进行中且主持给了进度才有。 */
  progress?: number
}

export interface SceneMember {
  /** 稳定身份：会话号（读不到会话的路取档案里记的会话号）。 */
  key: string
  sessionId: string
  laneKey: string
  /** 名牌上写的名字：路名，没有路时取会话标题。 */
  name: string
  title: string
  vendor: string
  agent: string
  model: string
  effort: string
  machineId: string
  status: SceneStatus
  /** 0 等你 / 1 出错或停下 / 2 其余：排座时高的先上桌。 */
  priority: 0 | 1 | 2
  enteredAt: number
  /** 举手（waiting）但网页认不出选项：只能进对话处理，不飞金便签。 */
  approvalOnly: boolean
}

export interface LeftMember {
  key: string
  sessionId: string
  laneKey: string
  name: string
  /** 挂钩上那件衣服的基础造型号取它。 */
  lookKey: string
  hostBefore: boolean
}

export interface Delivery {
  id: string
  laneKey: string
  kind: string
  /** 没章 / 绿「过」章 / 红「改」章 / 浅蓝「在等你看」书签。 */
  state: 'submitted' | 'host_passed' | 'host_returned' | 'shown_to_user'
  at: number
}

export interface SceneHost {
  present: boolean
  sessionId: string
  status: SceneStatus | null
  /** 桌上「待办 N」：主持的待办 + 接下来要派的路数。 */
  todos: number
  recent: ActionLogEntry[]
}

export interface SceneDesk {
  /** 「等你决定 N」：本行动的提问 + 停下等你的会话 + 看页请求。 */
  count: number
  gold: boolean
  /** 金便签的数量（最多画 5 张）。 */
  notes: number
  /** 只有看页请求时收件盘里的浅蓝页面卡数。 */
  pages: number
}

export interface OfficeScene {
  goal: { brief: string; cards: GoalCard[]; moreCards: number; total: number; met: number }
  /** 「在跑 N」：与行动页头同一口径。 */
  running: number
  /** 全部在岗的人，座位由 seats / overflow 决定。 */
  members: SceneMember[]
  /** 各张桌坐谁（成员 key），空桌为 null；座位号 i 固定在第 ⌊i/4⌋ 排第 i mod 4 列。长度 = deskCount。 */
  seats: (string | null)[]
  /** 桌数满 20 仍坐不下时留在溢出区的人，按优先级、进门时刻排。 */
  overflow: string[]
  /** 桌数 D：停留期间只随在岗增加；只有上限变了才去掉末尾的空桌。 */
  deskCount: number
  /** 排桌用的并发上限（读不到时为 null，按兜底值排）。 */
  maxConcurrent: number | null
  looks: Map<string, number>
  host: SceneHost
  desk: SceneDesk
  deliveries: Delivery[]
  left: LeftMember[]
  planned: { laneKey: string; title: string }[]
  /** 档案里近期的派出 / 决策 / 审查 / 合入记录，只用来算动作。 */
  marks: { id: number; kind: string; at: number }[]
}

export interface SceneInput {
  dossier: DossierView
  group?: WorkGroup
  waiting: TaskWaiting
  /** 行动的并发上限；本次使用中还没读到为 null。 */
  maxConcurrent?: number | null
}

// ── 成员 ────────────────────────────────────────────────────────────────────

const priorityOf = (st: SceneStatus): 0 | 1 | 2 => (st === 'waiting' ? 0 : st === 'failed' || st === 'stopped' ? 1 : 2)
const ms = (iso: string | undefined) => {
  const v = iso ? Date.parse(iso) : NaN
  return Number.isNaN(v) ? 0 : v
}
// 档案里记着会话但机群仓里还没有：这些状态的路按「在岗」画，其余算已下班。
const ON_STATION = new Set(['running', 'waiting', 'reconnecting', 'offline'])
const LEFT_LANE = new Set(['done', 'dropped', 'session_ended'])

function memberOfSession(s: Session, lane: ActionLane | undefined, status: SceneStatus, approvalOnly: boolean): SceneMember {
  const laneKey = s.task?.lane?.trim() || lane?.laneKey || ''
  return {
    key: s.id,
    sessionId: s.id,
    laneKey,
    name: laneKey || s.title?.trim() || s.id,
    title: lane?.title?.trim() || s.title?.trim() || '',
    vendor: s.vendor,
    agent: s.agent,
    model: s.model ?? '',
    effort: s.effort ?? '',
    machineId: s.machineId,
    status,
    priority: priorityOf(status),
    enteredAt: ms(s.startedAt),
    approvalOnly: status === 'waiting' && approvalOnly,
  }
}

function memberOfLane(l: ActionLane): SceneMember {
  const c = l.carrier?.actual ?? l.carrier?.planned
  return {
    key: l.sessionId!,
    sessionId: l.sessionId!,
    laneKey: l.laneKey,
    name: l.laneKey,
    title: l.title?.trim() ?? '',
    vendor: l.session?.agent ?? c?.agent ?? l.agent ?? '',
    agent: l.session?.agent ?? c?.agent ?? l.agent ?? '',
    model: c?.model ?? l.model ?? '',
    effort: c?.effort ?? l.effort ?? '',
    machineId: c?.machineId ?? '',
    status: 'present',
    priority: 2,
    enteredAt: ms(l.updatedAt),
    approvalOnly: false,
  }
}

function leftOfSession(s: Session, lane: ActionLane | undefined, hostBefore: boolean): LeftMember {
  const laneKey = s.task?.lane?.trim() || lane?.laneKey || ''
  return { key: s.id, sessionId: s.id, laneKey, name: laneKey || s.title?.trim() || s.id, lookKey: laneKey || s.id, hostBefore }
}

// ── 座位 ────────────────────────────────────────────────────────────────────

export interface SeatPlan {
  seats: (string | null)[]
  overflow: string[]
  deskCount: number
}
export interface SeatCandidate {
  key: string
  priority: number
  enteredAt: number
}

const better = (a: SeatCandidate, b: SeatCandidate) =>
  a.priority - b.priority || a.enteredAt - b.enteredAt || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0)

/**
 * 排座（座位号固定，谁也不挪）：
 * 1. 已在座的人保号；新来的人按（优先级、进门时刻）依次坐编号最小的空座；
 * 2. 没有空座且桌数 < 20：在下一个格子加一张桌（必要时往下加一排）再坐；
 * 3. 桌数 = 20 且满座：溢出区里优先级更高的人，与座上优先级最低、坐得最久的人换位（直接落位）；
 * 4. 有人离座，座位空出、桌数不变。
 */
export function seatPlan(prev: Pick<SeatPlan, 'seats'> | null | undefined, members: readonly SeatCandidate[], deskCount: number): SeatPlan {
  const by = new Map(members.map((m) => [m.key, m]))
  let desks = Math.min(MAX_DESKS, Math.max(MIN_DESKS, deskCount))
  const seats: (string | null)[] = Array.from({ length: desks }, (_, i) => (prev && by.has(prev.seats[i] ?? '') ? prev.seats[i]! : null))
  const placed = new Set(seats.filter((k): k is string => !!k))
  const pool = members.filter((m) => !placed.has(m.key)).sort(better)
  // 空桌先让给池里最靠前的人（首次排座时全空，就是按序入座）；坐满了且还能加桌就加。
  for (let i = 0; pool.length; i++) {
    if (i >= desks) {
      if (desks >= MAX_DESKS) break
      desks++
      seats.push(null)
    }
    if (!seats[i]) seats[i] = pool.shift()!.key
  }
  const SEATS = seats.length
  // 溢出区里优先级更高的人换下座上优先级最低、坐得最久的人。
  for (;;) {
    const top = pool[0]
    if (!top) break
    let worst = -1
    for (let i = 0; i < SEATS; i++) {
      const seated = by.get(seats[i] ?? '')
      if (!seated) continue
      const w = worst < 0 ? undefined : by.get(seats[worst]!)
      if (!w || seated.priority > w.priority || (seated.priority === w.priority && seated.enteredAt < w.enteredAt)) worst = i
    }
    const out = worst < 0 ? undefined : by.get(seats[worst]!)
    if (!out || top.priority >= out.priority) break
    seats[worst] = top.key
    pool.shift()
    pool.push(out)
    pool.sort(better)
  }
  return { seats, overflow: pool.map((m) => m.key), deskCount: seats.length }
}

/**
 * 进入页面（没有上一份快照）时的桌数：clamp(max(N, 在岗), 1, 20)；
 * 停留期间上限变了（含首帧兜底后第一次读到）：clamp(max(N, 占用的最大座位号 + 1), 1, 20)，只去掉末尾的空桌；
 * 其余情况沿用上一份的桌数（在岗增加时由排座加桌）。
 */
export function deskCountOf(prev: OfficeScene | null | undefined, limit: number | null, onStation: number): number {
  const n = limit ?? FALLBACK_LIMIT
  const clamp = (v: number) => Math.min(MAX_DESKS, Math.max(MIN_DESKS, v))
  if (!prev) return clamp(Math.max(n, onStation))
  if (limit !== prev.maxConcurrent) {
    let used = 0
    prev.seats.forEach((k, i) => { if (k) used = i + 1 })
    return clamp(Math.max(n, used))
  }
  return prev.deskCount
}

// ── 目标板 ──────────────────────────────────────────────────────────────────

function goalOf(d: DossierView): OfficeScene['goal'] {
  const cards: GoalCard[] = []
  const add = (state: CardState, progress?: number) => cards.push({ state, progress })
  // 绑定了里程碑的行动：引用来的条件在前（只有达成 / 未达成），自己的条件接在后面。
  for (const g of groupBoundCriteria(d.bindingView)) for (const m of g.milestones) for (const c of m.rows) add(c.met ? 'met' : 'idle')
  for (const c of [...(d.criteria ?? [])].sort((a, b) => (a.sortOrder ?? 0) - (b.sortOrder ?? 0) || a.id.localeCompare(b.id))) {
    add(c.state === 'met' ? 'met' : c.state === 'active' ? 'active' : 'idle', c.state === 'active' ? c.progress : undefined)
  }
  const total = cards.length
  const more = total > CRITERIA_CARDS ? total - CRITERIA_CARDS_WITH_MORE : 0
  return {
    brief: d.action.brief?.trim() ?? '',
    cards: total > CRITERIA_CARDS ? cards.slice(0, CRITERIA_CARDS_WITH_MORE) : cards,
    moreCards: more,
    total,
    met: cards.filter((c) => c.state === 'met').length,
  }
}

// ── 交付区 ──────────────────────────────────────────────────────────────────

const DELIVERY_STATES = new Set(['submitted', 'host_passed', 'host_returned', 'shown_to_user'])
function deliveriesOf(rows: ActionWorkRecord[] | undefined): Delivery[] {
  const out: Delivery[] = []
  for (const r of rows ?? []) {
    const kind = String(r.data.kind ?? '')
    if (kind === 'ruling' || kind === 'debug_page') continue
    const state = String(r.data.state ?? '')
    out.push({
      id: r.id,
      laneKey: String(r.data.laneKey ?? ''),
      kind,
      state: (DELIVERY_STATES.has(state) ? state : 'submitted') as Delivery['state'],
      at: ms(r.createdAt),
    })
  }
  return out.sort((a, b) => a.at - b.at || (a.id < b.id ? -1 : 1))
}

const MARK_KINDS = new Set(['dispatch', 'decision', 'review', 'merge'])

// ── 总装 ────────────────────────────────────────────────────────────────────

/**
 * 整理出场景快照。`prev` 是上一份快照：座位与造型按粘性延续（已在场的人不换座、不换脸）；没有 `prev` 时从头排。
 */
export function officeSceneOf(input: SceneInput, prev?: OfficeScene | null): OfficeScene {
  const { dossier, group, waiting } = input
  const laneBySession = new Map<string, ActionLane>()
  for (const l of dossier.lanes) if (l.sessionId) laneBySession.set(l.sessionId, l)
  const answerable = new Set(waiting.sessions.map((s) => s.id))

  const members: SceneMember[] = []
  const left: LeftMember[] = []
  const seen = new Set<string>()
  for (const s of group?.members ?? []) {
    seen.add(s.id)
    const lane = laneBySession.get(s.id)
    const status = agentWorkStatus(s)
    if (status === 'ended') left.push(leftOfSession(s, lane, false))
    else members.push(memberOfSession(s, lane, status, !answerable.has(s.id)))
  }
  for (const s of group?.former ?? []) {
    if (seen.has(s.id)) continue
    seen.add(s.id)
    left.push(leftOfSession(s, undefined, true))
  }
  const planned: OfficeScene['planned'] = []
  for (const l of dossier.lanes) {
    if (l.sessionId && seen.has(l.sessionId)) continue
    if (l.sessionId) {
      seen.add(l.sessionId)
      // 会话读不到：这些状态的路按「在岗」画；补取到后直接换成真实姿态。
      if (l.session && ON_STATION.has(l.session.state) && !LEFT_LANE.has(l.status)) members.push(memberOfLane(l))
      else left.push({ key: l.sessionId, sessionId: l.sessionId, laneKey: l.laneKey, name: l.laneKey, lookKey: l.laneKey, hostBefore: false })
    } else if (l.status === 'planned') planned.push({ laneKey: l.laneKey, title: l.title?.trim() ?? '' })
    else if (LEFT_LANE.has(l.status)) left.push({ key: `lane:${l.laneKey}`, sessionId: '', laneKey: l.laneKey, name: l.laneKey, lookKey: l.laneKey, hostBefore: false })
  }
  members.sort((a, b) => a.enteredAt - b.enteredAt || (a.key < b.key ? -1 : 1))

  const limit = input.maxConcurrent ?? null
  // 离开的人让出座位：上一份快照里不在岗的人先清掉，再算桌数（「占用的最大座位号」只看还在的人）。
  const still = new Set(members.map((m) => m.key))
  const kept = prev ? { ...prev, seats: prev.seats.map((k) => (k && still.has(k) ? k : null)) } : null
  const plan = seatPlan(kept, members, deskCountOf(kept, limit, members.length))
  // 造型：按进门时刻先后依次取「在场最少的物种、同物种里最少的配色」；在场的人不换。
  const looks = assignLooks(members.map((m) => ({ key: m.key, seed: m.laneKey || m.key })), prev?.looks)

  const mainId = dossier.action.mainSessionId ?? ''
  const main = group?.main
  const hostStatus = main && main.id === mainId ? agentWorkStatus(main) : null
  const hostPresent = !!mainId && dossier.action.state !== 'unhosted' && hostStatus !== null && hostStatus !== 'ended'
  const hostTodos = dossier.todos.filter((x) => x.who === 'host' && x.state === 'open').length

  const goldNotes = waiting.asks.length + waiting.sessions.length
  return {
    goal: goalOf(dossier),
    running: group?.runningMembers ?? members.filter((m) => m.status !== 'offline').length,
    members,
    seats: plan.seats,
    overflow: plan.overflow,
    deskCount: plan.deskCount,
    maxConcurrent: limit,
    looks,
    host: {
      present: hostPresent,
      sessionId: mainId,
      status: hostPresent ? hostStatus : null,
      todos: hostTodos + planned.length,
      recent: dossier.log.slice(-5).reverse(),
    },
    desk: { count: waiting.count, gold: waiting.gold, notes: Math.min(5, goldNotes), pages: goldNotes === 0 ? waiting.views.length : 0 },
    deliveries: deliveriesOf(dossier.submissions),
    left,
    planned,
    marks: dossier.log.filter((e) => MARK_KINDS.has(e.kind)).map((e) => ({ id: e.id, kind: e.kind, at: ms(e.at) })),
  }
}

// ── 看到了什么变化 ──────────────────────────────────────────────────────────

export type SceneChange =
  | { kind: 'enter'; key: string; plane: boolean }
  | { kind: 'leave'; key: string }
  | { kind: 'pose'; key: string; from: SceneStatus; to: SceneStatus }
  | { kind: 'seat'; key: string; from: number; to: number }
  | { kind: 'dispatch' }
  | { kind: 'note'; delta: number }
  | { kind: 'answered' }
  | { kind: 'deliver'; id: string }
  | { kind: 'stamp'; id: string; state: Delivery['state'] }
  | { kind: 'crit'; index: number }
  | { kind: 'think' }
  | { kind: 'merge' }
  | { kind: 'desks'; from: number; to: number }

const seatIndex = (s: OfficeScene, key: string) => s.seats.indexOf(key)

/**
 * 两份快照之间值得播放的变化。`prev` 为空（首次打开）、或变化超过 6 处时返回空数组——调用方直接落到新状态，不补播。
 * 派出与进门配对：同一次派出的记录与新会话在 10 秒内先后到达，门只开一次；纸飞机只在派出记录先到（或同时到）时飞。
 */
export function sceneChanges(prev: OfficeScene | null | undefined, next: OfficeScene): SceneChange[] {
  if (!prev) return []
  const out: SceneChange[] = []
  const was = new Map(prev.members.map((m) => [m.key, m]))
  const is = new Map(next.members.map((m) => [m.key, m]))
  const knownMarks = new Set(prev.marks.map((m) => m.id))
  const fresh = next.marks.filter((m) => !knownMarks.has(m.id))
  const dispatches = fresh.filter((m) => m.kind === 'dispatch')
  const paired = new Set<number>()

  for (const m of next.members) {
    if (was.has(m.key)) continue
    const hit = dispatches.find((d) => !paired.has(d.id) && Math.abs(d.at - m.enteredAt) <= DISPATCH_PAIR_MS)
    if (hit) paired.add(hit.id)
    out.push({ kind: 'enter', key: m.key, plane: !!hit })
  }
  for (const m of prev.members) if (!is.has(m.key)) out.push({ kind: 'leave', key: m.key })
  for (const m of next.members) {
    const old = was.get(m.key)
    if (!old) continue
    if (old.status !== m.status) out.push({ kind: 'pose', key: m.key, from: old.status, to: m.status })
    const a = seatIndex(prev, m.key)
    const b = seatIndex(next, m.key)
    if (a >= 0 && b >= 0 && a !== b) out.push({ kind: 'seat', key: m.key, from: a, to: b })
  }
  for (const d of dispatches) if (!paired.has(d.id)) out.push({ kind: 'dispatch' })
  if (next.desk.notes > prev.desk.notes) out.push({ kind: 'note', delta: next.desk.notes - prev.desk.notes })
  else if (next.desk.count < prev.desk.count) out.push({ kind: 'answered' })
  const oldDel = new Map(prev.deliveries.map((d) => [d.id, d]))
  for (const d of next.deliveries) {
    const old = oldDel.get(d.id)
    if (!old) out.push({ kind: 'deliver', id: d.id })
    else if (old.state !== d.state) out.push({ kind: 'stamp', id: d.id, state: d.state })
  }
  next.goal.cards.forEach((c, i) => {
    const o = prev.goal.cards[i]
    if (o && (o.state !== c.state || o.progress !== c.progress)) out.push({ kind: 'crit', index: i })
  })
  if (fresh.some((m) => m.kind === 'decision' || m.kind === 'review')) out.push({ kind: 'think' })
  if (fresh.some((m) => m.kind === 'merge')) out.push({ kind: 'merge' })
  // 桌数变了不是动作，只让画布重建背景；不计入「变化太多」的门槛。
  if (out.length > MAX_PLAYED_CHANGES) return []
  if (prev.deskCount !== next.deskCount) out.push({ kind: 'desks', from: prev.deskCount, to: next.deskCount })
  return out
}

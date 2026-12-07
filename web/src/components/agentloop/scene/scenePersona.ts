// 办公室场景里每位成员的「个体差异」：造型、节奏、习惯动作、随机小动作与点到时说的话。
// 全部由字符串哈希推出，同一份在岗名单、同一座位顺序，每次打开、每台设备都一样；不用 Math.random。
import type { AgentWorkStatus } from '../../../stores/agentWork'

/** 场景里的姿态来源：会话状态，加上「读不到会话但路还在岗」的在岗。 */
export type SceneStatus = AgentWorkStatus | 'present'

export const SPECIES = ['ox', 'horse', 'cat', 'rabbit', 'bear', 'fox'] as const
export type Species = (typeof SPECIES)[number]
export const LOOK_COUNT = 24

export type Habit = 'sip' | 'stretch' | 'look' | 'hum'
const HABITS: Habit[] = ['sip', 'stretch', 'look', 'hum']
/** 小动作的名字：喝水 / 伸懒腰 / 东张西望 / 哼歌 / 和邻座聊两句。 */
export type IdleAct = Habit | 'chat'

/** FNV-1a 32 位。 */
export function fnv1a(text: string): number {
  let h = 0x811c9dc5
  for (let i = 0; i < text.length; i++) {
    h ^= text.charCodeAt(i)
    h = Math.imul(h, 0x01000193)
  }
  return h >>> 0
}

/** mulberry32：给定种子，返回 [0, 1) 的确定性序列。 */
export function mulberry32(seed: number): () => number {
  let a = seed >>> 0
  return () => {
    a = (a + 0x6d2b79f5) >>> 0
    let t = a
    t = Math.imul(t ^ (t >>> 15), t | 1)
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61)
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
}

/**
 * 给当前在岗的人分配造型号（物种 = 号 mod 6，配色 = ⌊号 / 6⌋）。`members` 按进门时刻先后排好（同刻按会话号）；
 * `key` 是成员身份，`seed` 是取起点用的名字（路名，没有时取 key）。
 * - 还在场的人保持原来的造型（`prev`），在场期间不换；
 * - 新进门的人依次取「当前在场人数最少的物种」（并列时从 fnv1a(seed) mod 6 起顺序取第一个），
 *   同物种里取用得最少的配色（并列时从 (fnv1a(seed) >> 3) mod 4 起）。
 * 由此从空房间一路进人、中间没人离开时，前 6 人物种两两不同、前 24 人造型两两不同；有人离开后不为凑「两两不同」去换在场的人。
 */
export function assignLooks(members: { key: string; seed?: string }[], prev?: ReadonlyMap<string, number>): Map<string, number> {
  const out = new Map<string, number>()
  const species = new Array<number>(SPECIES.length).fill(0)
  const looks = new Array<number>(LOOK_COUNT).fill(0)
  const take = (key: string, look: number) => {
    out.set(key, look)
    species[look % SPECIES.length]!++
    looks[look]!++
  }
  for (const m of members) {
    const old = prev?.get(m.key)
    if (old !== undefined) take(m.key, old)
  }
  const VARIANTS = LOOK_COUNT / SPECIES.length
  for (const m of members) {
    if (out.has(m.key)) continue
    const h = fnv1a(m.seed ?? m.key)
    let sp = -1
    for (let i = 0; i < SPECIES.length; i++) {
      const c = (h + i) % SPECIES.length
      if (sp < 0 || species[c]! < species[sp]!) sp = c
    }
    let v = -1
    for (let i = 0; i < VARIANTS; i++) {
      const c = ((h >>> 3) + i) % VARIANTS
      if (v < 0 || looks[c * SPECIES.length + sp]! < looks[v * SPECIES.length + sp]!) v = c
    }
    take(m.key, v * SPECIES.length + sp)
  }
  return out
}

export interface Persona {
  species: Species
  /** 衣服配色：0 定稿色，1–3 三套替换配色。 */
  variant: number
  /** 节奏系数 0.8–1.25：乘在帧率上。 */
  tempo: number
  habit: Habit
}

export function personaOf(key: string, look: number): Persona {
  const n = ((look % LOOK_COUNT) + LOOK_COUNT) % LOOK_COUNT
  return {
    species: SPECIES[n % SPECIES.length]!,
    variant: Math.floor(n / SPECIES.length),
    tempo: 0.8 + (fnv1a(`${key}:tempo`) % 451) / 1000,
    habit: HABITS[fnv1a(`${key}:habit`) % HABITS.length]!,
  }
}

/** 小动作的时段长度：12 秒。 */
export const IDLE_SLOT_MS = 12000
const IDLE_ACTS: Record<IdleAct, number> = { sip: 3000, stretch: 3000, look: 3000, hum: 4000, chat: 4000 }
const IDLE_STATUS = new Set<SceneStatus>(['working', 'background', 'roundDone', 'present'])

interface IdlePlan {
  act: IdleAct
  start: number
  dur: number
}

function planOf(seed: number, habit: Habit, status: SceneStatus): IdlePlan | null {
  const rnd = mulberry32(seed)
  const start = Math.floor(rnd() * 8) * 1000
  // roundDone 只会醒来伸个懒腰；其余 45% 做习惯动作，其余在四种里选。
  const pick = rnd()
  const roll = rnd()
  const act: Habit = status === 'roundDone' ? 'stretch' : pick < 0.45 ? habit : HABITS[Math.floor(roll * HABITS.length)]!
  return { act, start, dur: IDLE_ACTS[act] }
}

/**
 * 此刻（毫秒时间 `t`）这位成员在做的随机小动作，以及它已经进行了多久（毫秒，播一次的动作据此取帧）；没有则返回 null。
 * 种子是「会话号 + 12 秒时段编号」；只用于 working / background / roundDone / present，其余状态恒为空。
 * `neighbors` 是同排邻座里同样可能有小动作的成员的会话号：和某位邻座「聊两句」时两人同时开口。
 */
export function idleStateOf(sessionId: string, status: SceneStatus, t: number, habit: Habit, neighbors: readonly string[] = []): { act: IdleAct; since: number } | null {
  if (!IDLE_STATUS.has(status)) return null
  const slot = Math.floor(t / IDLE_SLOT_MS)
  const at = t - slot * IDLE_SLOT_MS
  if (status !== 'roundDone') {
    for (const other of neighbors) {
      const pair = [sessionId, other].sort().join('|')
      const seed = fnv1a(`${pair}:${slot}:chat`)
      if (seed % 5 !== 0) continue
      const start = ((seed >>> 8) % 8) * 1000
      if (at >= start && at < start + IDLE_ACTS.chat) return { act: 'chat', since: at - start }
    }
  }
  const plan = planOf(fnv1a(`${sessionId}:${slot}`), habit, status)
  return plan && at >= plan.start && at < plan.start + plan.dur ? { act: plan.act, since: at - plan.start } : null
}

/** 此刻在做的随机小动作；没有则返回空串。 */
export function idleOf(sessionId: string, status: SceneStatus, t: number, habit: Habit, neighbors: readonly string[] = []): IdleAct | '' {
  return idleStateOf(sessionId, status, t, habit, neighbors)?.act ?? ''
}

/** 每种状态点到时说的话有几句（文案键 `actionCodename.scene.say.<状态>.<序号>`，序号从 0 起）。 */
export const SAY_COUNT = 3

/** 被点到时说哪一句：按会话号与点击次数取，同一次点击总是同一句。 */
export function sayOf(status: SceneStatus, sessionId: string, n: number): { status: SceneStatus; index: number } {
  return { status, index: fnv1a(`${sessionId}:${status}:${n}`) % SAY_COUNT }
}

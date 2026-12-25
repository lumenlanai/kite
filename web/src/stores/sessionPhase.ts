// 对话所处的阶段与本轮失败事实：阶段只由 relay 的 session.phase 帧决定，网页只读。
// 失败码取自 session.phase / turn.done 的 code，界面按码查文案；帧里的 failure 只用来取等待秒数。
import { defineStore, getActivePinia } from 'pinia'
import { reactive } from 'vue'
import type { SessionPhase, SessionPhaseValue, TurnDone } from '../wire/events'
import type { Session } from '../wire/view'

export interface TurnFailureNote {
  generation?: string
  code: string
  failure?: SessionPhase['failure']
}

function normalizeShells(n: number | undefined): number {
  return typeof n === 'number' && Number.isFinite(n) && n > 0 ? Math.min(99, Math.floor(n)) : 0
}

export const useSessionPhaseStore = defineStore('sessionPhase', () => {
  const phases = reactive<Record<string, SessionPhase>>({})
  const failures = reactive<Record<string, TurnFailureNote>>({})
  // 每个对话答完后还在跑的后台任务数：只来自 session.phase 帧（帧里没有这个字段 = 0）。没收到过帧的对话，读的人回落到会话快照里的同名字段。
  const shells = reactive<Record<string, number>>({})

  /** 同一个 run 里只收不比已有更旧的帧；换了新 run（续接）则以新 run 为准。 */
  function applyPhase(p: SessionPhase): void {
    if (!p?.sessionId || !p.phase) return
    const cur = phases[p.sessionId]
    if (cur && cur.runId === p.runId && cur.at > p.at) return
    // 旧 run 的迟到帧不得复活或覆盖新 run。
    if (cur && cur.runId !== p.runId && cur.at > p.at) return
    phases[p.sessionId] = p
    shells[p.sessionId] = normalizeShells(p.backgroundShells)
    if (p.phase === 'turn_failed' && p.code) failures[p.sessionId] = { code: p.code, ...(p.generation ? { generation: p.generation } : {}), ...(p.failure ? { failure: p.failure } : {}) }
    else if (p.phase === 'turn_running' || p.phase === 'ready') delete failures[p.sessionId]
  }

  /** turn.done 带 failure 时记下这一轮失败的事实（补充 phase 帧，二者哪个先到都行）。 */
  function applyTurnDone(d: TurnDone): void {
    if (!d?.sessionId) return
    if (d.failure && d.code) failures[d.sessionId] = { code: d.code, ...(d.generation ? { generation: d.generation } : {}), failure: d.failure }
  }

  /** 这个对话此刻的后台任务数；帧里没有就用 fallback（会话快照里的字段）。读不到、不是正数一律 0。 */
  function shellsOf(sessionId: string, fallback?: number): number {
    return sessionId in shells ? shells[sessionId] : normalizeShells(fallback)
  }

  return { phases, failures, shells, applyPhase, applyTurnDone, shellsOf }
})

/**
 * 侧栏读成员此刻的阶段：在「帧记录」和「会话快照字段」里取较新的一份（阶段、等待、后台任务数、turnOpen 四项一起取）。
 * 帧记录比快照新（记录.at > s.phaseAt，或快照没有 phaseAt 而有记录）就取帧记录，否则取快照；相等取快照。
 * 取到的那一份说对话记录里正有一轮在跑（turnOpen，智能体自己开的轮，阶段仍停在 ready）时按「这一轮在跑」显示。
 * 只读：不往 phases 里写任何东西，对话页读到的 phases 与今天完全相同。
 */
export function phaseOf(s: Pick<Session, 'id' | 'phase' | 'phaseWaiting' | 'phaseAt' | 'backgroundShells' | 'turnOpen'>): { phase?: SessionPhaseValue; waiting: boolean; shells: number } {
  const store = getActivePinia() ? useSessionPhaseStore() : null
  const rec = store?.phases[s.id]
  const now = store && rec && (s.phaseAt === undefined || rec.at > s.phaseAt)
    ? { phase: rec.phase, waiting: !!rec.waiting, shells: store.shellsOf(s.id, rec.backgroundShells), open: rec.turnOpen }
    : { phase: s.phase, waiting: !!s.phaseWaiting, shells: normalizeShells(s.backgroundShells), open: s.turnOpen }
  if (now.open && (now.phase === 'ready' || now.phase === 'turn_failed')) return { phase: 'turn_running', waiting: false, shells: 0 }
  return { phase: now.phase, waiting: now.waiting, shells: now.shells }
}

// 新建对话回执状态机：三个入口（新建页 / 记忆·邮件页的带话头起会话 / 陪同行动的会话段）共用的唯一实现。
// 它只管「一个 requestId 的起会话请求现在算怎么样」：关联、计时、成功优先与晚到成功。
//
//   sending ─帧已发出→ waiting ─30s→ slow ─150s→ unconfirmed
//   任一阶段 ─起会话错误→ failed（之后 150 秒内同 requestId 的成功证据仍算数）
//   任一阶段（含 failed / unconfirmed）─成功证据→ landing（只会发生一次）
//
// 成功证据，任一即可，一律按 requestId 关联（不按机器、目录猜）：
//   1. session.started 回执带同一个 requestId；
//   2. 机群快照里出现 session.startRequestId === requestId；
//   3. 旧 relay 没有 startRequestId 时，退回「同机、同类型、同目录的唯一新增会话」——只在没有失败回执时采用，免得劫持别人的会话。
// 此前显示过的失败或「未确认」，一旦看到成功证据就作废（I-3：一个 requestId 只有一个真相）。
import type { SessionError, SessionStarted } from '../wire/events'
import type { Session } from '../wire/view'

export type ReceiptPhase = 'idle' | 'sending' | 'waiting' | 'slow' | 'unconfirmed' | 'failed' | 'landing'

/** 30 秒没有任何回执：灰字「还在打开」，不是失败。 */
const SLOW_MS = 30_000
/** 150 秒仍无回执（大于 DeepSeek 预算 100 秒 + 落库栅栏 30 秒 + 余量）才说没等到回音。 */
const UNCONFIRMED_MS = 150_000
/** 失败之后，同一个 requestId 的成功证据仍然算数的窗口。 */
export const LATE_SUCCESS_MS = 150_000

function normalizeWorkspace(p: string): string {
  let s = p.replace(/\\/g, '/')
  // 盘符大小写、目录尾斜杠不同写法都算同一个目录（DeepSeek 会把工作目录规范化）。
  if (s.length >= 2 && s[1] === ':' && /[A-Za-z]/.test(s[0]!)) s = s.toLowerCase()
  while (s.length > 1 && s.endsWith('/') && !/^[A-Za-z]:\/$/.test(s)) s = s.slice(0, -1)
  return s
}

export interface ReceiptTarget {
  machineId: string
  serverId?: string
  workspace: string
  shell?: boolean
  agent?: string
}

export interface ReceiptOptions {
  requestId: string
  target: ReceiptTarget
  /** 起会话前已存在的会话编号：旧 relay 兜底时只在「新增」里找。 */
  baselineSessionIds: ReadonlySet<string>
  /** 阶段变了（含 landing）。 */
  onPhase: (phase: ReceiptPhase) => void
  /** 成功证据到了，只会调用一次。lateAfterFailure = 此前已经显示过失败（要弹「对话已经开起来了」）。 */
  onLanding: (sessionId: string, info: { lateAfterFailure: boolean }) => void
  /** 收到同 requestId 的起会话错误。 */
  onError?: (outcome: SessionError) => void
  /** 注入计时器，测试用；缺省用全局的。 */
  timers?: { set: (fn: () => void, ms: number) => unknown; clear: (h: unknown) => void }
}

export interface StartReceipt {
  readonly requestId: string
  readonly phase: () => ReceiptPhase
  /** 帧已经发出去了：sending → waiting，开始计时。 */
  sent: () => void
  /** 喂一条回执（session.started / session.error）。不属于这个 requestId 的返回 false。 */
  feedOutcome: (outcome: SessionStarted | SessionError) => boolean
  /** 喂当前机群会话快照。 */
  feedSessions: (sessions: readonly Session[]) => void
  /** 用户改了表单或再点开始：作废，之后的回执一概不认。 */
  invalidate: () => void
}

export function startReceipt(opts: ReceiptOptions): StartReceipt {
  const timers = opts.timers ?? {
    set: (fn: () => void, ms: number) => setTimeout(fn, ms),
    clear: (h: unknown) => clearTimeout(h as ReturnType<typeof setTimeout>),
  }
  let phase: ReceiptPhase = 'sending'
  let sawError = false
  let landed = false
  let dead = false
  let slowTimer: unknown = null
  let unconfirmedTimer: unknown = null
  let lateTimer: unknown = null

  const set = (next: ReceiptPhase) => {
    if (phase === next) return
    phase = next
    opts.onPhase(next)
  }
  const clearAll = () => {
    for (const h of [slowTimer, unconfirmedTimer, lateTimer]) if (h !== null) timers.clear(h)
    slowTimer = unconfirmedTimer = lateTimer = null
  }
  const land = (sessionId: string) => {
    if (landed || dead || !sessionId) return
    landed = true
    const late = phase === 'failed'
    clearAll()
    set('landing')
    opts.onLanding(sessionId, { lateAfterFailure: late })
  }

  function legacyMatch(s: Session): boolean {
    const t = opts.target
    if (t.serverId) return s.serverId === t.serverId && (s.kind === 'ssh' || s.kind === 'shell')
    if (s.machineId !== t.machineId || normalizeWorkspace(s.workspace) !== normalizeWorkspace(t.workspace)) return false
    if (t.shell) return s.kind === 'shell' || s.agent === 'shell'
    return s.kind !== 'shell' && s.agent === t.agent
  }

  return {
    requestId: opts.requestId,
    phase: () => phase,
    sent() {
      if (dead || landed || phase !== 'sending') return
      set('waiting')
      slowTimer = timers.set(() => {
        if (!dead && !landed && phase === 'waiting') set('slow')
      }, SLOW_MS)
      unconfirmedTimer = timers.set(() => {
        if (!dead && !landed && (phase === 'waiting' || phase === 'slow')) set('unconfirmed')
      }, UNCONFIRMED_MS)
    },
    feedOutcome(outcome) {
      if (dead || outcome.requestId !== opts.requestId) return false
      if ('message' in outcome) {
        if (landed) return true // 已经成功收口：迟到的错误作废
        sawError = true
        clearAll()
        set('failed')
        lateTimer = timers.set(() => {
          // 窗口过了：失败成为定论，之后的成功证据不再认。
          if (phase === 'failed') dead = true
        }, LATE_SUCCESS_MS)
        opts.onError?.(outcome)
        return true
      }
      land(outcome.sessionId)
      return true
    },
    feedSessions(sessions) {
      if (dead || landed) return
      const byId = sessions.find((s) => s.startRequestId === opts.requestId)
      if (byId) {
        land(byId.id)
        return
      }
      if (sawError) return
      const fresh = sessions.filter((s) => !opts.baselineSessionIds.has(s.id) && !s.startRequestId && legacyMatch(s))
      if (fresh.length === 1) land(fresh[0]!.id)
    },
    invalidate() {
      dead = true
      clearAll()
    },
  }
}

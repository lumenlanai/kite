import { computed, onScopeDispose, reactive, ref, toValue, watch, type MaybeRefOrGetter } from 'vue'
import type { ConvEntry, ConvSource } from '../stores/conv'
import { CONV_RECORD_ARRIVAL_WINDOW_MS, type SessionPhaseValue } from '../wire/events'

// 对话页的状态：六态（加载中 / 恢复中 / 空 / 读取失败 / 恢复失败 / 超时）由这一个函数按行序算出，
// ChatPane 与 ChatView 共用同一套对话页状态。
//   · 恢复中：从点「继续」（或看到对话在续接）到首屏可读之间，页面始终有字，不是空白；
//     10 秒起带已等时长，60 秒起换成「超时」说明；续接失败给原因与「再试一次」。
//   · 空与失败分开：直播里就绪后 0 条且不是续接 = 空；记录里读到一份 0 条的记录 = 空；只有请求用尽 / 被拒 / 记录真的读不出来才是失败。

/** 已等多少秒起显示时长。 */
export const RESUME_WAITED_SHOWN_SEC = 10
/** 已等多少秒起算超时（与 relay 的续接送话启动时限、记录到达时限同一个数）。 */
export const RESUME_SLOW_SEC = CONV_RECORD_ARRIVAL_WINDOW_MS / 1000

export type ConvPageState = 'resumeFailed' | 'loadFailed' | 'resumeSlow' | 'resuming' | 'loading' | 'empty' | 'gone' | 'ready'

interface ResumeMark {
  startedAt: number
  failedCode?: string
}
// 换页不丢：ChatRecordBar（点「继续」）写，ChatPane 读；别处发起的续接由 ChatPane 首次看到时补记。
const resumes = reactive<Record<string, ResumeMark>>({})
// 每个对话最近一次见到的阶段：记录页（对话已结束）换成直播页时，新挂上的页面靠它认出「刚从已结束续上」。
const seenPhase: Record<string, SessionPhaseValue | undefined> = {}

export function markResumeStarted(sessionId: string) {
  resumes[sessionId] = { startedAt: Date.now() }
}
export function markResumeFailed(sessionId: string, code: string) {
  resumes[sessionId] = { startedAt: resumes[sessionId]?.startedAt ?? Date.now(), failedCode: code }
}
/** 这个对话最近一次续接失败的码（没有就是空串）。 */
export function resumeFailedCode(sessionId: string): string {
  return resumes[sessionId]?.failedCode ?? ''
}
export function clearResume(sessionId: string) {
  delete resumes[sessionId]
}

const FAIL_KEYS: Record<string, 'native_missing' | 'workspace_missing' | 'machine_offline' | 'full'> = {
  resume_no_context: 'native_missing',
  resume_no_record: 'native_missing',
  native_missing: 'native_missing',
  workspace_missing: 'workspace_missing',
  machine_offline: 'machine_offline',
  concurrent_limit: 'full',
}
/** 续接失败码对应的原因句（`history.continue.fail.*` 五句之一；认不出的走 other 兜底，码不外露）。 */
export function resumeFailKey(code: string): 'history.continue.fail.native_missing' | 'history.continue.fail.workspace_missing' | 'history.continue.fail.machine_offline' | 'history.continue.fail.full' | 'history.continue.fail.other' {
  return `history.continue.fail.${FAIL_KEYS[code] ?? 'other'}`
}

const NATIVE_UNAVAILABLE = 'native_history_unavailable'

export interface ConvPageInput {
  source: MaybeRefOrGetter<ConvSource>
  sid: MaybeRefOrGetter<string>
  phase: MaybeRefOrGetter<SessionPhaseValue | undefined>
  entry: MaybeRefOrGetter<ConvEntry | undefined>
  /** 会话上 relay 带来的「续接中途失败」码。 */
  resumeFailure?: MaybeRefOrGetter<string | undefined>
}

export function useConvPageState(input: ConvPageInput) {
  const sid = () => toValue(input.sid)
  const isRecord = () => toValue(input.source) === 'record'
  const now = ref(Date.now())
  const mark = computed(() => resumes[sid()])

  // 认出续接：① 刚从「已结束」进入启动中；② 首次看到「原生历史还读不到」。点「继续」的那一页已经由 ChatRecordBar 记过。
  watch(
    () => [sid(), toValue(input.phase)] as const,
    ([id, phase]) => {
      if (isRecord()) seenPhase[id] = 'ended'
      if (phase === 'preparing' && seenPhase[id] === 'ended' && !resumes[id]) markResumeStarted(id)
      if (phase) seenPhase[id] = phase
    },
    { immediate: true },
  )
  watch(
    () => toValue(input.entry)?.support?.reason === NATIVE_UNAVAILABLE,
    (hit) => {
      if (hit && !isRecord() && !resumes[sid()]) markResumeStarted(sid())
    },
    { immediate: true },
  )
  // 续接途中 daemon 报错：relay 把原因放在会话上，记成失败（relay 下次续接才清，页面这里记住才不会被覆盖）。
  watch(
    () => toValue(input.resumeFailure),
    (code) => {
      if (code && resumes[sid()]) markResumeFailed(sid(), code)
    },
    { immediate: true },
  )

  // 「恢复中」的触发：启动中；或已就绪但历史还读不到；或首屏还没取到。
  const resumingNow = computed(() => {
    if (!mark.value || mark.value.failedCode) return false
    const e = toValue(input.entry)
    if (toValue(input.phase) === 'preparing') return true
    if (isRecord()) return false
    if (!e?.hydrated) return !e?.loadFailed && !e?.unavailable
    return e.items.length === 0 && e.support?.reason === NATIVE_UNAVAILABLE
  })
  // 恢复过去了（首屏可读）：记号清掉，页面回到普通对话。
  watch(
    () => !!mark.value && !mark.value.failedCode && !isRecord() && !resumingNow.value && toValue(input.phase) !== 'preparing' && !!toValue(input.entry)?.hydrated,
    (done) => {
      if (done) clearResume(sid())
    },
    { immediate: true },
  )

  const elapsedSec = computed(() => (mark.value ? Math.max(0, Math.floor((now.value - mark.value.startedAt) / 1000)) : 0))
  // 计时器只在「恢复中 / 超时」时开。
  let timer: ReturnType<typeof setInterval> | null = null
  const stopTimer = () => {
    if (timer) clearInterval(timer)
    timer = null
  }
  watch(
    resumingNow,
    (on) => {
      stopTimer()
      if (!on) return
      now.value = Date.now()
      timer = setInterval(() => (now.value = Date.now()), 1000)
    },
    { immediate: true },
  )
  onScopeDispose(stopTimer)

  const state = computed<ConvPageState>(() => {
    const e = toValue(input.entry)
    const record = isRecord()
    if (mark.value?.failedCode) return 'resumeFailed'
    const u = e?.unavailable
    if (record ? u === 'record_failed' || u === 'machine_offline' || u === 'conversation_unsupported' || !!e?.loadFailed : !!e?.loadFailed) return 'loadFailed'
    if (resumingNow.value) return elapsedSec.value >= RESUME_SLOW_SEC ? 'resumeSlow' : 'resuming'
    if (record && (u === 'record_missing' || u === 'session_gone')) return 'gone'
    if (record ? u === 'record_pending' || !(e?.hydrated) : toValue(input.phase) === 'preparing' || !e?.hydrated) return 'loading'
    if (e!.items.length === 0 && (record || e!.support?.reason !== NATIVE_UNAVAILABLE)) return 'empty'
    return 'ready'
  })

  return { state, elapsedSec, failCode: computed(() => mark.value?.failedCode ?? '') }
}

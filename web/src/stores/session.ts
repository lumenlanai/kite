import { humanizeError, sessionErrorText } from '../api/errors'
import { defineStore } from 'pinia'
import { t } from '../i18n'
import { reactive, ref } from 'vue'
import { useFleetStore } from './fleet'
import { useOpPasswordStore } from './opPassword'
import { useUsageGate } from '@lumenlanai/kite-web/hooks'
import { useGitStatusStore } from './gitStatus'
import type { Frame, SessionKillResult, SessionPermissionSwitch } from '../wire/events'
import type { Session } from '../wire/view'
import { hasVisibleInput, parseInputRecord } from '../util/termInputRecord'
import { isInputNoticeCode } from '../util/termReports'
import { useSessionPhaseStore } from './sessionPhase'
import { useConvStore } from './conv'
import { useDecisionsStore } from './decisions'
import { mergeUnapplied, type Unapplied } from '../util/unapplied'

// 计费 / 配额类 session.error code：到期锁新建/锁输入、机器降量受限、并发/流量软限。
// 这些不是「起会话技术失败」，而是「该付费/该续费」——走持久升级引导弹窗（ent.upgrade 驱动，不被他会话
// term.output 清），而非会被 clearStartupBanner 抹掉的异步 globalError 横幅。会话详情面板亦复用本表判 CTA。

import type {
  ErrorEvent,
  SessionDone,
  SessionFileEvent,
  SessionStarted,
  SessionUnapplied,
  UnappliedDetail,
  SessionError,
  SessionHistoryState,
  SessionSuspended,
  TermMenu,
  TermOutput,
  TermSize,
  TermSnapshotResponse,
  ToolCall,
  ToolResult,
  TodoItem,
  TodoUpdate,
  TurnDelta,
  TurnDone,
  TurnStarted,
} from '../wire/events'

// 一个会话的用量快照：随每个 turn 收尾的 turn.done 刷新。
// 单 turn 字段记最近一轮（claude total_cost_usd 已是会话累计成本，contextUsed 是当前上下文占用）；
// cumulative* 累计本会话各 turn 的 token 之和（claude usage 是每 turn 增量，累加得会话总量）。
export interface SessionUsage {
  // provider 是否真上报过 usage/成本/上下文字段。Codex TUI 仅有空 turn.done 时为 false。
  reported: boolean
  // 最近一个 turn 的快照。
  inputTokens: number
  outputTokens: number
  cacheReadTokens: number
  cacheCreationTokens: number
  totalCostUsd: number // claude total_cost_usd（会话累计成本，非单 turn）
  contextWindow: number // 模型上下文窗口总量
  contextUsed: number // 当前进上下文的 token 数（input+cacheRead+cacheCreation）
  // 会话累计（各 turn token 之和）。
  cumulativeInputTokens: number
  cumulativeOutputTokens: number
  turns: number // 已收尾 turn 数
}

export type SessionKillPhase = 'sending' | 'waiting' | 'completed' | 'unconfirmed' | 'failed'
export interface SessionKillState {
  requestId: string
  phase: SessionKillPhase
  message?: string
}

function emptyUsage(): SessionUsage {
  return {
    reported: false,
    inputTokens: 0,
    outputTokens: 0,
    cacheReadTokens: 0,
    cacheCreationTokens: 0,
    totalCostUsd: 0,
    contextWindow: 0,
    contextUsed: 0,
    cumulativeInputTokens: 0,
    cumulativeOutputTokens: 0,
    turns: 0,
  }
}

// 会话临时文件面板的一条条目：会话作用域临时 OSS 空间里的一件上/下行文件。
// 源自 session.file.event（transferring/done 落项，deleted 移除）；deleted 态不入表（只用于删条目）。
export interface SessionFileEntry {
  name: string
  direction: 'up' | 'down'
  size: number
  status: 'transferring' | 'done'
  kind?: string
  /** 传输时刻（毫秒）。老 daemon 不带时刻时退回收到这一帧的时刻。 */
  at: number
  /** 这次传输的对端机器（发起侧是目标机、承接侧是发起机）。 */
  peer?: string
  /** 中转位引用：有它才谈得上预览。 */
  ref?: string
}

/**
 * 面板上真正显示的一行。
 *
 * 一次跨机传输在两端各发一条事件（发起端上行、接收端下行），面板过去照单全收 → 同一个文件占两行，
 * 用户的原话是「传输会发送两遍，没必要，有来肯定有往」。这里按文件名把两条合成一行：方向标 `⇅`，
 * 时间取最近的一次，只要还有一端在传就仍算在传。
 */
export interface SessionFileRow {
  name: string
  direction: 'up' | 'down' | 'both'
  size: number
  status: 'transferring' | 'done'
  kind?: string
  at: number
  peer?: string
  ref?: string
}

// 会话流里的一行（映射原型 session.html 的 .row 各形态）。
// tool 行存 toolKind（语义 key），人读 label 在渲染时经 i18n 翻译——保证切 locale 即时刷新。
type StreamRowContent =
  | { kind: 'user'; text: string; shot?: { name: string; url?: string } }
  | { kind: 'tool'; glyph: string; toolKind: string; target: string }
  // 工具执行结果：默认折叠、点开看真实 stdout/diff/读取内容。
  // output/diff=截断后的展示片段；truncated 时可经 dataRef 拉全文（fullText 缓存已拉到的全文）。
  | {
      kind: 'toolResult'
      isError?: boolean
      output?: string
      diff?: string
      truncated?: boolean
      fullBytes?: number
      dataRef?: string
      expanded?: boolean
      fullText?: string
    }
  | { kind: 'delta'; text: string }
  | { kind: 'error'; text: string }
  // 会话已结束的终止行（session.done / 机器离线）：带结束时间 + code，UI 据此显示「已结束」。
  | { kind: 'ended'; code?: string; message?: string; at: string }

// historyPage 标记由反向窗口投影出的可淘汰行；sourceSeq 范围让最新页重建时
// 能移除与 live 行重叠的内容。local user 行和真正的新 live 行不冒充历史页。
export type StreamRow = StreamRowContent & {
  historyPage?: true
  sourceSeqStart?: number
  sourceSeqEnd?: number
}

// b64ToBytes 把 term.output 的 base64 解成字节：xterm term.write 接 Uint8Array，
// 内部按 UTF-8 解码渲染（CJK 正确）。比解成 string 更忠实（避免字符集二次转换）。
function b64ToBytes(b64: string): Uint8Array {
  const bin = atob(b64)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out
}

// glyph 是符号不翻；label 文字按 toolKind 走 i18n（t('kind.<k>')）。
const KIND_GLYPH: Record<string, string> = {
  read: '●',
  edit: '✎',
  write: '✎',
  exec: '▷',
  other: '●',
}

export type InputRecordKind = 'notSent' | 'unconfirmed'
/** 输入记录的一条：一次输入（own）或一整行；kind 是这次失败的种类。 */
export interface InputRecordEntry { id: string; raw: string; kind: InputRecordKind; seq: number; own: boolean }
const MAX_INPUT_RECORDS = 30

// 会话流状态：按 sessionId 存事件行 + 运行态。
export const useSessionStore = defineStore('session', () => {
  // Native terminal input has no canonical draft. Keep exactly what this page
  // sent (including editing keys) for manual recovery; never replay it automatically.
  // 记录按「一次输入」分条：一次发出多个字符的输入（粘贴、注入）各占一条；
  // 逐个敲出来的字符与回车属于「正在输入的那一行」，同一行只占一条（该行整行重发时替换掉它名下的单条）。
  const nativeInputRecovery = reactive<Record<string, InputRecordEntry[]>>({})
  const nativeInputJournal = new Map<string, { current: string; last: string; seq: number; snapSeq: number }>()
  let inputEntrySeq = 0
  function rememberNativeInput(sid: string, data: string) {
    const entry = nativeInputJournal.get(sid) ?? { current: '', last: '', seq: 0, snapSeq: 0 }
    entry.snapSeq = entry.seq
    if (data === '\r' || data === '\r\n') {
      entry.last = entry.current + data
      entry.current = ''
      entry.seq++
    } else entry.current += data
    nativeInputJournal.set(sid, entry)
    return entry.current || entry.last
  }
  /** 最近一次 rememberNativeInput 返回的快照属于哪一行。 */
  function inputLineSeq(sid: string): number {
    return nativeInputJournal.get(sid)?.snapSeq ?? 0
  }
  function recoverNativeInput(sid: string, snapshot?: string, opts: { kind?: InputRecordKind; seq?: number; own?: string } = {}) {
    const entry = nativeInputJournal.get(sid)
    if (!entry) return
    const kind = opts.kind ?? 'notSent'
    // This is an input record, not an inferred reconstruction of the CLI's draft or a ready-to-replay command.
    // Keep the raw bytes; the record bar renders them readable. A record with no visible text has nothing to recover.
    const list = nativeInputRecovery[sid] ?? []
    if (opts.own !== undefined) {
      if (!hasVisibleInput(parseInputRecord(opts.own))) return
      list.push({ id: `s${++inputEntrySeq}`, raw: opts.own, kind, seq: opts.seq ?? entry.snapSeq, own: true })
    } else {
      const raw = snapshot ?? (entry.current || entry.last)
      if (!hasVisibleInput(parseInputRecord(raw))) return
      const seq = opts.seq ?? (entry.current ? entry.seq : entry.seq - 1)
      for (let i = list.length - 1; i >= 0; i--) if (list[i].seq === seq && (list[i].own || list[i].id === `l${seq}`)) list.splice(i, 1)
      list.push({ id: `l${seq}`, raw, kind, seq, own: false })
    }
    if (list.length > MAX_INPUT_RECORDS) list.splice(0, list.length - MAX_INPUT_RECORDS)
    nativeInputRecovery[sid] = list
  }
  function dismissNativeInputRecovery(sid: string) { delete nativeInputRecovery[sid] }
  function clearNativeInputJournal() { nativeInputJournal.clear(); for (const sid of Object.keys(nativeInputRecovery)) delete nativeInputRecovery[sid] }
  const rows = reactive<Record<string, StreamRow[]>>({})
  const running = reactive<Record<string, boolean>>({})
  // 挂起·可重连态（[修 #13]）：daemon 离线但会话槽未真结束——web 显「离线·重连中」而非「已结束」。
  // session.suspended 置 true（同时 running=false）；session.started（复活）/ session.done（真结束）清 false。
  const suspended = reactive<Record<string, boolean>>({})
  const killStates = reactive<Record<string, SessionKillState | undefined>>({})

  // 换模式：帧到达后的切换中状态（null = 已有结论，盖过快照里可能还没更新的那份），以及本页看到的成功记录（对话里的分隔行）。
  const permissionSwitches = reactive<Record<string, SessionPermissionSwitch | null>>({})
  const modeSwitched = reactive<Record<string, SessionPermissionSwitch[]>>({})
  function applyPermissionSwitch(f: SessionPermissionSwitch) {
    permissionSwitches[f.sessionId] = f.state === 'switching' ? f : null
    if (f.state === 'switched') modeSwitched[f.sessionId] = [...(modeSwitched[f.sessionId] ?? []), f]
    useDecisionsStore().notePermissionSwitchResult(f)
  }
  /** 对话现在是否正在换模式：以帧为准，本页还没收到帧时看快照。 */
  function permissionSwitchOf(session: Pick<Session, 'id' | 'permissionSwitch'>): SessionPermissionSwitch | undefined {
    const live = permissionSwitches[session.id]
    return live === undefined ? session.permissionSwitch : (live ?? undefined)
  }
  const killTimers = new Map<string, ReturnType<typeof setTimeout>>()

  function clearKillTimer(sessionId: string) {
    const timer = killTimers.get(sessionId)
    if (timer) clearTimeout(timer)
    killTimers.delete(sessionId)
  }

  function beginKill(sessionId: string, requestId: string) {
    clearKillTimer(sessionId)
    killStates[sessionId] = { requestId, phase: 'sending' }
    queueMicrotask(() => {
      const state = killStates[sessionId]
      if (state?.requestId === requestId && state.phase === 'sending') state.phase = 'waiting'
    })
    killTimers.set(sessionId, setTimeout(() => {
      const state = killStates[sessionId]
      if (state?.requestId === requestId && (state.phase === 'sending' || state.phase === 'waiting')) {
        state.phase = 'unconfirmed'
      }
    }, 30_000))
  }

  function applyKillResult(result: SessionKillResult) {
    const state = killStates[result.sessionId]
    if (!state || !result.requestId || state.requestId !== result.requestId) return
    if (state.phase === 'completed') return
    if (result.status === 'failed') {
      clearKillTimer(result.sessionId)
      state.phase = 'failed'
      state.message = result.message
      return
    }
    // 会话早已结束（别处先关了）：服务端按成功回，不会再有 session.done，这里直接收尾。
    if (result.code === 'session_already_ended') {
      completeKill(result.sessionId)
      return
    }
    // accepted only acknowledges command receipt; completion remains session.done/snapshot.
    if (state.phase === 'sending') state.phase = 'waiting'
  }

  function completeKill(sessionId: string) {
    const state = killStates[sessionId]
    if (!state) return
    clearKillTimer(sessionId)
    state.phase = 'completed'
  }

  function failKill(sessionId: string, requestId: string, message: string) {
    const state = killStates[sessionId]
    if (!state || state.requestId !== requestId) return
    clearKillTimer(sessionId)
    state.phase = 'failed'
    state.message = message
  }

  function reconcileKillSessions(sessions: Session[]) {
    const byID = new Map(sessions.map((item) => [item.id, item]))
    for (const sessionId of Object.keys(killStates)) {
      const item = byID.get(sessionId)
      if (!item || item.endedAt || (!item.running && !item.suspendedAt)) completeKill(sessionId)
    }
  }
  // 机器树的轻量动作展示阶段：由 relay 权威 turn.started/done 驱动，
  // 只用于让对应 Session 小圆点诚实显示「运行中 / 已完成」。失败、挂起或终止不能伪装成完成。
  type ActivityPhase = 'running' | 'completed'
  const activityPhases = reactive<Record<string, ActivityPhase | undefined>>({})
  // 每会话用量快照：turn.done 刷新，会话详情面板常驻展示。
  const usage = reactive<Record<string, SessionUsage>>({})
  // 每会话当前任务清单：来自 agent TodoWrite，每次全量替换。
  const todos = reactive<Record<string, TodoItem[]>>({})
  // 每会话没生效的设置：起会话时带来的，加上之后才知道的（只加不减）。added 记「新到了几项」、fresh 记是哪几项，会话页据此弹一次提示。
  const unapplied = reactive<Record<string, { value: Unapplied; added: number; fresh?: string[] }>>({})
  // 提示弹过了：同一批不再因为页面重新挂载而再弹。
  function ackUnapplied(sid: string) {
    const entry = unapplied[sid]
    if (entry) entry.added = 0
  }
  // 回放历史时只更新内容、不算「新到」：刷新页面不该再弹一次提示。
  function noteUnapplied(sid: string, options?: string[], details?: UnappliedDetail[], replay = false) {
    if (!options?.length && !details?.length) return
    const { next, fresh } = mergeUnapplied(unapplied[sid]?.value, options, details)
    unapplied[sid] = { value: next, added: replay ? 0 : fresh.length, fresh: replay ? [] : fresh }
  }

  // Relay terminal inbox is at-least-once between "apply" and MarkApplied.  Keep a
  // bounded per-session live seq set at the store boundary so replayed turn.done cannot
  // double-count usage and every other live side effect is idempotent.  History rebuilds
  // remain replayable, but register their seq so a subsequent live duplicate is ignored.
  const appliedLiveSeqs = new Map<string, { seen: Map<number, true> }>()
  const maxAppliedLiveSeqsPerSession = 8192
  const appliedLiveSeqSessionLRU = new Map<string, true>()
  const maxAppliedLiveSeqSessions = 512

  function touchAppliedSeqSession(sid: string) {
    appliedLiveSeqSessionLRU.delete(sid)
    appliedLiveSeqSessionLRU.set(sid, true)
  }

  function registerEventSeq(sid: string, seq: number, fromHistory: boolean): boolean {
    if (!(seq > 0)) return true
    let state = appliedLiveSeqs.get(sid)
    if (!state) {
      state = { seen: new Map<number, true>() }
      appliedLiveSeqs.set(sid, state)
      touchAppliedSeqSession(sid)
      while (appliedLiveSeqSessionLRU.size > maxAppliedLiveSeqSessions) {
        const evicted = appliedLiveSeqSessionLRU.keys().next().value as string | undefined
        if (evicted === undefined) break
        appliedLiveSeqSessionLRU.delete(evicted)
        appliedLiveSeqs.delete(evicted)
      }
    } else touchAppliedSeqSession(sid)
    if (!fromHistory && state.seen.has(seq)) return false
    if (!state.seen.has(seq)) {
      state.seen.set(seq, true)
      while (state.seen.size > maxAppliedLiveSeqsPerSession) {
        const evicted = state.seen.keys().next().value as number | undefined
        if (evicted === undefined) break
        state.seen.delete(evicted)
      }
    }
    return true
  }
  // 最近 fleet.snapshot 明确确认的终态。历史回放中的旧 session.started 不能推翻它；反之当前 fleet
  // 已确认 running 时，历史里同 sid 的 done→resumed started 必须按顺序解除 tombstone。
  const fleetTerminalSessions = new Set<string>()
  // A fleet snapshot that no longer contains a session is an authoritative physical
  // deletion, not merely another terminal state. Keep a separate tombstone so an
  // already-queued frame cannot recreate the removed session.
  const deletedSessions = new Set<string>()
  // Track the fleet independently from loaded session state. A session can be
  // deleted before its sidebar/history was ever opened, so the loaded maps
  // alone cannot discover every authoritative removal.
  let lastFleetSessionIds = new Set<string>()
  let sessionForgetNotify: ((sessionId: string) => void) | null = null

  function setSessionForgetNotify(cb: ((sessionId: string) => void) | null) {
    sessionForgetNotify = cb
  }
  // relay 为 turn.started / turn.done 配对的 generation。乐观计数覆盖本客户端已经发送下一轮、
  // 但 turn.started 回声尚未到达的窗口：此时上一轮迟到 done 也不能收束新一轮子智能体。
  const currentTurnGenerations = new Map<string, string>()
  const optimisticTurnStarts = new Map<string, number>()

  function turnDoneMatchesCurrent(sid: string, generation?: string): boolean {
    // 旧 relay / 旧历史没有 generation，保持原协议可用。
    if (!generation) return true
    // 本客户端已乐观跨入下一轮、权威 started 尚未回声：带 generation 的 done 必属旧轮。
    if ((optimisticTurnStarts.get(sid) ?? 0) > 0) return false
    const current = currentTurnGenerations.get(sid)
    // 热缓存边界可能只回放 done 而缺 started；无本地代际时允许它收束。
    return !current || current === generation
  }

  function settleTurn(sid: string, generation?: string): boolean {
    if (!turnDoneMatchesCurrent(sid, generation)) return false
    if (!generation) {
      // 旧 relay 没有 started 回声；其 legacy done 就是本地乐观轮的唯一闭合点，避免 optimistic
      // 计数跨轮累积，未来升级到带 generation 协议后把所有完成误判成旧轮。
      optimisticTurnStarts.delete(sid)
      currentTurnGenerations.delete(sid)
    }
    return true
  }

  // 已提交的这一轮明确失败：清本地乐观 / 权威 generation，迟到的旧轮 done 不再对得上。
  function failTurn(sid: string) {
    optimisticTurnStarts.delete(sid)
    currentTurnGenerations.delete(sid)
  }

  // WS 断线时，已送 Enter 但尚未收到 turn.started 回声的乐观代际已无法在
  // 新连接上完成配对。只清这些 sid 的 current generation，再清乐观计数；其他
  // 已收到权威 started 的会话保留，等重连 history 对账。
  function resetTurnConnectionState() {
    for (const sid of optimisticTurnStarts.keys()) currentTurnGenerations.delete(sid)
    optimisticTurnStarts.clear()
  }

  // 物理删除会话时清掉本地投影，并保留 tombstone 拦住同一 WS 队列里已在途的旧更新。
  function forgetSession(sid: string) {
    nativeInputJournal.delete(sid)
    delete nativeInputRecovery[sid]
    if (!sid) return
    delete permissionSwitches[sid]
    delete modeSwitched[sid]
    // A physical deletion owns the whole browser-side session projection, not
    // only the sidebar. Clear every retained value that could make a late
    // history/live frame look like a still-existing session.
    delete rows[sid]
    delete running[sid]
    delete suspended[sid]
    delete activityPhases[sid]
    delete usage[sid]
    delete todos[sid]
    delete historyCursor[sid]
    delete currentMenus[sid]
    delete legacyDetached[sid]
    delete ptySizes[sid]
    delete terminalDirectory[sid]
    directoryTails.delete(sid)
    osc7Directories.delete(sid)
    delete sizeOwned[sid]
    sessionFiles.delete(sid)
    appliedLiveSeqs.delete(sid)
    appliedLiveSeqSessionLRU.delete(sid)
    currentTurnGenerations.delete(sid)
    optimisticTurnStarts.delete(sid)
    fleetTerminalSessions.delete(sid)
    deletedSessions.add(sid)
    useConvStore().dropCache(sid)
    sessionForgetNotify?.(sid)
  }

  // fleet.snapshot 是跨重连的父会话权威态：补偿 web 漏收 session.done / suspended，并清理其它标签页
  // 已删除的会话。running 只解除 session 终态屏障；本轮 turn.done 屏障由下一条 turn.started 解除。
  function reconcileFleetSessions(
    sessions: Pick<Session, 'id' | 'running' | 'endedAt' | 'suspendedAt'>[],
  ) {
    const present = new Set(sessions.map((session) => session.id))
    const previouslyKnown = new Set([...lastFleetSessionIds, ...Object.keys(rows), ...Object.keys(todos)])
    for (const sid of previouslyKnown) {
      if (!present.has(sid)) forgetSession(sid)
    }
    lastFleetSessionIds = present
    for (const session of sessions) {
      deletedSessions.delete(session.id)
      // fleet.snapshot 是跨重连会话存活态的权威来源。建连不再主动回放
      // hot session.started 后，必须在这里同步粗粒度 running/suspended，否则长会话
      // 的 TerminalView 会在首次打开时误判「会话不存活」。
      running[session.id] = !!session.running && !session.suspendedAt
      suspended[session.id] = !!session.suspendedAt
      if (session.endedAt || session.suspendedAt) {
        fleetTerminalSessions.add(session.id)
      } else {
        fleetTerminalSessions.delete(session.id)
      }
    }
  }
  // 起会话失败（无 sessionId）的全局错误（claude 未找到 / 未登录 / 启动失败）——
  // 不进会话流（没 sid），由会话视图 / 全局横幅展示。
  const globalError = ref<string>('')
  // 最后一条起会话失败的错误 code：横幅据此渲染「下一步怎么办」可操作指南
  // （agent_not_logged_in / no_bin / pty_spawn_failed …，来自 daemon proc.go / proc_term.go）。
  // 与 globalError（message）并存：清横幅时一并清空，无 code 的错误回落纯文本展示。
  const errorCode = ref<string>('')
  const errorRetryAfterSeconds = ref<number>()
  // 清掉起会话失败的全局横幅（message + code）：仅在有内容时清（幂等、避免
  // 无谓写 reactive 触发刷新）。会话成功活动迹象（term.output 字节流 / session.started）与起新会话请求都调它。
  function clearStartupBanner() {
    if (globalError.value) globalError.value = ''
    if (errorCode.value) errorCode.value = ''
    errorRetryAfterSeconds.value = undefined
  }
  // 每会话「历史已拉到的最大 seq」游标：续拉下一页用（sinceSeq=该游标）。
  // 缺席（undefined）= 尚未拉过历史；存在 = 至少拉过一页，值为已收的末 seq。
  const historyCursor = reactive<Record<string, number>>({})
  // 反向历史窗口向更旧页 prepend 时的视口锚点通知。回放视图在 before 记
  // scrollHeight/scrollTop，DOM 更新后用高度差补 scrollTop，用户眼前那行不跳。
  const historyPrependSubs = new Map<string, Set<(phase: 'before' | 'after') => void>>()

  // 首登激活引导信号：是否收到过**任意**会话的首批 PTY 输出（看见真 TUI 镜像）。
  // applyTermOutputBytes 是 base64 / 二进制两路终端字节的唯一汇点，置一次即可——OnboardingHost watch 它
  // 推进 checklist「网页发指令看真 TUI」。纯信号、与终端渲染解耦（不订阅 termSubs 也置）。
  const sawAnyTermOutput = ref(false)

  // 真·交互 TUI 镜像：term.output PTY 字节 + term.snapshot 补屏的订阅表
  // （sessionId → 回调集合）。TerminalView 挂载时订阅本会话，store 收到即解 base64 推给它 term.write。
  // **非 reactive**——纯字节路由，不进 rows transcript（终端自渲染、有状态序列，进 transcript 会花屏）。
  const termSubs = new Map<string, Set<(data: Uint8Array, seq: number) => void>>()
  // term.snapshot.response 订阅：重连补屏，回调带 lastSeq 供 TerminalView 对 live 去重；
  // cols/rows为快照原生行列（0=旧 daemon 缺省，TerminalView 回落现行为）。
  const termSnapSubs = new Map<string, Set<(data: Uint8Array, lastSeq: number, cols: number, rows: number) => void>>()

  // 当前 CLI 选项菜单（per-session）：daemon 旁路探测的 term.menu 直播态——reactive，供
  // MobileMenuChips computed 响应渲染。**非 transcript 行**：菜单是叠加输入辅助，进 rows 会与终端字节流
  // 打架。Options 为空时清除按钮。原生 TUI 菜单始终是选项的依据。
  const currentMenus = reactive<Record<string, TermMenu | null>>({})
  // 旧版 daemon 发的 conversation_detached（新版 daemon 改报 session.sync_state，状态随会话快照下发）：只认实时帧，
  // 记在内存里；刷新、「重新载入」成功、会话重新启动 / 结束都会清掉，不会凭空出现。
  // 不是会话级失败：进程还在，所以不进红横幅、不收束这一轮；会话重新启动或结束时清掉。
  const legacyDetached = reactive<Record<string, boolean>>({})
  function legacyDetachedOf(sid: string | null | undefined): boolean {
    return !!sid && !!legacyDetached[sid]
  }
  function clearLegacyDetached(sid: string) {
    delete legacyDetached[sid]
  }
  // applyTermMenu 处理一帧 term.menu：有选项即存、空选项即清（菜单消失，web 回落 M1 键条）。
  function applyTermMenu(m: TermMenu | undefined | null) {
    if (!m || !m.sessionId || deletedSessions.has(m.sessionId)) return
    // 按钮条只认「点一下就答」的普通项；自由输入、聊聊这个问题、多选由对话页的提问卡处理，不在这里出按钮。
    const plain = (m.options ?? []).filter((o) => !o.kind)
    currentMenus[m.sessionId] = !m.multi && plain.length ? { ...m, options: plain } : null
  }
  // menuOf 取某会话当前菜单（无则 null）。
  function menuOf(sid: string | null | undefined): TermMenu | null {
    return sid ? currentMenus[sid] ?? null : null
  }
  // clearMenu 清某会话菜单（切会话 / 会话结束时调，避免陈旧 chips 误导）。
  function clearMenu(sid: string | null | undefined) {
    if (sid) currentMenus[sid] = null
  }

  // ── 待填草稿────────────────────────────────────────────────
  //
  // 记忆整理会话已经开着的时候，再点一次入口不该**另起一个**——那会开出一串一模一样的会话。
  // 正确的是切回那一个，并把这次的话头**填进输入框**（不替他按发送：他可能想先改两句）。
  // 草稿取一次就没，避免切来切去反复冒出来。
  const pendingDrafts = reactive<Map<string, string>>(new Map())
  function queueDraft(sessionId: string, text: string) {
    if (!sessionId || !text.trim()) return
    pendingDrafts.set(sessionId, text)
  }
  /** 取走这个会话的待填草稿（取一次就没）。 */
  function takeDraft(sessionId: string): string {
    const draft = pendingDrafts.get(sessionId) ?? ''
    if (draft) pendingDrafts.delete(sessionId)
    return draft
  }

  // ── 会话临时文件面板──
  // sessionFiles：sessionId → (fileKey → 条目)。fileKey = direction+':'+name（同名文件不同方向分开；
  // 同 key 的 transferring→done 原地更新）。随 session.file.event 增量刷新、随 session.history 回灌重建终态。
  const sessionFiles = reactive<Map<string, Map<string, SessionFileEntry>>>(new Map())

  // applySessionFileEvent 处理一帧 session.file.event：
  //  - name 空 + deleted → 清空该会话整个临时文件表（归档 purge 后广播的整体清空）。
  //  - name 非空 + deleted → 删该条目（单文件移除 / 传输失败）。
  //  - 否则 upsert（transferring 落项、done 原地更新状态）。
  function applySessionFileEvent(ev: SessionFileEvent | undefined | null) {
    if (!ev || !ev.sessionId) return
    if (ev.status === 'deleted' && !ev.name) {
      sessionFiles.delete(ev.sessionId)
      return
    }
    if (!ev.name) return // 无名的非清空事件无处落项，诚实丢弃
    const dir: 'up' | 'down' = ev.direction === 'down' ? 'down' : 'up'
    const key = `${dir}:${ev.name}`
    if (ev.status === 'deleted') {
      const cur = sessionFiles.get(ev.sessionId)
      if (cur) {
        cur.delete(key)
        if (cur.size === 0) sessionFiles.delete(ev.sessionId)
      }
      return
    }
    let cur = sessionFiles.get(ev.sessionId)
    if (!cur) {
      cur = new Map()
      sessionFiles.set(ev.sessionId, cur)
    }
    const at = Date.parse(ev.at ?? '')
    cur.set(key, {
      name: ev.name,
      direction: dir,
      size: ev.size ?? 0,
      status: ev.status === 'done' ? 'done' : 'transferring',
      kind: ev.kind || undefined,
      at: Number.isNaN(at) ? Date.now() : at,
      peer: ev.peer || undefined,
      ref: ev.ossRef || undefined,
    })
  }

  // dismissSessionFile 本地移除面板一条条目：Go 侧 wire 无「单文件删除」下行帧，
  // 真正的 OSS 清理随会话归档 purge / 周期 sweep（WS-B）——此处仅本地隐藏该条，不回传、不伪造成功（红线 G1）。
  // 面板一行 = 一次传输（两端合一），因此移除也按文件名把两端一起移除。
  function dismissSessionFile(sid: string | null | undefined, name: string) {
    if (!sid) return
    const cur = sessionFiles.get(sid)
    if (!cur) return
    cur.delete(`up:${name}`)
    cur.delete(`down:${name}`)
    if (cur.size === 0) sessionFiles.delete(sid)
  }

  // sessionFilesOf 取某会话当前临时文件列表（无则空数组），**一次传输一行、最近的在最上面**
  // 同名文件的上行与下行是同一次传输的两端，合成一行。
  function sessionFilesOf(sid: string | null | undefined): SessionFileRow[] {
    const m = sid ? sessionFiles.get(sid) : undefined
    if (!m) return []
    const merged = new Map<string, SessionFileRow>()
    for (const entry of m.values()) {
      const prev = merged.get(entry.name)
      if (!prev) {
        merged.set(entry.name, { ...entry })
        continue
      }
      merged.set(entry.name, {
        name: entry.name,
        direction: prev.direction === entry.direction ? prev.direction : 'both',
        size: Math.max(prev.size, entry.size),
        // 一端传完、另一端还在传，这次传输就还没完 —— 不许提前说「完成」。
        status: prev.status === 'transferring' || entry.status === 'transferring' ? 'transferring' : 'done',
        kind: prev.kind ?? entry.kind,
        at: Math.max(prev.at, entry.at),
        peer: prev.peer ?? entry.peer,
        ref: prev.ref ?? entry.ref,
      })
    }
    return [...merged.values()].sort((a, b) => b.at - a.at)
  }

  // ── PTY 权威尺寸与多端尺寸跟随──
  // ptySizes：sessionId → 最近已知的 PTY 权威行列。来源两处：快照锚定行列（term.snapshot.response 的
  // cols/rows）与他端 resize 的 term.size 通告。reactive——TerminalView follower 态据此钉行列 + CSS 缩放。
  // sizeOwned：本标签页对某会话是否持有「尺寸控制权」。默认无（follower，不 fit-上报）；用户在本端
  // 真实交互（打字/粘贴/移动端草稿发送）即认领；收到他端 term.size（relay 已排除本连接回声）即让位。
  // 语义 = 最后交互者胜——服务端仍是 last-writer-wins，客户端只是「不主动打架」，多端交替观看时
  // SIGWINCH 只在控制权真实交接时发生一次（claude 上游 resize 重绘漏擦残影的触发频率随之归零）。
  const ptySizes = reactive<Record<string, { cols: number; rows: number }>>({})
  const sizeOwned = reactive<Record<string, boolean>>({})

  // applyTermSize 处理他端 resize 的权威尺寸通告：记尺寸 + 本端让位 follower。
  function applyTermSize(ev: TermSize | undefined | null) {
    if (!ev || !ev.sessionId || deletedSessions.has(ev.sessionId)
      || !(ev.cols > 0) || !(ev.rows > 0)) return
    ptySizes[ev.sessionId] = { cols: ev.cols, rows: ev.rows }
    sizeOwned[ev.sessionId] = false
  }
  // notePtySize 汇入快照锚定行列等本地已知的权威尺寸（不动控制权归属）。
  function notePtySize(sid: string | null | undefined, cols: number, rows: number) {
    if (sid && !deletedSessions.has(sid) && cols > 0 && rows > 0) {
      ptySizes[sid] = { cols, rows }
    }
  }
  // claimTermSize 认领尺寸控制权（TerminalView 打字/粘贴、移动端草稿层/键条发送等真实交互处调用）。
  function claimTermSize(sid: string | null | undefined) {
    if (sid) sizeOwned[sid] = true
  }
  function ptySizeOf(sid: string | null | undefined): { cols: number; rows: number } | null {
    return (sid && ptySizes[sid]) || null
  }
  function ownsTermSize(sid: string | null | undefined): boolean {
    return !!(sid && sizeOwned[sid])
  }
  // ── PTY watch 集上报──
  // termSubs 的键集合 = 「正在观看的会话」单一事实源（TerminalView/PiP 挂载即订阅即观看）。集合变化时
  // 同步通知 ws 层全量上报 relay（term.watch），relay 据此只向本连接投递被观看会话的 PTY 字节——没人看的
  // 会话不再挤占共享出站队列（洪峰挤丢可见会话帧 = 残影放大器）也不再空耗带宽。
  // **同步**通知（不去抖）：挂载路径是 订阅 → 上报 watch → 请求快照，三者同一条可靠控制面 FIFO，保证
  // relay 先扩 watch 集再有快照渲染位点，快照后的 live 帧不会被门控误拦（拦了会诱发一次多余 resync）。
  let termWatchNotify: (() => void) | null = null
  function setTermWatchNotify(cb: (() => void) | null) {
    termWatchNotify = cb
  }
  function watchedTermSids(): string[] {
    return [...termSubs.keys()]
  }
  // onTermOutput 订阅某会话的终端字节流（带 seq），返回退订函数（TerminalView onMounted 订阅、onBeforeUnmount 退订）。
  function onTermOutput(sid: string, cb: (data: Uint8Array, seq: number) => void): () => void {
    let set = termSubs.get(sid)
    if (!set) {
      set = new Set()
      termSubs.set(sid, set)
      termWatchNotify?.() // 新会话进 watch 集
    }
    set.add(cb)
    return () => {
      const s = termSubs.get(sid)
      if (!s) return
      s.delete(cb)
      if (s.size === 0) {
        termSubs.delete(sid)
        termWatchNotify?.() // 会话退出 watch 集
      }
    }
  }
  // onTermSnapshot 订阅某会话的重连补屏回包，返回退订函数。
  function onTermSnapshot(
    sid: string,
    cb: (data: Uint8Array, lastSeq: number, cols: number, rows: number) => void,
  ): () => void {
    let set = termSnapSubs.get(sid)
    if (!set) {
      set = new Set()
      termSnapSubs.set(sid, set)
    }
    set.add(cb)
    return () => {
      const s = termSnapSubs.get(sid)
      if (!s) return
      s.delete(cb)
      if (s.size === 0) termSnapSubs.delete(sid)
    }
  }

  const terminalDirectory = reactive<Record<string, { name: string; path: string } | undefined>>({})
  const directoryTails = new Map<string, Uint8Array>()
  const osc7Directories = new Set<string>()
  const directoryDecoder = new TextDecoder()

  function readTerminalDirectory(sid: string, bytes: Uint8Array, snapshot = false) {
    const previous = snapshot ? undefined : directoryTails.get(sid)
    if (!previous && !bytes.includes(27)) return
    const current = useFleetStore().sessions.find((item) => item.id === sid)
    if (current && current.kind !== 'shell' && current.kind !== 'ssh') return
    const data = previous ? new Uint8Array(previous.length + bytes.length) : bytes
    if (previous) { data.set(previous); data.set(bytes, previous.length) }
    let start = -1
    for (let i = 0; i < data.length; i++) {
      if (data[i] === 27 && data[i + 1] === 93) { start = i++; continue }
      if (start < 0 || (data[i] !== 7 && !(data[i] === 27 && data[i + 1] === 92))) continue
      const value = directoryDecoder.decode(data.subarray(start + 2, i))
      const osc7 = value.startsWith('7;')
      let path = ''
      if (osc7) {
        const url = value.slice(2).match(/^file:\/\/[^/]*(\/.*)$/)
        if (url) {
          try { path = decodeURIComponent(url[1]!) } catch { /* Skip invalid escapes. */ }
        }
      } else if (!osc7Directories.has(sid)) {
        path = value.match(/^[02];[^@;]+@[^:;]+:\s*(.+)$/)?.[1] ?? ''
      }
      if (path && !/[\x00-\x1f\x7f]/.test(path) && /^(?:[~\/\\]|[A-Za-z]:[\/\\])/.test(path)) {
        if (osc7) osc7Directories.add(sid)
        const stripped = path.replace(/[\/\\]+$/, '')
        const pieces = stripped.split(/[\/\\]/)
        const name = pieces[pieces.length - 1] || '/'
        if (terminalDirectory[sid]?.path !== path) terminalDirectory[sid] = { path, name }
      }
      start = -1
      if (data[i] === 27) i++
    }
    if (snapshot) return
    if (start < 0 && data[data.length - 1] === 27) start = data.length - 1
    if (start >= 0 && data.length - start <= 512) directoryTails.set(sid, data.slice(start))
    else directoryTails.delete(sid)
  }

  // applyTermOutputBytes 把一段 PTY 字节（带 seq）推给订阅本会话终端的 TerminalView。
  // 两条 transport 共用此口：base64 over JSON（applyEvent 的 term.output 解 base64）与二进制子流
  // （ws.ts dispatchBinary 解二进制帧）都汇到这里——无订阅者（未点开该终端）时丢弃（实时流）。
  function applyTermOutputBytes(sid: string, bytes: Uint8Array, seq: number) {
    if (deletedSessions.has(sid)) return
    // 激活引导信号：收到首批 PTY 字节即「看见真 TUI」，置一次（与有无订阅者无关——
    // 哪怕未点开该终端，字节流到达也算用户已起会话产出）。幂等，热路径只比一个 bool。
    if (!sawAnyTermOutput.value && bytes.length) sawAnyTermOutput.value = true
    // git 卡刷新信号：真 TUI 主路没有 turn.done——「输出归于安静」即一段工作
    // 告一段落。热路径只重置一只定时器（store 内 debounce），零 reactivity 开销。
    if (bytes.length) useGitStatusStore().noteActivity(sid)
    if (bytes.length) readTerminalDirectory(sid, bytes)
    const subs = termSubs.get(sid)
    if (subs && subs.size && bytes.length) {
      for (const cb of subs) cb(bytes, seq)
    }
  }

  function ensure(id: string): StreamRow[] {
    if (!rows[id]) rows[id] = []
    return rows[id]
  }

  function withSourceSeq<T extends StreamRowContent>(row: T, frame: Frame): StreamRow {
    const seq = frame.seq ?? 0
    return seq > 0 ? { ...row, sourceSeqStart: seq, sourceSeqEnd: seq } : row
  }

  // 处理一条来自 relay 的 agent 事件帧。
  function applyEvent(f: Frame, fromHistory = false, suppressTranscript = false) {
    // session.error 可能没有 sessionId（起会话压根没起来）——必须先消费它，不能被空 sid 守卫丢掉
    // （#25 已把 wire/daemon/relay 做好，就差 web 这一环）。
    if (f.type === 'session.error') {
      const se = f.payload as SessionError
      if (se.sessionId && deletedSessions.has(se.sessionId)) return
      // 输入没送到不是会话级错误：不进红横幅、不进会话错误行，旧版本写进历史的同类行回放时也不显示。
      if (isInputNoticeCode(se.code)) return
      if (se.code === 'conversation_detached') {
        if (se.sessionId && !fromHistory) legacyDetached[se.sessionId] = true
        return
      }
      errorRetryAfterSeconds.value = Number.isInteger(se.retryAfterSeconds) && (se.retryAfterSeconds ?? 0) > 0
        ? se.retryAfterSeconds : undefined
      // Saving an operation can fail while the process and its current turn keep running.
      if (se.code === 'session_metadata_save_failed' || se.code === 'approval_resolution_save_failed') {
        if (!suppressTranscript) {
          errorCode.value = se.code
          globalError.value = humanizeError(se.code, t('err.session.saveFailed'))
        }
        return
      }
      // Application tools may be degraded while the conversation continues running.
      if (se.code === 'app_mcp_unavailable' || se.code === 'app_mcp_partial') {
        if (!suppressTranscript) {
          const text = sessionErrorText(se)
          errorCode.value = se.code
          globalError.value = text
          if (se.sessionId) ensure(se.sessionId).push(withSourceSeq({ kind: 'error', text }, f))
        }
        return
      }
      // 任意 session.error 都只能收束为失败，不能让机器树继续显示运行中或误亮已完成。
      if (se.sessionId) delete activityPhases[se.sessionId]
      // 开 shell 是 WS session.start，操作密码门未过 → relay 回
      // session.error(op_password_required)（非 REST 401，guardedFetch 覆盖不到）→ 弹操作密码层让用户设/验，
      // 通过后用户再点开 shell 即在放行窗口内放行。不把它当普通错误横幅渲染。
      if (se.code === 'op_password_required') {
		// Correlated startup attempts are owned by NewWorkComposer, which resumes the exact same
		// request once after the challenge. Legacy uncorrelated clients retain the old global prompt.
		if (se.requestId) return
        void useOpPasswordStore().promptForGate()
        return
      }
      if (se.code && useUsageGate().handleSessionError?.(se.code, se.message || '')) return
      const text = sessionErrorText(se)
      // 记下错误 code：横幅据此渲染可操作指南（无 code 回落纯文本）。
      errorCode.value = se.code ?? ''
      if (se.sessionId) {
        if (!suppressTranscript) ensure(se.sessionId).push(withSourceSeq({ kind: 'error', text }, f))
        // 终端会话只渲染 xterm，会话流 rows[] 不可见——把会话级错误（如图片上传
        // attach_failed）同时冒到全局横幅兜底，否则用户既看不到成功也看不到失败原因（修 #1 次因）。横幅可手动关。
        if (!suppressTranscript) globalError.value = text
        failTurn(se.sessionId)
      } else if (!suppressTranscript) globalError.value = text // 起会话失败、无 sid → 全局展示
      return
    }

    const sid = (f.payload as { sessionId?: string } | undefined)?.sessionId
    if (!sid) return
    // Only a later authoritative fleet.snapshot may make a physically deleted
    // session ID live again. Queued live frames and history (including an old
    // session.started) must never recreate its state.
    if (deletedSessions.has(sid)) return
    if (!registerEventSeq(sid, f.seq ?? 0, fromHistory)) return
    switch (f.type) {
      case 'session.started': {
        // 历史中的旧 started 不得推翻 fleet 已确认的 ended/suspended 终态。
        if (!fromHistory || !fleetTerminalSessions.has(sid)) {
          running[sid] = true
          suspended[sid] = false // 复活清挂起态（[修 #13]）
          if (!fromHistory) useConvStore().allowCache(sid)
        }
        delete legacyDetached[sid] // 重新启动了：之前对不上的说明作废
        {
          const started = f.payload as SessionStarted
          noteUnapplied(sid, started.unappliedOptions, started.unappliedDetails, fromHistory)
        }
        ensure(sid)
        // 起会话成功 → 清掉上一次的全局启动错误横幅 + code。
        clearStartupBanner()
        break
      }
      case 'session.unapplied': {
        const late = f.payload as SessionUnapplied
        noteUnapplied(sid, late.unappliedOptions, late.unappliedDetails, fromHistory)
        break
      }
      case 'turn.started': {
        // relay 在已授权 prompt / TUI Enter 后广播的跨客户端 turn generation；本实例即使不是发送端，
        // 也能解除上一轮 turn.done 屏障。只管子智能体代际，不冒充 daemon 的运行真值。
        applyTurnStarted(sid, (f.payload as TurnStarted).generation)
        break
      }
      case 'turn.delta': {
        const d = f.payload as TurnDelta
        if (!d.text || suppressTranscript) break
        const list = ensure(sid)
        const last = list[list.length - 1]
        if (last && last.kind === 'delta' && !last.historyPage) {
          last.text += d.text
          if ((f.seq ?? 0) > 0) {
            last.sourceSeqStart = last.sourceSeqStart || f.seq
            last.sourceSeqEnd = f.seq
          }
        } else list.push(withSourceSeq({ kind: 'delta', text: d.text }, f))
        break
      }
      case 'tool.call': {
        if (suppressTranscript) break
        const tc = f.payload as ToolCall
        ensure(sid).push(withSourceSeq({
          kind: 'tool',
          glyph: KIND_GLYPH[tc.kind] ?? '●',
          toolKind: tc.kind in KIND_GLYPH ? tc.kind : 'other',
          target: tc.target,
        }, f))
        break
      }
      case 'tool.result': {
        // 工具执行结果：把真实输出 / diff 落成一条可展开行（默认折叠避免刷屏）。
        // 无任何可展示内容（无 output / diff 且非出错）的结果不落行——避免空行刷屏（旧行为本就丢弃）。
        const tr = f.payload as ToolResult
        if ((!tr.output && !tr.diff && !tr.isError) || suppressTranscript) break
        ensure(sid).push(withSourceSeq({
          kind: 'toolResult',
          isError: tr.isError,
          output: tr.output,
          diff: tr.diff,
          truncated: tr.truncated,
          fullBytes: tr.fullBytes,
          dataRef: tr.dataRef,
          expanded: false,
        }, f))
        break
      }
      case 'todo.update': {
        // agent 任务清单全量更新：整张替换（每次都是当前完整清单）。
        const tu = f.payload as TodoUpdate
        todos[sid] = tu.todos ?? []
        break
      }
      case 'session.file.event': {
        // 会话临时文件面板事件：走 applyEvent 而非 ws.ts dispatch，使 live 直播
        // 与 session.history 回灌（applyHistoryPage→applyEvent）同一入口，重开会话即重建面板终态。
        applySessionFileEvent(f.payload as SessionFileEvent)
        break
      }
      case 'term.output': {
        // 真·交互 TUI 镜像的 PTY 字节：解 base64 推给订阅的 TerminalView term.write（带 seq）。
        // **不进 rows transcript**——终端自渲染、有状态序列。无订阅者（未点开该终端）时丢弃（实时流，
        // 重连补屏走 term.snapshot）。
        const to = f.payload as TermOutput
        if (to.dataB64) {
          // 起会话成功的活动迹象：真 TUI 会话起来走字节流通道、
          // 未必触发 session.started → 起会话失败时设的 globalError 不会被 session.started 清，会话成功后
          // 横幅仍挂着。一旦该会话开始有输出字节流（PTY 真在产出）即清掉上一次的启动错误横幅（只清一次）。
          clearStartupBanner()
          applyTermOutputBytes(sid, b64ToBytes(to.dataB64), to.seq ?? 0)
        }
        break
      }
      case 'term.snapshot.response': {
        // 真 TUI 重连补屏回包：解 base64 推给订阅的 TerminalView 一次性重放，带 lastSeq 去重。
        const sn = f.payload as TermSnapshotResponse
        // 补屏即终端已有内容、会话活着——同 term.output，清掉残留的启动错误横幅。
        if (sn.dataB64) clearStartupBanner()
        // 快照锚定行列 = PTY 权威尺寸的本地来源：汇入 ptySizes 供 follower 钉行列。
        if ((sn.cols ?? 0) > 0 && (sn.rows ?? 0) > 0) notePtySize(sid, sn.cols!, sn.rows!)
        const subs = termSnapSubs.get(sid)
        if (sn.dataB64 || subs?.size) {
          const bytes = sn.dataB64 ? b64ToBytes(sn.dataB64) : new Uint8Array(0)
          if (bytes.length) readTerminalDirectory(sid, bytes, true)
          for (const cb of subs ?? []) cb(bytes, sn.lastSeq ?? 0, sn.cols ?? 0, sn.rows ?? 0)
        }
        break
      }
      case 'turn.done': {
        // 一个 turn（一问一答轮次）完成：会话**仍存活**、可接下一句。
        // 保持 running=true（Composer 继续可用）、**不**落 ended 行、**不**置只读——
        // 真结束唯由 session.done（进程死 / kill）触发。下一条 prompt 的 user 行天然分隔两轮。
        ensure(sid)
        // 累计 / 记录本 turn 用量。
        const done = f.payload as TurnDone
        const noAgent = done.code === 'no_agent_turn'
        if (!noAgent) recordUsage(sid, done)
        useSessionPhaseStore().applyTurnDone(done)
        // 仅当前 generation 的完成能结束本轮 / 设置子智能体屏障。旧轮迟到 done 仍保留其用量，
        // 但不能把已开始的新轮误判完成，也不能把新轮后续 active update 全挡掉。
        if (settleTurn(sid, done.generation)) {
          if (noAgent) {
            delete activityPhases[sid]
          } else {
            activityPhases[sid] = 'completed'
            // git 卡刷新信号：当前 headless 轮明确结束才标 stale。
            useGitStatusStore().markStale(sid)
          }
        }
        break
      }
      case 'session.suspended': {
        // 挂起·可重连（[修 #13]）：daemon 离线但会话未真结束——置 suspended、running=false，但**不**落 ended 行、
        // 不进永久只读。daemon 回来经 session.started 复活。
        const su = f.payload as SessionSuspended
        running[sid] = false
        suspended[sid] = true
        if (activityPhases[sid] === 'running') delete activityPhases[sid]
        void su
        break
      }
      case 'session.done': {
        const dn = f.payload as SessionDone
        if (!fromHistory) useConvStore().dropCache(sid) // 对话结束：浏览器里存的进行中缓存不再有用
        running[sid] = false
        suspended[sid] = false // 真结束清挂起态（[修 #13]）
        // session.done 本身不是一次成功动作：仅保留先前已有的 completed，正在运行时退出则清掉。
        if (activityPhases[sid] === 'running') delete activityPhases[sid]
        completeKill(sid)
        delete legacyDetached[sid]
        currentMenus[sid] = null // 会话结束清 CLI 菜单 chips（避免陈旧叠加）
        // 落终止行（结束时间 + code）：已结束会话只读回看时一眼可见「已结束」。
        const list = ensure(sid)
        const last = list[list.length - 1]
        if (!suppressTranscript && (!last || last.kind !== 'ended')) {
          list.push(withSourceSeq({ kind: 'ended', code: dn.code, message: dn.message, at: new Date().toISOString() }, f))
        }
        break
      }
      case 'error': {
        if (suppressTranscript) break
        const e = f.payload as ErrorEvent
        ensure(sid).push(withSourceSeq({ kind: 'error', text: e.message }, f))
        break
      }
    }
  }

  // 记录 / 累计一个 turn 的用量。
  //  - 单 turn 快照字段（contextUsed / contextWindow / totalCostUsd）取最新一轮覆盖；
  //    claude total_cost_usd 已是**会话累计成本**、contextUsed 是**当前**上下文占用，覆盖即对。
  //  - cumulative* 把各 turn 的 input/output token 累加（claude usage 是每 turn 增量）。
  //  - usage 段缺省（如 codex/opencode 暂未透出）时只累计 turns，不污染 token 计数。
  function recordUsage(sid: string, td: TurnDone) {
    const cur = usage[sid] ?? emptyUsage()
    cur.turns += 1
    if (
      !!td.usage ||
      td.totalCostUsd !== undefined ||
      td.contextWindow !== undefined ||
      td.contextUsed !== undefined
    ) {
      cur.reported = true
    }
    if (td.totalCostUsd !== undefined) cur.totalCostUsd = td.totalCostUsd
    if (td.contextWindow !== undefined && td.contextWindow > 0) cur.contextWindow = td.contextWindow
    if (td.contextUsed !== undefined) cur.contextUsed = td.contextUsed
    const u = td.usage
    if (u) {
      cur.inputTokens = u.inputTokens ?? 0
      cur.outputTokens = u.outputTokens ?? 0
      cur.cacheReadTokens = u.cacheReadTokens ?? 0
      cur.cacheCreationTokens = u.cacheCreationTokens ?? 0
      cur.cumulativeInputTokens += u.inputTokens ?? 0
      cur.cumulativeOutputTokens += u.outputTokens ?? 0
    }
    usage[sid] = cur
  }

  // 某会话的用量快照（无数据返回零值快照，UI 只据 reported 判断是否有真数据）。
  function usageOf(sid: string | null | undefined): SessionUsage {
    return sid ? usage[sid] ?? emptyUsage() : emptyUsage()
  }

  // 下一轮子智能体 generation 的统一入口：relay turn.started 让所有客户端同源解锁；发送端的
  // 真 TUI Enter 先乐观调用以免等待回声。这里只解除屏障，不冒充 daemon 的运行真值。
  function noteUserTurnStart(sid: string) {
    if (!sid) return
    // 用户明确跨入下一轮时，先收束任何上一轮遗留 active；不能只在已经看到 turn.done 时做，
    // 否则“新 started 先到、旧 done 后到”的竞态会让两代混在同一 active 清单里。
    optimisticTurnStarts.set(sid, (optimisticTurnStarts.get(sid) ?? 0) + 1)
  }

  function applyTurnStarted(sid: string, generation?: string) {
    if (!sid) return
    const optimistic = optimisticTurnStarts.get(sid) ?? 0
    if (optimistic > 0) {
      if (optimistic === 1) optimisticTurnStarts.delete(sid)
      else optimisticTurnStarts.set(sid, optimistic - 1)
    } else {
      // 其它客户端或历史回放触发的新轮，没有本地乐观边界，需在权威 started 到达时收束旧轮。
    }
    if (generation) currentTurnGenerations.set(sid, generation)
    else currentTurnGenerations.delete(sid)
    activityPhases[sid] = 'running'
  }

  function activityPhaseOf(sid: string | null | undefined): ActivityPhase | undefined {
    return sid ? activityPhases[sid] : undefined
  }

  // 某会话当前任务清单。
  function todosOf(sid: string | null | undefined): TodoItem[] {
    return sid ? todos[sid] ?? [] : []
  }

  // 关闭全局启动错误横幅：message 与 code 一并清空，保持两者一致。
  function dismissError() {
    clearStartupBanner()
  }

  function rowsOf(sid: string | null | undefined): StreamRow[] {
    return sid ? rows[sid] ?? [] : []
  }

  function isRunning(sid: string | null | undefined): boolean {
    return sid ? !!running[sid] : false
  }

  // 挂起·可重连（[修 #13]）：daemon 离线但会话未真结束，web 显「离线·重连中」而非「已结束」。
  function isSuspended(sid: string | null | undefined): boolean {
    return sid ? !!suspended[sid] : false
  }

  // legacy history.page 兼容判定；新选择链统一由 SessionHistoryWindows 反向预热。
  // 保留旧语义供旧调用方：仅已结束且本地为空时请求正向首页。
  function needsHistory(sid: string | null | undefined): boolean {
    if (!sid) return false
    if (running[sid]) return false
    return historyCursor[sid] === undefined && rowsOf(sid).length === 0
  }

  // 历史续拉游标：返回某会话「已拉到的末 seq」（undefined=未拉过，首页从 0 拉）。
  function historyCursorOf(sid: string): number {
    return historyCursor[sid] ?? 0
  }

  // 是否已开始拉过历史（首页是否已请求）——ws.ts 据此区分「首次拉」与「续拉下一页」。
  function historyStarted(sid: string): boolean {
    return historyCursor[sid] !== undefined
  }

  // 回灌一页历史 transcript：把本页帧按序喂进 applyEvent，并推进续拉游标到 nextSeq。
  // 空页（无更多历史）也推进游标占位（记为已拉过），避免反复从头拉。
  function applyHistoryPage(sid: string, frames: Frame[], nextSeq: number) {
    if (!sid || deletedSessions.has(sid)) return
    ensure(sid)
    for (const f of frames) applyEvent(f, true)
    // 旧历史可能包含 turn.done / session.done 后才落库的 rollout 尾帧；整页回放后重新施加父级终态，
    // terminal 优先于正常 turn 完成。映射只动 active，vendor 已给的 completed/interrupted 不受损。
    const prev = historyCursor[sid] ?? 0
    historyCursor[sid] = Math.max(prev, nextSeq)
  }

  // 新反向窗口把「最新状态恢复」与「可淘汰 transcript 页」拆开：这里仅回放
  // stateful 副作用，禁止向 rows 追加历史行；rows 由 replaceHistoryWindowPages
  // 按当前 1–4 个缓存页整体重建。
  function applyHistoryWindowState(sid: string, frames: Frame[], newestSeq: number) {
    if (!sid || deletedSessions.has(sid)) return
    ensure(sid)
    for (const frame of frames) applyEvent(frame, true, true)
    historyCursor[sid] = Math.max(historyCursor[sid] ?? 0, newestSeq)
  }

  function applyHistoryStateSnapshot(sid: string, state: SessionHistoryState, omitted: string[] = []) {
    if (!sid || !state || deletedSessions.has(sid)) return
    const unavailable = new Set(omitted)

    // history.state 是完整替换快照，不是 patch。缺省且未 omitted = 已知为空；
    // omitted = repo 失败/超顶/信封装不下。后者同样撤掉旧值，宁可面板暂无数据，
    // 不继续显示上一连接的 active 子智能体/文件/用量冒充当前真值。
    if (!state.todo || unavailable.has('todo')) delete todos[sid]
    else todos[sid] = state.todo.value.todos ?? []

    sessionFiles.delete(sid)
    if (state.files && !unavailable.has('files')) {
      for (const file of state.files.files ?? []) applySessionFileEvent(file)
    }

    if (!state.usage || unavailable.has('usage')) {
      delete usage[sid]
    } else {
      usage[sid] = {
        reported: state.usage.reported,
        inputTokens: state.usage.inputTokens,
        outputTokens: state.usage.outputTokens,
        cacheReadTokens: state.usage.cacheReadTokens,
        cacheCreationTokens: state.usage.cacheCreationTokens,
        totalCostUsd: state.usage.totalCostUsd,
        contextWindow: state.usage.contextWindow,
        contextUsed: state.usage.contextUsed,
        cumulativeInputTokens: state.usage.cumulativeInputTokens,
        cumulativeOutputTokens: state.usage.cumulativeOutputTokens,
        turns: state.usage.turns,
      }
    }
  }

  // raw 页被淘汰时同步移除其可见历史行；local user/live 行保留。若 live 行的
  // relay seq 已被新页覆盖（返回最新端），去掉该重叠行，避免 history+live 双显。
  function replaceHistoryWindowPages(sid: string, pages: Frame[][]) {
    if (!sid || deletedSessions.has(sid)) return
    const seen = new Set<number>()
    const normalizedPages = pages.map((page) => page.filter((frame) => {
      const seq = frame.seq ?? 0
      if (seq <= 0) return true
      if (seen.has(seq)) return false
      seen.add(seq)
      return true
    }))
    const coveredSeqs = seen
    const retainedLive = ensure(sid).filter((row) => {
      if (row.historyPage) return false
      const start = row.sourceSeqStart ?? 0
      const end = row.sourceSeqEnd ?? start
      if (start <= 0 || end <= 0) return true
      for (const seq of coveredSeqs) if (seq >= start && seq <= end) return false
      return true
    })
    const nextHistory = normalizedPages.flatMap((page) => historyRowsFromFrames(page, true))
    const listeners = historyPrependSubs.get(sid)
    for (const cb of listeners ?? []) cb('before')
    rows[sid] = [...nextHistory, ...retainedLive]
    for (const cb of listeners ?? []) cb('after')
  }

  // 后续反向旧页只能补 transcript，不能再经 applyEvent 回放 stateful 帧：
  // 否则旧 todo/session.started 会覆盖最新侧栏和生命周期。
  function prependHistoryFrames(sid: string, frames: Frame[], oldestSeq: number) {
    if (!sid || deletedSessions.has(sid) || !frames.length) return
    const older = historyRowsFromFrames(frames)
    if (!older.length) return
    const listeners = historyPrependSubs.get(sid)
    for (const cb of listeners ?? []) cb('before')
    const current = ensure(sid)
    // 分页边界恰好切在连续 turn.delta 中间时，合并两侧 delta，不造人工换行。
    const tail = older[older.length - 1]
    const head = current[0]
    if (tail?.kind === 'delta' && head?.kind === 'delta') {
      tail.text += head.text
      current.shift()
    }
    rows[sid] = [...older, ...current]
    if (oldestSeq > 0) historyCursor[sid] = Math.max(historyCursor[sid] ?? 0, oldestSeq)
    for (const cb of listeners ?? []) cb('after')
  }

  function onHistoryPrepend(sid: string, cb: (phase: 'before' | 'after') => void): () => void {
    let listeners = historyPrependSubs.get(sid)
    if (!listeners) {
      listeners = new Set()
      historyPrependSubs.set(sid, listeners)
    }
    listeners.add(cb)
    return () => {
      const current = historyPrependSubs.get(sid)
      current?.delete(cb)
      if (current?.size === 0) historyPrependSubs.delete(sid)
    }
  }

  // 只把会话流里真正可见的行从旧帧投影出来。todo/usage/file/
  // lifecycle 均是 stateful，更旧页必须忽略；它们的最新态已由初始两页按 seq
  // 升序回放建立。
  function historyRowsFromFrames(frames: Frame[], markHistoryPage = true): StreamRow[] {
    const out: StreamRow[] = []
    const tagged = (row: StreamRowContent, frame: Frame): StreamRow => {
      const seq = frame.seq ?? 0
      return {
        ...row,
        ...(markHistoryPage ? { historyPage: true as const } : {}),
        ...(seq > 0 ? { sourceSeqStart: seq, sourceSeqEnd: seq } : {}),
      }
    }
    for (const frame of frames) {
      switch (frame.type) {
        case 'turn.delta': {
          const text = (frame.payload as TurnDelta).text
          if (!text) break
          const last = out[out.length - 1]
          if (last?.kind === 'delta') last.text += text
          else out.push(tagged({ kind: 'delta', text }, frame))
          if (last?.kind === 'delta' && (frame.seq ?? 0) > 0) last.sourceSeqEnd = frame.seq
          break
        }
        case 'tool.call': {
          const tc = frame.payload as ToolCall
          out.push(tagged({
            kind: 'tool', glyph: KIND_GLYPH[tc.kind] ?? '●',
            toolKind: tc.kind in KIND_GLYPH ? tc.kind : 'other', target: tc.target,
          }, frame))
          break
        }
        case 'tool.result': {
          const tr = frame.payload as ToolResult
          if (!tr.output && !tr.diff && !tr.isError) break
          out.push(tagged({
            kind: 'toolResult', isError: tr.isError, output: tr.output, diff: tr.diff,
            truncated: tr.truncated, fullBytes: tr.fullBytes, dataRef: tr.dataRef, expanded: false,
          }, frame))
          break
        }
        case 'error':
          out.push(tagged({ kind: 'error', text: (frame.payload as ErrorEvent).message }, frame))
          break
        case 'session.error': {
          const error = frame.payload as SessionError
          if (isInputNoticeCode(error.code) || error.code === 'conversation_detached') break
          out.push(tagged({ kind: 'error', text: sessionErrorText(error) }, frame))
          break
        }
        case 'session.done': {
          const done = frame.payload as SessionDone
          out.push(tagged({
            kind: 'ended', code: done.code, message: done.message, at: new Date().toISOString(),
          }, frame))
          break
        }
      }
    }
    return out
  }

  return {
    nativeInputRecovery, rememberNativeInput, inputLineSeq, recoverNativeInput, dismissNativeInputRecovery, clearNativeInputJournal,
    queueDraft,
    takeDraft,
    rows,
    running,
    killStates,
    usage,
    todos,
    unapplied,
    ackUnapplied,
    globalError,
    errorCode,
    errorRetryAfterSeconds,
    dismissError,
    clearStartupBanner,
    applyEvent,
    beginKill,
    applyKillResult,
    applyPermissionSwitch,
    permissionSwitchOf,
    modeSwitched,
    completeKill,
    failKill,
    reconcileKillSessions,
    noteUserTurnStart,
    activityPhaseOf,
    rowsOf,
    isRunning,
    isSuspended,
    usageOf,
    todosOf,
    forgetSession,
    reconcileFleetSessions,
    resetTurnConnectionState,
    onTermOutput,
    onTermSnapshot,
    setTermWatchNotify,
    setSessionForgetNotify,
    watchedTermSids,
    applyTermMenu,
    menuOf,
    legacyDetachedOf,
    clearLegacyDetached,
    sessionFiles,
    applySessionFileEvent,
    dismissSessionFile,
    sessionFilesOf,
    applyTermSize,
    notePtySize,
    claimTermSize,
    ptySizeOf,
    ownsTermSize,
    clearMenu,
    applyTermOutputBytes,
    terminalDirectory,
    sawAnyTermOutput,
    needsHistory,
    historyCursorOf,
    historyStarted,
    applyHistoryPage,
    prependHistoryFrames,
    applyHistoryWindowState,
    applyHistoryStateSnapshot,
    replaceHistoryWindowPages,
    onHistoryPrepend,
  }
})

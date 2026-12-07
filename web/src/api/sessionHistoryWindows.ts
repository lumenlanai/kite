import type { Frame, SessionHistoryState, SessionHistoryWindow, SessionHistoryWindowFrame } from '../wire/events'

const HISTORY_WINDOW_FRAMES = 128
const HISTORY_WINDOW_BYTES = 128 * 1024
const HISTORY_PREWARM_PAGES = 2
const HISTORY_CACHE_PAGES = 4
const HISTORY_PREFETCH_RATIO = 0.28

type RequestPurpose = 'initial' | 'older' | 'refresh' | 'return-latest' | 'return-warm'

interface CachedPage {
  beforeSeq: number
  window: SessionHistoryWindow
}

interface WindowState {
  pages: CachedPage[]
  inFlightBefore: number | null
  inFlightRequestId: string | null
  inFlightPurpose: RequestPurpose | null
  initialApplied: boolean
  disconnected: boolean
  oldestCursor: number
  hasOlder: boolean
  appliedMaxSeq: number
  bufferedLive: Frame[]
  headlessWanted: boolean
  pendingReturnLatest: boolean
  latestState?: { value: SessionHistoryState; omitted: string[] }
}

export interface HistoryWindowCallbacks {
  send: (frame: Frame) => boolean
  /** 只恢复最新 state；可见 transcript 由 replaceVisibleHistory 独立维护。 */
  applyInitial: (sessionId: string, frames: Frame[], newestSeq: number) => void
  applyNewer: (sessionId: string, frames: Frame[], newestSeq: number) => void
  applyState: (sessionId: string, state: SessionHistoryState, omitted: string[]) => void
  /** oldest→newest 的 1–4 个真实页；store 必须用它整体替换历史可见行。 */
  replaceVisibleHistory: (sessionId: string, pages: Frame[][]) => void
  applyLive: (frame: Frame) => void
}

/**
 * 每会话反向历史窗口。初次预热两页；向旧端滚动时持续拉页，加入第 5 页前
 * 淘汰离旧端视口最远的最新页。raw page 与 store 可见历史都由同一个最多四页
 * 的集合重建，不会出现“元数据有界、DOM rows 仍无限累积”。回到末尾会按 before=0
 * 重建最新两页。
 */
export class SessionHistoryWindows {
  private states = new Map<string, WindowState>()
  private requestCounter = 0

  constructor(private readonly callbacks: HistoryWindowCallbacks) {}

  private state(sessionId: string): WindowState {
    let state = this.states.get(sessionId)
    if (!state) {
      state = {
        pages: [],
        inFlightBefore: null,
        inFlightRequestId: null,
        inFlightPurpose: null,
        initialApplied: false,
        disconnected: false,
        oldestCursor: 0,
        hasOlder: false,
        appliedMaxSeq: 0,
        bufferedLive: [],
        headlessWanted: false,
        pendingReturnLatest: false,
      }
      this.states.set(sessionId, state)
    }
    return state
  }

  disconnected() {
    for (const state of this.states.values()) {
      state.inFlightBefore = null
      state.inFlightRequestId = null
      state.inFlightPurpose = null
      state.bufferedLive = []
      state.disconnected = true
    }
  }

  /**
   * A fleet deletion is authoritative. Drop the complete per-session window,
   * including any in-flight correlation, buffered live frames and cached pages.
   * A late response then has no matching state and is ignored by receive().
   */
  forget(sessionId: string) {
    if (sessionId) this.states.delete(sessionId)
  }

  /** headless 没有 TerminalView；重连后在 onopen 直接刷新最新页。 */
  connected() {
    for (const [sessionId, state] of this.states) {
      if (!state.headlessWanted) continue
      state.disconnected = false
      this.request(sessionId, 0, state.initialApplied ? 'refresh' : 'initial')
    }
  }

  /** 在 term.watch 与 term.snapshot.request 已入同一 WS FIFO 后调用。 */
  warmAfterSnapshot(sessionId: string) {
    if (!sessionId) return
    const state = this.state(sessionId)
    if (state.initialApplied && !state.disconnected) return
    const purpose: RequestPurpose = state.initialApplied ? 'refresh' : 'initial'
    state.disconnected = false
    this.request(sessionId, 0, purpose)
  }

  warmHeadless(sessionId: string) {
    if (!sessionId) return
    const state = this.state(sessionId)
    state.headlessWanted = true
    if (state.initialApplied && !state.disconnected) return
    const purpose: RequestPurpose = state.initialApplied ? 'refresh' : 'initial'
    state.disconnected = false
    this.request(sessionId, 0, purpose)
  }

  /**
   * 历史请求与 live 广播可能交错。初始/最新刷新在途时暂存；带 relay seq 的
   * 稳态 live 同时推进高水位，之后重连页可精确去重。
   */
  bufferLive(frame: Frame): boolean {
    const sessionId = (frame.payload as { sessionId?: string } | undefined)?.sessionId
    if (!sessionId) return false
    const state = this.states.get(sessionId)
    if (!state) return false
    const waitsForLatest = state.inFlightPurpose === 'initial' || state.inFlightPurpose === 'refresh'
      || state.inFlightPurpose === 'return-latest' || state.inFlightPurpose === 'return-warm'
    if (!state.initialApplied || waitsForLatest) {
      if (state.inFlightBefore !== null) {
        state.bufferedLive.push(frame)
        return true
      }
    }
    if ((frame.seq ?? 0) > 0) {
      if (frame.seq! <= state.appliedMaxSeq) return true
      state.appliedMaxSeq = frame.seq!
    }
    return false
  }

  receive(window: SessionHistoryWindow) {
    if (!window?.sessionId) return
    const state = this.states.get(window.sessionId)
    // A response must belong to this exact request, not merely to the same
    // session's current single-flight. This rejects an old response after a
    // physical delete + same-ID reappearance/rewarm.
    if (!state || state.inFlightBefore === null || !state.inFlightPurpose
      || !window.requestId || window.requestId !== state.inFlightRequestId) return
    const requestedBefore = state.inFlightBefore
    const purpose = state.inFlightPurpose
    state.inFlightBefore = null
    state.inFlightRequestId = null
    state.inFlightPurpose = null

    const frames = [...(window.frames ?? [])].sort((a, b) => a.seq - b.seq)
    const page: CachedPage = {
      beforeSeq: requestedBefore,
      window: { ...window, frames },
    }
    // latest-state 是完整替换快照：即使当前没有任何分量，也要用空快照
    // 清理旧连接遗留。omitted 则传给 store 撤销该分量的陈旧显示，不把
    // repo 失败/超顶后的旧值继续冒充当前真值。
    if (requestedBefore === 0) {
      state.latestState = { value: window.state ?? {}, omitted: [...(window.stateOmitted ?? [])] }
    }

    if (!state.initialApplied) {
      this.upsertPage(state, page)
      this.noteOlderEdge(state, window)
      if (state.pages.length < HISTORY_PREWARM_PAGES && state.hasOlder && state.oldestCursor > 0) {
        this.request(window.sessionId, state.oldestCursor, 'initial')
        return
      }
      this.commitInitial(window.sessionId, state)
      this.maybeReturnLatest(window.sessionId, state)
      return
    }

    if (purpose === 'refresh') {
      this.applyNewer(window.sessionId, state, frames)
      this.callbacks.applyState(window.sessionId, window.state ?? {}, window.stateOmitted ?? [])
      this.drainBufferedLive(state, frames)
      // 只有用户仍在最新窗口才更新可见页；已滑到很旧的位置时不强制跳回底部。
      if (state.pages.some((cached) => cached.beforeSeq === 0)) {
        state.pages = [page]
        this.noteOlderEdge(state, window, true)
        this.syncVisible(window.sessionId, state)
        if (state.hasOlder && state.oldestCursor > 0) {
          this.request(window.sessionId, state.oldestCursor, 'return-warm')
        }
      }
      this.maybeReturnLatest(window.sessionId, state)
      return
    }

    if (purpose === 'return-latest') {
      this.applyNewer(window.sessionId, state, frames)
      this.callbacks.applyState(window.sessionId, window.state ?? {}, window.stateOmitted ?? [])
      this.drainBufferedLive(state, frames)
      state.pages = [page]
      this.noteOlderEdge(state, window, true)
      this.syncVisible(window.sessionId, state)
      if (state.hasOlder && state.oldestCursor > 0) {
        this.request(window.sessionId, state.oldestCursor, 'return-warm')
      }
      return
    }

    // older / return-warm：只替换可见 transcript，不回放旧 stateful 事件。
    this.upsertPage(state, page)
    this.noteOlderEdge(state, window)
    this.trimNewestForOlderDirection(state)
    this.syncVisible(window.sessionId, state)
    this.drainBufferedLive(state, frames)
    this.maybeReturnLatest(window.sessionId, state)
  }

  /** 距缓存旧端 ≤28% 时持续向旧翻；每会话仍保持单飞。 */
  prefetchOlder(sessionId: string, ratioFromTop: number) {
    const state = this.states.get(sessionId)
    if (!state?.initialApplied || !state.hasOlder || state.oldestCursor <= 0) return
    if (ratioFromTop > HISTORY_PREFETCH_RATIO) return
    this.request(sessionId, state.oldestCursor, 'older')
  }

  /** “回到末尾”在最新页已被淘汰时重新按 before=0 建最新两页。 */
  restoreLatest(sessionId: string) {
    const state = this.states.get(sessionId)
    if (!state?.initialApplied || state.pages.some((page) => page.beforeSeq === 0)) return
    if (state.inFlightBefore !== null) {
      state.pendingReturnLatest = true
      return
    }
    this.request(sessionId, 0, 'return-latest')
  }

  cachedPageCount(sessionId: string): number {
    return this.states.get(sessionId)?.pages.length ?? 0
  }

  cachedFrameCount(sessionId: string): number {
    return this.states.get(sessionId)?.pages.reduce((n, page) => n + page.window.frames.length, 0) ?? 0
  }

  private request(sessionId: string, beforeSeq: number, purpose: RequestPurpose) {
    const state = this.state(sessionId)
    if (state.inFlightBefore !== null) return
    const requestId = `history-${Date.now().toString(36)}-${(++this.requestCounter).toString(36)}`
    const sent = this.callbacks.send({
      type: 'session.history.window.request',
      payload: {
        requestId,
        sessionId,
        ...(beforeSeq > 0 ? { beforeSeq } : {}),
        maxFrames: HISTORY_WINDOW_FRAMES,
        maxBytes: HISTORY_WINDOW_BYTES,
      },
    })
    if (sent) {
      state.inFlightBefore = beforeSeq
      state.inFlightRequestId = requestId
      state.inFlightPurpose = purpose
    }
  }

  private commitInitial(sessionId: string, state: WindowState) {
    const ordered = this.orderedItems(state)
    const newestSeq = ordered.at(-1)?.seq ?? 0
    if (ordered.length) {
      this.callbacks.applyInitial(sessionId, ordered.map(this.frameWithSeq), newestSeq)
      state.appliedMaxSeq = Math.max(state.appliedMaxSeq, newestSeq)
    }
    if (state.latestState) {
      this.callbacks.applyState(sessionId, state.latestState.value, state.latestState.omitted)
    }
    this.syncVisible(sessionId, state)
    this.drainBufferedLive(state, ordered)
    state.initialApplied = true
  }

  private applyNewer(sessionId: string, state: WindowState, items: SessionHistoryWindowFrame[]) {
    const newer = items.filter((item) => item.seq > state.appliedMaxSeq)
    if (!newer.length) return
    this.callbacks.applyNewer(sessionId, newer.map(this.frameWithSeq), newer.at(-1)!.seq)
    state.appliedMaxSeq = newer.at(-1)!.seq
  }

  private drainBufferedLive(state: WindowState, history: SessionHistoryWindowFrame[]) {
    if (!state.bufferedLive.length) return
    const historyCounts = new Map<string, number>()
    for (const item of history) {
      const key = JSON.stringify(item.frame)
      historyCounts.set(key, (historyCounts.get(key) ?? 0) + 1)
    }
    for (const live of state.bufferedLive) {
      const seq = live.seq ?? 0
      if (seq > 0) {
        if (seq <= state.appliedMaxSeq) continue
        state.appliedMaxSeq = seq
        this.callbacks.applyLive(live)
        continue
      }
      // 旧 relay 不带 live seq 时退化为精确 JSON + 次数去重。
      const key = JSON.stringify(live)
      const count = historyCounts.get(key) ?? 0
      if (count > 0) historyCounts.set(key, count - 1)
      else this.callbacks.applyLive(live)
    }
    state.bufferedLive = []
  }

  private syncVisible(sessionId: string, state: WindowState) {
    const pages = [...state.pages]
      .sort((a, b) => (a.window.oldestSeq || Number.MAX_SAFE_INTEGER) - (b.window.oldestSeq || Number.MAX_SAFE_INTEGER))
      .map((page) => page.window.frames.map(this.frameWithSeq))
    this.callbacks.replaceVisibleHistory(sessionId, pages)
  }

  private orderedItems(state: WindowState): SessionHistoryWindowFrame[] {
    const bySeq = new Map<number, SessionHistoryWindowFrame>()
    for (const page of state.pages) {
      for (const item of page.window.frames) bySeq.set(item.seq, item)
    }
    return [...bySeq.values()].sort((a, b) => a.seq - b.seq)
  }

  private upsertPage(state: WindowState, page: CachedPage) {
    state.pages = state.pages.filter((cached) => cached.beforeSeq !== page.beforeSeq)
    state.pages.push(page)
  }

  private noteOlderEdge(state: WindowState, window: SessionHistoryWindow, reset = false) {
    if (reset) state.oldestCursor = 0
    if (window.oldestSeq > 0 && (state.oldestCursor === 0 || window.oldestSeq < state.oldestCursor)) {
      state.oldestCursor = window.oldestSeq
    }
    state.hasOlder = window.hasOlder
  }

  private trimNewestForOlderDirection(state: WindowState) {
    while (state.pages.length > HISTORY_CACHE_PAGES) {
      let newest = 0
      for (let i = 1; i < state.pages.length; i++) {
        if (state.pages[i].window.newestSeq > state.pages[newest].window.newestSeq) newest = i
      }
      state.pages.splice(newest, 1)
    }
  }

  private maybeReturnLatest(sessionId: string, state: WindowState) {
    if (!state.pendingReturnLatest || state.inFlightBefore !== null) return
    state.pendingReturnLatest = false
    this.request(sessionId, 0, 'return-latest')
  }

  private frameWithSeq = (item: SessionHistoryWindowFrame): Frame => ({ ...item.frame, seq: item.seq })
}

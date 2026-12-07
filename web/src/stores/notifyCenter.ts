// 统一通知中心的网页状态。
//
// 权威（判定在 KN 数据层 notifyAuthority，见 panelAuthority）：
//   - legacy / shadow，或 mode=notify 但本账号不在灰度名单里 → 现有云鸢面板（只云鸢）；
//   - notify → 本 store 接管：列表、计数、置读、状态流全走统一通知中心；
//   - fence → 维护中：读不到也不能改；
//   - 能力信号读不到：本账号**曾确认** notify 为权威（每账号持久化）的，显示可重试错误与上次快照、不读旧接口；
//     没确认过的照旧用现有面板（主持口径：现有面板不依赖能力信号）。
//
// 状态流只开一条（KN 的 startNotifyStream，已按版本 / 账号序号去乱序）；它的快照只拿来对齐计数，
// 面板列表按当前页签 / 产品另取一份。账号切换、登出、权威变化时整体清空。

import { NotifyFailure } from '../api/notifyFailure'
import { defineStore } from 'pinia'
import { computed, reactive, ref, watch } from 'vue'
import {
  centerCategories,
  failureCode,
  notifyBackend,
  seqGreater,
  type CenterCounts,
  type CenterNotification,
  type NotifyBackend,
  type ReadAllBody,
} from '../api/notifyCenter'
import { isUnreadNotification } from '../api/notifyNative'
import { useAuthStore } from './auth'

/** 页签：统一分类 + 未知分类兜底「其他」。 */
export type CenterTab = string

/**
 * 面板里认识的产品（显示名走文案表）；其它产品统一收进一个「其它产品」，不露内部标识。
 * 仓规「界面文案不点名单一生态产品」：只收账号体系里人人都有的几家，其余（如看板、文档类产品）走「其它产品」。
 */
export const KNOWN_PRODUCTS = ['kite', 'beemail', 'account', 'lanlan'] as const

/** 这一页本地筛完不够数时，最多再自动往后翻几页。 */
const MAX_AUTO_PAGES = 5

/** 通知链接找旧编号时最多往后翻几页（每页 30 条）。 */
const FOCUS_MAX_PAGES = 5

function isKnownCategory(c: string): boolean {
  return centerCategories().includes(c)
}
function emptyCounts(): CenterCounts {
  return { total: 0, byCategory: {}, byProduct: {}, accountSeq: '0', cursor: '' }
}
function liveItem(n: CenterNotification): boolean {
  if (n.revokedAt) return false
  if (n.expiresAt && Date.parse(n.expiresAt) <= Date.now()) return false
  return true
}
function byUnreadThenCreated(a: CenterNotification, b: CenterNotification) {
  const unread = Number(isUnreadNotification(b)) - Number(isUnreadNotification(a))
  return unread || byCreatedDesc(a, b)
}
function byCreatedDesc(a: CenterNotification, b: CenterNotification) {
  return a.createdAt < b.createdAt ? 1 : a.createdAt > b.createdAt ? -1 : 0
}

/** 状态流事件（给旁听者）：重快照（reconnect = 断线后重连）或一条新的 / 变化了的通知。 */
export type LiveEvent = { kind: 'snapshot'; reconnect: boolean } | { kind: 'notification'; notification: CenterNotification }

/** 弹框打开那一刻冻结的批量已读：确认与重试都用它，不重新选集合。 */
export interface FrozenReadAll {
  scope: 'tab' | 'all'
  body: ReadAllBody
  key: string
  /** 弹框里说的条数。 */
  unread: number | null
}

export const useNotifyCenterStore = defineStore('notifyCenter', () => {
  const auth = useAuthStore()

  /** unknown = 还没问到；legacy = 用云鸢现有面板；notify = 本 store 接管。 */
  const authority = ref<'unknown' | 'legacy' | 'notify'>('unknown')
  const fenced = ref(false)
  const capsError = ref('')

  const tab = ref<CenterTab>('session')
  const items = ref<CenterNotification[]>([])
  const counts = reactive<CenterCounts>(emptyCounts())
  const snapshotCursor = ref('')
  const snapshotAt = ref('')
  const nextCursor = ref('')
  const loading = ref(false)
  const slowLoading = ref(false)
  const loadingMore = ref(false)
  const unreadOnly = ref(false)
  const snapshots = new Map<string, { items: CenterNotification[]; next: string; cursor: string; at: string }>()
  /** 最近一次读失败的码；有它时列表是上次的快照。 */
  const error = ref('')
  const streamError = ref('')
  const loaded = ref(false)
  /** 本次会话里已经做完的行内动作：等产品写回状态之前，先把按钮收起、标上结果。 */
  const acted = ref<Record<string, 'accepted' | 'dismissed' | 'opened'>>({})
  /** 缺旧编号时已经重取过的（每条只重取一次）。 */
  const refetched = new Set<string>()
  /** 见过的最新版本（来自状态流 / 写回包 / 重取）：在途的旧快照不能把它们改回去。 */
  const latest = new Map<string, CenterNotification>()
  /** 撤回 / 过期的：旧快照里再出现也不复活。 */
  const tombstones = new Set<string>()
  // Read state is monotonic, including bulk mutations that return no item.
  const readThrough = new Set<string>()

  let backend: NotifyBackend | null = null
  let backendFlight: Promise<NotifyBackend> | null = null
  let stopLive: (() => void) | null = null
  /** 状态流出过错、还没再收到任何东西：可能已经停了（如能力复核失败后被中止），下次判定成功时重开。 */
  let liveUnhealthy = false
  let liveSnapshots = 0
  /** 每次清空加一：在途的判定 / 读取发现它变了就作废，不把结果写进新账号。 */
  let epoch = 0
  let loadSeq = 0
  let resolving: Promise<void> | null = null
  let loadFlight: { selection: string; work: Promise<void> } | null = null
  let countsFlight: Promise<void> | null = null
  let streamFailures = 0
  const selection = () => `${tab.value}:${unreadOnly.value}`
  async function retryRead<T>(read: () => Promise<T>, stale: () => boolean): Promise<T> {
    for (let attempt = 0; ; attempt++) {
      if (stale()) throw new Error('cancelled')
      try { return await read() } catch (e) {
        // 程序异常不重试，原样抛给调用方（由 failureCode 照常上报）。
        if (!(e instanceof NotifyFailure)) throw e
        const terminal = e.status != null && e.status >= 400 && e.status < 500 && e.status !== 429
        if (stale() || attempt >= 2 || terminal || e.code === 'notify.unauthorized' || e.code === 'notify.insufficient_scope') throw e
        await new Promise<void>(done => setTimeout(done, Math.max(2 ** attempt * 1000, e.retryAfterMs) + Math.random() * 250))
      }
    }
  }
  /** 状态流的旁听者（运营确认摘要框）：只读不改，面板自己的合并逻辑不受影响。 */
  const liveListeners = new Set<(e: LiveEvent) => void>()
  function onLive(fn: (e: LiveEvent) => void): () => void {
    liveListeners.add(fn)
    return () => liveListeners.delete(fn)
  }
  function tell(e: LiveEvent) {
    for (const fn of liveListeners) {
      try {
        fn(e)
      } catch {
        /* 旁听者出错不影响面板 */
      }
    }
  }

  async function be(): Promise<NotifyBackend> {
    if (backend) return backend
    if (backendFlight) return backendFlight
    const my = epoch
    const work = notifyBackend().then(candidate => {
      if (my === epoch && !backend) backend = candidate
      return candidate
    })
    backendFlight = work
    try { return await work } finally { if (backendFlight === work) backendFlight = null }
  }

  // ── 权威判定 ──────────────────────────────────────────────────────
  async function resolve(force = false): Promise<void> {
    if (resolving) return resolving
    const my = epoch
    resolving = (async () => {
      const b = await be()
      try {
        const a = await retryRead(() => b.authority(force), () => my !== epoch)
        // 判定途中清空过（登出 / 换账号）：这次结果作废，不把 authority 写成 legacy / notify。
        if (my !== epoch) return
        capsError.value = ''
        if (a === 'legacy') {
          setLegacy()
          return
        }
        fenced.value = a === 'fence'
        authority.value = 'notify'
        if (a === 'notify') {
          b.confirm()
          // 流出过错没再恢复（可能已被中止）：先关掉再重开，不然 startLive 会以为它还在。
          if (liveUnhealthy) stopStream()
          startLive()
        }
      } catch (e) {
        if (my !== epoch) return
        if (authority.value === 'notify' || b.confirmed()) {
          // 确认过 notify 为权威：不降级，显示可重试错误与上次快照。
          authority.value = 'notify'
          capsError.value = failureCode(e)
        } else {
          // 没确认过：现有面板照旧（它本来就不依赖能力信号）。
          capsError.value = ''
          setLegacy()
        }
      } finally {
        if (my === epoch) resolving = null
      }
    })()
    return resolving
  }
  function setLegacy() {
    authority.value = 'legacy'
    fenced.value = false
    stopStream()
  }
  const active = computed(() => authority.value === 'notify')

  // ── 列表快照（按当前页签）────────────────────────────────────────────
  /** 需要本地再筛的：「其他」页签（未知分类）。 */
  const clientFiltered = computed(() => tab.value === 'other')
  function query() {
    const t = tab.value
    return { category: t === 'other' ? undefined : t, ...(unreadOnly.value ? { unread: true } : {}), limit: 30 }
  }
  function matches(n: CenterNotification): boolean {
    if (unreadOnly.value && !isUnreadNotification(n)) return false
    if (tab.value === 'other') return !isKnownCategory(n.category)
    return n.category === tab.value
  }
  /** 合并快照里的一条：见过更新的版本就用更新的；撤回 / 过期的不复活。 */
  function fresher(n: CenterNotification): CenterNotification | null {
    if (tombstones.has(n.id)) return null
    const seen = latest.get(n.id)
    const picked = seen && seqGreater(seen.version, n.version) ? seen : n
    const pick = readThrough.has(n.id) && !picked.readAt ? { ...picked, readAt: new Date().toISOString() } : picked
    return liveItem(pick) ? pick : null
  }
  function applyCounts(c: CenterCounts, replace = false) {
    if (!replace && counts.accountSeq !== '0' && seqGreater(counts.accountSeq, c.accountSeq)) return
    counts.total = c.total
    counts.urgent = c.urgent
    counts.byCategory = { ...c.byCategory }
    counts.accountSeq = c.accountSeq
    counts.cursor = c.cursor
  }
  function pageItems(list: CenterNotification[], known: Set<string> = new Set()): CenterNotification[] {
    const out: CenterNotification[] = []
    for (const raw of list) {
      if (known.has(raw.id)) continue
      const n = fresher(raw)
      if (n && matches(n)) out.push(n)
    }
    return out.sort(byUnreadThenCreated)
  }

  function load(): Promise<void> {
    const key = selection()
    if (loadFlight?.selection === key) return loadFlight.work
    const work = loadPage()
    loadFlight = { selection: key, work }
    void work.finally(() => { if (loadFlight?.work === work) loadFlight = null })
    return work
  }
  async function loadPage(): Promise<void> {
    // 已判定为 notify 就不再每次重问：能力信号的定时复核由状态流负责（变了会走 authorityChanged）。
    if (authority.value !== 'notify') await resolve()
    if (authority.value !== 'notify') return
    const my = ++loadSeq
    loading.value = true
    slowLoading.value = false
    error.value = ''
    const key = selection()
    const stale = () => my !== loadSeq
    const slow = setTimeout(() => { if (!stale()) slowLoading.value = true }, 1000)
    try {
      const b = await be()
      const q = query()
      const first = await retryRead(() => b.list(q), stale)
      if (my !== loadSeq) return
      let got = pageItems(first.items)
      let cursor = first.nextCursor
      // 本地再筛的（「其他」「其它产品」）：一页筛完不够就自动往后翻几页，别让有内容的页签显示「暂无」。
      for (let i = 0; clientFiltered.value && cursor && got.length < 10 && i < MAX_AUTO_PAGES; i++) {
        const pageCursor = cursor
        const more = await retryRead(() => b.list({ ...q, cursor: pageCursor }), stale)
        if (my !== loadSeq) return
        got = [...got, ...pageItems(more.items, new Set(got.map((n) => n.id)))]
        cursor = more.nextCursor
      }
      // Category counters include unread records beyond the current time page.
      // Pin that exact unread set into the first screen instead of showing a
      // badge whose corresponding dot is only on a later page.
      const categoryUnread = first.counts.byCategory[tab.value] ?? 0
      if (!unreadOnly.value && !clientFiltered.value && Math.min(categoryUnread, q.limit ?? 30) > got.filter(isUnreadNotification).length) {
        const unread = await retryRead(() => b.list({ ...q, unread: true }), stale)
        if (stale()) return
        const pinned = pageItems(unread.items).filter(isUnreadNotification)
        const ids = new Set(pinned.map(n => n.id))
        got = [...pinned, ...got.filter(n => !ids.has(n.id))]
        applyCounts(unread.counts)
      }
      got.sort(byUnreadThenCreated)
      items.value = got
      nextCursor.value = cursor
      snapshotCursor.value = first.snapshotCursor
      snapshotAt.value = first.snapshotAt
      applyCounts(first.counts)
      error.value = ''
      capsError.value = ''
      loaded.value = true
      snapshots.set(key, { items: got, next: cursor, cursor: first.snapshotCursor, at: first.snapshotAt })
      if (!fenced.value) startLive()
    } catch (e) {
      if (my !== loadSeq) return
      // 读失败：留着上次的快照，显示可重试错误；不去读旧接口。
      error.value = failureCode(e)
    } finally {
      clearTimeout(slow)
      if (my === loadSeq) { loading.value = false; slowLoading.value = false }
    }
  }
  async function loadMore(): Promise<void> {
    if (!nextCursor.value || loadingMore.value || authority.value !== 'notify') return
    // 绑定发起时的那一份：翻页途中换了页签或重取过快照，这一页作废。
    const my = loadSeq
    const t = tab.value
    loadingMore.value = true
    error.value = ''
    const cursor = nextCursor.value
    const q = query()
    try {
      const b = await be()
      const list = await retryRead(() => b.list({ ...q, cursor }), () => my !== loadSeq)
      if (my !== loadSeq || t !== tab.value) return
      items.value = [...items.value, ...pageItems(list.items, new Set(items.value.map((n) => n.id)))].sort(byUnreadThenCreated)
      nextCursor.value = list.nextCursor
      applyCounts(list.counts)
    } catch (e) {
      if (my === loadSeq) error.value = failureCode(e)
    } finally { if (my === loadSeq) loadingMore.value = false }
  }
  function refreshCounts(): Promise<void> {
    if (countsFlight) return countsFlight
    const work = fetchCounts()
    countsFlight = work
    void work.finally(() => { if (countsFlight === work) countsFlight = null })
    return work
  }
  async function fetchCounts(): Promise<void> {
    if (capsError.value) await resolve(true)
    else if (authority.value === 'unknown') await resolve()
    if (capsError.value) return
    if (authority.value !== 'notify') return
    const my = epoch
    try {
      const b = await be()
      const c = await retryRead(() => b.counts(), () => my !== epoch)
      if (my === epoch) applyCounts(c)
    } catch {
      /* 取不到不假报 0：保留上次值 */
    }
  }

  // ── 状态流（一条）────────────────────────────────────────────────
  function stopStream() {
    stopLive?.()
    stopLive = null
    liveUnhealthy = false
    liveSnapshots = 0
  }
  function startLive() {
    if (stopLive || authority.value !== 'notify') return
    const my = epoch
    void be().then((b) => {
      if (my !== epoch || stopLive || authority.value !== 'notify') return
      stopLive = b.live({
        snapshot(data) {
          liveUnhealthy = false
          streamFailures = 0
          applyCounts(data.counts)
          streamError.value = ''
          const reconnect = liveSnapshots > 0
          // 断线续流前的重快照：面板列表也跟着重取一次。
          if (liveSnapshots++ > 0 && loaded.value) void load()
          tell({ kind: 'snapshot', reconnect })
        },
        notification: (n) => {
          liveUnhealthy = false
          streamFailures = 0
          streamError.value = ''
          mergeOne(n)
          tell({ kind: 'notification', notification: n })
        },
        counts: (c) => {
          liveUnhealthy = false
          streamFailures = 0
          streamError.value = ''
          applyCounts(c)
        },
        error(e) {
          liveUnhealthy = true
          // The stream already retries; avoid a banner on every short disconnect.
          if (++streamFailures >= 3) streamError.value = failureCode(e)
        },
        authorityChanged() {
          // 权威变了：上一份数据一概不留，重新判定；面板开着且新权威仍是 notify 就重取。
          const wasLoaded = loaded.value
          reset()
          void resolve(true).then(() => {
            if (wasLoaded && authority.value === 'notify') void load()
          })
        },
      })
    })
  }
  function mergeOne(n: CenterNotification) {
    const seen = latest.get(n.id)
    if (seen && !seqGreater(n.version, seen.version)) return
    if (readThrough.has(n.id) && !n.readAt) n = { ...n, readAt: new Date().toISOString() }
    latest.set(n.id, n)
    if (!liveItem(n)) tombstones.add(n.id)
    const i = items.value.findIndex((x) => x.id === n.id)
    if (i >= 0) {
      if (!seqGreater(n.version, items.value[i]!.version)) return
      // 不可变更新：换一个新数组，侦听方不必深比。
      items.value = liveItem(n) && matches(n) ? items.value.map((x, j) => (j === i ? n : x)).sort(byUnreadThenCreated) : items.value.filter((_, j) => j !== i)
      return
    }
    if (!liveItem(n) || !matches(n)) return
    // 旧的已读条目留给分页；未读即使更旧也必须可见，与角标同源。
    const oldest = items.value.at(-1)
    if (!isUnreadNotification(n) && nextCursor.value && oldest && n.createdAt < oldest.createdAt) return
    items.value = [n, ...items.value].sort(byUnreadThenCreated)
  }

  // ── 写 ────────────────────────────────────────────────────────────
  async function markRead(n: CenterNotification): Promise<boolean> {
    const my = epoch
    if (!isUnreadNotification(n) || fenced.value) return false
    try {
      const m = await (await be()).read(n.id)
      if (my !== epoch) return false
      if (m.notification) mergeOne(m.notification)
      readThrough.add(n.id)
      items.value = pageItems(items.value)
      applyCounts(m.counts)
      return true
    } catch {
      return false
    }
  }
  async function markHandled(n: CenterNotification): Promise<boolean> {
    const my = epoch
    if (n.handledAt || fenced.value) return false
    try {
      const m = await (await be()).handle(n.id)
      if (my !== epoch) return false
      if (m.notification) mergeOne(m.notification)
      readThrough.add(n.id)
      items.value = pageItems(items.value)
      applyCounts(m.counts)
      return true
    } catch {
      return false
    }
  }
  /** 产品动作做完后重取这一条的权威记录（处理状态由产品写回，不由面板代办）。 */
  async function refetch(n: CenterNotification): Promise<void> {
    try {
      mergeOne(await (await be()).get(n.id))
    } catch {
      /* 状态流会补上 */
    }
  }
  /** 缺旧编号时重取一次（每条一次）。 */
  function refetchOnce(n: CenterNotification) {
    if (refetched.has(n.id)) return
    refetched.add(n.id)
    void refetch(n)
  }
  function markActed(id: string, state: 'accepted' | 'dismissed' | 'opened') {
    acted.value = { ...acted.value, [id]: state }
  }

  /** 「本类已读」只在接口能准确表达范围时提供：「其他」页签下不提供。 */
  const canReadTab = computed(() => !clientFiltered.value)
  /** 打开确认弹框的那一刻冻结范围、截止时刻、快照游标与幂等键。 */
  function freezeReadAll(scope: 'tab' | 'all', key: string): FrozenReadAll | null {
    if (fenced.value || !snapshotCursor.value) return null
    if (scope === 'tab' && !canReadTab.value) return null
    const body: ReadAllBody = { cutoffAt: snapshotAt.value, snapshotCursor: snapshotCursor.value }
    if (scope === 'tab') body.category = tab.value
    const unread = scope === 'all' ? counts.total : tabUnread(tab.value)
    return { scope, body, key, unread }
  }
  async function readAll(frozen: FrozenReadAll): Promise<number | null> {
    const my = epoch
    if (fenced.value) return null
    try {
      // 截止到冻结时的那份快照：之后才到的不被误标（主契约）。
      const b = await be()
      const candidates = items.value.filter(n => n.createdAt <= frozen.body.cutoffAt && (!frozen.body.category || n.category === frozen.body.category))
      const m = await b.readAll(frozen.body, frozen.key)
      if (my !== epoch) return null
      candidates.forEach(n => readThrough.add(n.id))
      items.value = pageItems(items.value)
      applyCounts(m.counts)
      await load()
      return m.affected ?? 0
    } catch {
      return null
    }
  }

  function restoreSelection() {
    const cached = snapshots.get(selection())
    items.value = cached ? pageItems(cached.items) : []
    nextCursor.value = cached?.next ?? ''
    snapshotCursor.value = cached?.cursor ?? ''
    snapshotAt.value = cached?.at ?? ''
    loaded.value = !!cached
    loadingMore.value = false
    error.value = ''
  }
  async function showUnread() {
    unreadOnly.value = !unreadOnly.value
    restoreSelection()
    await load()
  }

  // ── 筛选 ──────────────────────────────────────────────────────────
  async function setTab(t: CenterTab) {
    if (tab.value === t) return
    tab.value = t
    restoreSelection()
    await load()
  }

  /**
   * 通知链接 ?notification=<id>（公告等）：找到那一条、切到它所在的页签，返回面板里那一条的编号；
   * 找不到（已撤回 / 已过期 / 不存在 / 翻了 FOCUS_MAX_PAGES 页还没有）返回 ''。
   * - 编号是平台通知编号：按编号取回，定到它的分类；这一页里没有就单独放到最前。
   * - 取不回的多半是云鸢旧公告 / 旧通知编号（announcementId / legacyId）：在「系统公告」里逐页往后找，有上限。
   * 和 load / resolve 一样受账号代次保护：每次 await 之后先看有没有换账号 / 登出，变了就作废、不往新账号的列表里写（复审 B-2R1）。
   * 补进列表前走同一套「最新版本 / 撤回不复活」合并与当前筛选（复审 B-2R2）。
   */
  async function focusOn(id: string): Promise<string> {
    const my = epoch
    const stale = () => my !== epoch
    const same = (n: CenterNotification) =>
      n.id === id || n.announcementId === id || n.source?.announcementId === id || n.legacyId === id || n.source?.legacyId === id
    let hit: CenterNotification | null = null
    try {
      hit = await (await be()).get(id)
    } catch {
      hit = null
    }
    if (stale()) return ''
    if (hit) remember(hit)
    const want = (hit ? (isKnownCategory(hit.category) ? hit.category : 'other') : 'system') as CenterTab
    if (tab.value !== want) {
      tab.value = want
      items.value = []
      loaded.value = false
    }
    await load()
    if (stale()) return ''
    let found = items.value.find(same)
    // 旧编号：平台按它取不回，只能在列表里对；往后翻，有上限（复审 B-R5 续）。
    for (let i = 0; !found && !hit && nextCursor.value && i < FOCUS_MAX_PAGES; i++) {
      await loadMore()
      if (stale()) return ''
      found = items.value.find(same)
    }
    if (!found && hit) {
      const n = fresher(hit)
      if (n && matches(n)) {
        items.value = [n, ...items.value.filter((x) => x.id !== n.id)]
        found = n
      }
    }
    return found?.id ?? ''
  }
  /** 记下取回的一条（只更新「见过的最新版本 / 撤回」，不往列表里插）：在途的旧结果不能把更新的改回去。 */
  function remember(n: CenterNotification) {
    const seen = latest.get(n.id)
    if (seen && !seqGreater(n.version, seen.version)) return
    latest.set(n.id, n)
    if (!liveItem(n)) tombstones.add(n.id)
  }

  /** 页签未读数：平台计数帧按「未读 = 未读且未处理、未撤回、未过期」按分类给出，与页签（分类键）一一对应，直接采用。 */
  function tabUnread(t: CenterTab): number {
    if (t !== 'other') return counts.byCategory[t] ?? 0
    return Object.entries(counts.byCategory).reduce((sum, [k, v]) => (isKnownCategory(k) ? sum : sum + v), 0)
  }
  /** 「本类已读」是否有事可做：该页签有未读。 */
  const unreadRemaining = computed(() => Math.max(0, tabUnread(tab.value) - items.value.filter(isUnreadNotification).length))
  const tabHasUnread = computed(() => tabUnread(tab.value) > 0)
  /** 「全部已读」是否有事可做。 */
  const anyUnread = computed(() => counts.total > 0)
  /** 「其他」页签只在确有未知分类时出现。 */
  const visibleTabs = computed<CenterTab[]>(() =>
    [...centerCategories(), 'other'].filter((t) => t !== 'other' || tabUnread('other') > 0 || tab.value === 'other'),
  )
  /** 铃铛红点：用服务端给的紧急未读数，不拿分类猜。 */
  const urgentUnread = computed(() => (counts.urgent ?? 0) > 0)

  function reset() {
    stopStream()
    epoch++
    resolving = null
    loadSeq++
    loadFlight = null
    countsFlight = null
    streamFailures = 0
    snapshots.clear()
    unreadOnly.value = false
    slowLoading.value = false
    loadingMore.value = false
    authority.value = 'unknown'
    fenced.value = false
    capsError.value = ''
    tab.value = 'session'
    items.value = []
    Object.assign(counts, emptyCounts())
    counts.urgent = undefined
    snapshotCursor.value = ''
    snapshotAt.value = ''
    nextCursor.value = ''
    loading.value = false
    error.value = ''
    streamError.value = ''
    loaded.value = false
    acted.value = {}
    refetched.clear()
    latest.clear()
    tombstones.clear()
    readThrough.clear()
    backend = null
    backendFlight = null
  }
  // 换账号 / 登出：上一个账号的列表、计数、动作记录都不留；登出后回到「还没问到」。
  watch(
    () => auth.user?.id ?? '',
    (id, prev) => {
      if (id !== prev) reset()
    },
  )

  return {
    authority, active, fenced, capsError, tab, items, counts, nextCursor, loading, slowLoading, loadingMore, unreadOnly, error, streamError, loaded, acted,
    visibleTabs, unreadRemaining, urgentUnread, canReadTab, tabHasUnread, anyUnread, clientFiltered,
    resolve, load, loadMore, refreshCounts, onLive, markRead, markHandled, refetch, refetchOnce, markActed, freezeReadAll, readAll,
    setTab, showUnread, focusOn, tabUnread, stopStream, reset,
  }
})

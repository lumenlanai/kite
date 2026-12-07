import { defineStore } from 'pinia'
import { t } from '../i18n'
import { computed, reactive, ref } from 'vue'
import { useNotifyCenterStore } from './notifyCenter'
import { SURFACE, extraNotifyCategory, surfaceVisible } from '@lumenlanai/kite-web/surface'
import {
  listNotifications,
  listAnnouncements,
  fetchUnreadCount,
  markRead as apiMarkRead,
  markAllRead as apiMarkAllRead,
  postAction,
  markAnnouncementRead,
  type NotifyCategory,
  type NotificationItem,
} from '../api/notify'

// 通知中心状态。
//
// 一致性红线（fleet-authoritative 教训直接套）：
//   · unread（未读计数）以 **DB 为唯一权威**——applyUnread(WS 帧) / refreshUnread(REST) 都是**整体覆盖**，
//     绝不本地累加当真值；WS notification.new 只做**乐观 +1 加速**，真值随后由 unread-count 帧 / 重连 refetch 纠偏。
//   · web 启动 + **每次 WS 重连**调 refreshUnread()（见 api/ws.ts onopen）对齐 stale。
//   · 离线期事件全落 relay 库，下次 open 抽屉 loadActive() 拉取补齐，不依赖 WS 重放。

export function visibleTabs(): NotifyCategory[] {
  const extra = extraNotifyCategory()
  return ['session', 'system', 'share', ...(extra && !extra.hidden ? [extra.id] : []), 'security']
}

// 红点分类（安全 / 账单失败类未读 → 红点 --vermilion，否则中性 --azure）。
// urgent 由 relay 计算下发，web 直接读。

export interface DisplayItem {
  id: string
  kind: 'notification' | 'announcement'
  category: NotifyCategory
  notifType?: string
  title: string
  body?: string
  payload?: Record<string, unknown>
  target?: unknown
  read: boolean
  urgent?: boolean
  actionState?: '' | 'pending' | 'accepted' | 'dismissed'
  createdAt: string
}

export interface NotificationReadState {
  changeId?: string
  target: 'notification' | 'announcement'
  id?: string
  all?: boolean
  refresh?: boolean
  category?: NotifyCategory
  unread: { total: number; byCategory: Partial<Record<NotifyCategory, number>>; urgent: boolean }
}

function notifToDisplay(n: NotificationItem): DisplayItem {
  return {
    id: n.id,
    kind: 'notification',
    category: n.category,
    notifType: n.notifType,
    title: n.title,
    body: n.body,
    payload: n.payload,
    target: n.target,
    read: !!n.readAt,
    urgent: n.urgent,
    actionState: n.actionState ?? '',
    createdAt: n.createdAt,
  }
}

export const useNotifyStore = defineStore('notify', () => {
  // 统一通知中心为权威时，角标、计数与面板内容都交给它；云鸢自己的通知帧不再覆盖计数。
  const center = useNotifyCenterStore()
  const open = ref(false)
  const activeTab = ref<NotifyCategory>('session')
  const items = ref<DisplayItem[]>([])
  const loading = ref(false)
  const error = ref('')
  const seenReadChanges = new Set<string>()
  const readChangeOrder: string[] = []

  // 权威未读（DB 真值；WS / REST 整体覆盖）。
  const unread = reactive<{ total: number; byCategory: Partial<Record<NotifyCategory, number>>; urgent: boolean }>({
    total: 0,
    byCategory: {},
    urgent: false,
  })

  // 角标只统计看得见的分类：被插件收起的「账单」那一类不算。
  const hiddenUnread = () => {
    const extra = extraNotifyCategory()
    if (surfaceVisible(SURFACE.notifyCategory)) return 0
    const counts = center.active ? center.counts.byCategory : unread.byCategory
    if (extra) return counts[extra.id] ?? 0
    // 个人部署只统计 relay 的内置分类（含兜底 other）；旧数据里仍可能有插件分类。
    const coreCategories = [...visibleTabs(), 'other']
    return Object.entries(counts).reduce((sum, [category, count]) =>
      coreCategories.includes(category) ? sum : sum + (count ?? 0), 0)
  }
  const unreadTotal = computed(() => Math.max(0, (center.active ? center.counts.total : unread.total) - hiddenUnread()))
  // 角标文案：0 不渲（由组件 v-if 控制）、超阈显 99+。
  const badgeText = computed(() => (unreadTotal.value > 99 ? '99+' : String(unreadTotal.value)))
  // 铃铛点色：存在紧急未读 → 红点，否则中性点（仅当有未读时渲）。
  const dotKind = computed<'urgent' | 'normal'>(() =>
    (center.active ? center.urgentUnread : unread.urgent) ? 'urgent' : 'normal')

  function categoryUnread(cat: NotifyCategory): number {
    return unread.byCategory[cat] ?? 0
  }

  // ── 未读计数：DB 权威，整体覆盖 ──
  async function refreshUnread() {
    // 先问清谁是权威：notify 为权威（或问不清、不能降级）时不读云鸢旧计数。
    await center.resolve()
    if (center.authority !== 'legacy') {
      await center.refreshCounts()
      return
    }
    try {
      const u = await fetchUnreadCount()
      unread.total = u.total
      unread.byCategory = u.byCategory
      unread.urgent = u.urgent
    } catch {
      // 取不到不假报 0（保留上次值，红线 G1：不伪造）。
    }
  }

  // WS notification.unread-count 帧：权威覆盖（治 stale）。
  function applyUnread(payload: { total?: number; byCategory?: Partial<Record<NotifyCategory, number>>; urgent?: boolean }) {
    if (center.active) return
    unread.total = payload.total ?? 0
    unread.byCategory = payload.byCategory ?? {}
    unread.urgent = !!payload.urgent
  }

  // App/Web 任一端成功置读后的同账号广播：先把当前列表命中条目标已读，再以同一帧携带的 DB 真值灭角标。
  function applyReadState(payload: NotificationReadState) {
    if (center.active) return
    if (payload.changeId) {
      if (seenReadChanges.has(payload.changeId)) return
      seenReadChanges.add(payload.changeId)
      readChangeOrder.push(payload.changeId)
      if (readChangeOrder.length > 256) {
        const expired = readChangeOrder.shift()
        if (expired) seenReadChanges.delete(expired)
      }
    }
    items.value = items.value.map((item) => {
      const matches = payload.target === 'announcement'
        ? item.kind === 'announcement' && !!payload.id && item.id === payload.id
        : item.kind === 'notification' && (
          payload.all
            ? (!payload.category || item.category === payload.category)
            : !!payload.id && item.id === payload.id
        )
      return matches ? { ...item, read: true } : item
    })
    applyUnread(payload.unread)
    if (payload.refresh && open.value) void loadActive()
  }

  // WS notification.new 帧：乐观 +1 加速 + 抽屉开且同 tab 则插入条目（真值随后由 unread-count 纠偏）。
  function applyNew(payload: NotificationItem) {
    if (!payload || !payload.id || center.active) return
    unread.total += 1
    unread.byCategory = { ...unread.byCategory, [payload.category]: (unread.byCategory[payload.category] ?? 0) + 1 }
    if (payload.urgent) unread.urgent = true
    if (open.value && activeTab.value === payload.category && !items.value.some((i) => i.id === payload.id)) {
      items.value = [notifToDisplay(payload), ...items.value]
    }
  }

  // 要定位的那一条（通知链接 ?notification=<id> 打开面板时给）：面板找到它就滚过去、亮一下，然后清掉。
  const focusId = ref('')

  // ── 抽屉开合 + 加载当前 tab ──
  // focus：通知链接（?notification=<id>）要定位的那一条——先切到它所在的页签、确保它在列表里，再交给面板滚过去亮一下。
  async function openCenter(focus = '') {
    open.value = true
    // 问清权威要一点时间（最长等到超时）：这期间现有面板显示「加载中」，不先闪一句「暂无通知」。
    loading.value = true
    try {
      await center.resolve()
    } finally {
      if (center.authority !== 'legacy') loading.value = false
    }
    if (center.authority === 'legacy') {
      // 旧面板：公告都在「系统公告」页签。
      if (focus) activeTab.value = 'system'
      await loadActive()
      focusId.value = focus
    } else if (focus) {
      focusId.value = await center.focusOn(focus)
    } else {
      await center.load()
    }
  }
  function close() {
    open.value = false
    focusId.value = ''
  }
  async function setTab(cat: NotifyCategory) {
    if (activeTab.value === cat) return
    activeTab.value = cat
    await loadActive()
  }

  // 加载当前 tab 内容。系统公告 tab = 命中公告 + 个人 system 通知合并按时间倒序；其余 tab = 该分类个人通知。
  let loadGeneration = 0
  async function loadActive() {
    // 大批量刷新可能追上打开面板时尚未返回的旧请求，只采用最后一次拉取。
    const generation = ++loadGeneration
    const tab = activeTab.value
    loading.value = true
    error.value = ''
    try {
      if (tab === 'system' && surfaceVisible(SURFACE.platformAnnouncements)) {
        const [anns, notifs] = await Promise.all([listAnnouncements(), listNotifications('system')])
        const merged: DisplayItem[] = [
          ...anns.map((a) => ({
            id: a.id,
            kind: 'announcement' as const,
            category: 'system' as NotifyCategory,
            title: a.title,
            body: a.body,
            read: a.read,
            createdAt: a.createdAt,
          })),
          ...notifs.notifications.filter(n => !n.payload?.offlineRevoked).map(notifToDisplay),
        ]
        merged.sort((x, y) => (x.createdAt < y.createdAt ? 1 : -1))
        if (generation !== loadGeneration) return
        items.value = merged
      } else {
        const { notifications } = await listNotifications(tab)
        if (generation !== loadGeneration) return
        items.value = notifications.filter(n => !n.payload?.offlineRevoked).map(notifToDisplay)
      }
    } catch (e) {
      if (generation !== loadGeneration) return
      error.value = (e as Error).message || t('err.notifyStore.load')
      items.value = []
    } finally {
      if (generation === loadGeneration) loading.value = false
    }
  }

  // ── 操作（乐观更新 + 权威纠偏）──
  async function markRead(item: DisplayItem) {
    if (item.read) return
    item.read = true // 乐观
    try {
      if (item.kind === 'announcement') await markAnnouncementRead(item.id)
      else await apiMarkRead(item.id)
    } catch {
      item.read = false // 回滚
      return
    }
    await refreshUnread()
  }

  async function markAllReadCurrent(scope: 'all' | 'tab') {
    try {
      if (scope === 'all') {
        await apiMarkAllRead()
        // 公告类不在个人通知 read-all 范围内——逐条标当前已加载的公告。
      } else {
        if (activeTab.value === 'system') {
          // system tab：个人 system 通知批量 + 公告逐条。
          await apiMarkAllRead('system')
        } else {
          await apiMarkAllRead(activeTab.value)
        }
      }
      // 当前视图里的公告逐条标（read-all 只覆盖个人通知）。
      const annIds = items.value.filter((i) => i.kind === 'announcement' && !i.read).map((i) => i.id)
      await Promise.all(annIds.map((id) => markAnnouncementRead(id).catch(() => undefined)))
      items.value = items.value.map((i) => ({ ...i, read: true }))
    } finally {
      await refreshUnread()
    }
  }

  // 操作型 CTA：accept / dismiss。处理后转灰态**不消失**（留痕）。
  async function act(item: DisplayItem, action: 'accept' | 'dismiss') {
    if (item.kind !== 'notification') return
    try {
      const st = await postAction(item.id, action)
      item.actionState = (st as DisplayItem['actionState']) || (action === 'accept' ? 'accepted' : 'dismissed')
      item.read = true
    } finally {
      await refreshUnread()
    }
  }

  return {
    open,
    focusId,
    activeTab,
    items,
    loading,
    error,
    unread,
    unreadTotal,
    badgeText,
    dotKind,
    categoryUnread,
    refreshUnread,
    applyUnread,
    applyReadState,
    applyNew,
    openCenter,
    close,
    setTab,
    loadActive,
    markRead,
    markAllReadCurrent,
    act,
  }
})

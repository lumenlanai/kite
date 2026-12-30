<script setup lang="ts">
// 通知中心右抽屉：5 tab（会话/系统公告/机器分享/账单会员/安全）+ 子角标 + 已读态
// + 操作型「接受分享」占位 CTA + 批量已读。复用 OnboardModal/DirPicker 的 .ovl/.ovl.open 蒙版（z-index 100）。
// 移动端（≤680px）降全屏 sheet（mobile web 是唯一通知面、无原生 push）。DB 权威：列表 / 计数都从 store（REST/WS 纠偏）。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { storeToRefs } from 'pinia'
import { useNotifyStore, visibleTabs, type DisplayItem } from '../stores/notify'
import { useSettingsUiStore } from '../stores/settingsUi'
import { useFleetStore } from '../stores/fleet'
import type { NotifyCategory } from '../api/notify'
import { humanSince } from '../util/format'
import { t } from '../i18n'
import { agentNoticeCopy } from '../util/actionSubmissionCopy'
import { laneStartedNotice } from '../util/laneStartedCopy'
import MarkdownRenderer from './MarkdownRenderer.vue'
import BellIcon from './icons/BellIcon.vue'
import { isUnreadNotification } from '../api/notifyNative'
import GearIcon from './icons/GearIcon.vue'
import { settingsTabVisible, SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'
import { toast } from '../composables/useToast'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { useNotifyCenterStore, KNOWN_PRODUCTS, type CenterTab } from '../stores/notifyCenter'
import { allowedNotifyLink, type CenterNotification, type NotifyAction } from '../api/notifyCenter'
import { notifyActionTarget, notifyTargetPath, parseNotifyTarget, resolveNotifyTarget, type ResolvedNotifyTarget } from '../lib/notifyTarget'
import { rewriteLegacyPath } from '../router/legacyRedirects'
import { upgradeWaitingNotice } from '../util/resumeFailureNotice'
import { containerNotice } from '../util/containerNotice'
import { sessionPath } from '../util/sessionRoute'
import type { MessageKey } from '../i18n'

const notify = useNotifyStore()
const settingsUi = useSettingsUiStore()
// 团队版没有个人「通知外发」（渠道由部署管理员在团队里统一配置），页头不给设置齿轮。
const notifySettings = settingsTabVisible('notify')
const fleet = useFleetStore()
const routeDialogs = useRouteDialogsStore()
// 想请你看一眼的页面：通知只负责「跳过去」，打开 / 不用看了都在「等你决定」牌堆里做（只留一套实现）。
function jumpToView(id: string) {
  notify.close()
  routeDialogs.open('waiting', { view: id })
}
const router = useRouter()
const { open, activeTab, items, loading, error } = storeToRefs(notify)

// ── 统一通知中心─────────────────────────────────────
// notify 为权威时，面板展示全生态通知：按分类分页签、每条标来源（不再按产品筛）。legacy / shadow 时下面这些都不出现，
// 面板照旧只有云鸢自己的通知。
const center = useNotifyCenterStore()
const useCenter = computed(() => center.active)
const finishedExpanded = ref(false)
const finishedCount = computed(() => center.items.filter(n => isFinished(n) && !isUnreadNotification(n)).length)
const visibleCenterItems = computed(() => finishedCount.value > 3 && !finishedExpanded.value ? center.items.filter(n => !isFinished(n) || isUnreadNotification(n)) : center.items)
watch(() => `${center.tab}:${center.unreadOnly}`, () => { finishedExpanded.value = false })

function centerTabLabel(tab: CenterTab): string {
  return t(`notifyCenter.tab.${tab}` as MessageKey)
}
function centerTabBadge(tab: CenterTab): string {
  const n = center.tabUnread(tab)
  return n > 99 ? '99+' : n > 0 ? String(n) : ''
}
function productName(p: string): string {
  return (KNOWN_PRODUCTS as readonly string[]).includes(p) ? t(`notifyCenter.product.${p}` as MessageKey) : t('notifyCenter.product.other')
}
// 读失败的说法：只讲用户能感知的事，码不上界面。维护中（fence）读也读不到，统一说「维护中、稍后再试」。
const centerError = computed(() => {
  if (center.fenced) return t('notifyCenter.fenced')
  const code = center.error || center.capsError || center.streamError
  if (!code) return ''
  if (code === 'notify.client_error') return t('notifyCenter.errorClient')
  return code === 'notify.unauthorized' || code === 'notify.insufficient_scope' ? t('notifyCenter.errorAuth') : t('notifyCenter.error')
})
async function retryCenter() {
  await center.resolve(true)
  // 重新判定后回到现有面板：按现有面板重读。
  if (center.authority === 'legacy') await notify.loadActive()
  else await center.load()
}

// 去哪：云鸢自己的通知一律经 resolveNotifyTarget（lib/notifyTarget.ts）——语义目的地优先，
// 历史通知按类型推断、存下的旧路由先改写成新页；其它产品打开登记的 HTTPS（新标签）；都没有就不可点。
const centerTarget = (n: CenterNotification): unknown => n.target ?? n.source?.target
function centerResolved(n: CenterNotification): ResolvedNotifyTarget | null {
  if (n.product !== 'kite') return null
  const r = resolveNotifyTarget({
    id: n.id, type: n.type, category: n.category, target: centerTarget(n), payload: n.source?.payload,
    productRoute: n.deepLink?.productRoute, announcement: !!(n.announcementId || n.source?.announcementId),
  })
  // 公告本身就在这个面板里，点开不必再跳；只剩历史记录的旧分享卡不可点。
  if (n.type === 'share.granted' && shareDisposition(n.type, n.source?.payload, centerTarget(n)) !== 'manage') return null
  return r && r.target?.kind !== 'announcement' ? r : null
}

// 旧分享卡：能对上你真实分享的引导到分享管理；对不上的只读、标「历史记录」。
// 依据以 relay 明写的 shareDisposition 为准（它按你真实的分享核过）；没写时才看语义目的地是不是分享管理。
// 目的地是 share 不等于分享还在——relay 对所有分享通知都给 share 目的地，historical 必须压过它（复审 B-R3）。
// 光有 machineId 不算承接过的证据。
const SHARE_TARGET: ResolvedNotifyTarget = { target: { kind: 'share' }, path: notifyTargetPath({ kind: 'share' }) }
function shareDisposition(type: string | undefined, payload: Record<string, unknown> | undefined, target?: unknown): '' | 'manage' | 'historical' {
  if (type !== 'share.granted') return ''
  if (payload?.shareDisposition === 'historical') return 'historical'
  if (payload?.shareDisposition === 'manage' || (parseNotifyTarget(target) ?? parseNotifyTarget(payload?.target))?.kind === 'share') return 'manage'
  return 'historical'
}
function openShares() {
  goTarget(SHARE_TARGET)
}
function webUrl(n: CenterNotification): string {
  return allowedNotifyLink(n.deepLink?.webUrl ?? '')
}
// 整条卡片就是一个跳转。通知明写了目的地（target）就只听它（复审 B-R4）——历史 actions 里冻结的旧路由不能盖过它；
// 没写的历史通知才先看自带的「去哪」类动作，再按类型推断 / 旧路由改写；都没有就不可点。
// 旧分享卡只看 shareDisposition：历史记录整卡只读，连外链兜底也不给（复审 B-R3）。
type JumpTarget = { kind: 'action'; action: NotifyAction } | { kind: 'route'; to: ResolvedNotifyTarget } | { kind: 'url'; url: string }
function jumpTarget(n: CenterNotification): JumpTarget | null {
  if (n.product === 'kite' && n.type === 'share.granted') {
    return shareDisposition(n.type, n.source?.payload, centerTarget(n)) === 'manage' ? { kind: 'route', to: SHARE_TARGET } : null
  }
  const resolved = centerResolved(n)
  if (resolved?.explicit) return { kind: 'route', to: resolved }
  const action = itemActions(n).find((a) => isJumpAction(a) && jumpActionReady(n, a))
  if (action) return { kind: 'action', action }
  if (resolved) return { kind: 'route', to: resolved }
  const url = webUrl(n)
  return url ? { kind: 'url', url } : null
}
function centerTitle(n: CenterNotification): string {
  const lane = n.product === 'kite' && n.type === 'session.lane_started' ? laneStartedNotice(n.source?.payload) : null
  if (lane) return lane.title
  const submission = n.product === 'kite' && n.type === 'agent.notice' ? agentNoticeCopy(n.source?.payload) : null
  if (submission) return submission.title
  if (n.product === 'kite' && n.type === 'machine.offline') return t('notifyCenter.machineOffline')
  if (n.product === 'kite' && n.type === 'machine.upgrade_waiting') return upgradeWaitingNotice(n.source?.payload, n.body).title
  const container = n.product === 'kite' ? containerNotice(n.type, n.source?.payload) : null
  if (container) return container.title
  return n.title
}
function centerBody(n: CenterNotification): string {
  const lane = n.product === 'kite' && n.type === 'session.lane_started' ? laneStartedNotice(n.source?.payload) : null
  if (lane) return lane.body
  const submission = n.product === 'kite' && n.type === 'agent.notice' ? agentNoticeCopy(n.source?.payload) : null
  if (submission) return submission.body
  if (n.product === 'kite' && n.type === 'machine.offline') {
    const payload = n.source?.payload
    const name = typeof payload?.machineLabel === 'string' ? payload.machineLabel : ''
    return name ? t('notifyCenter.machineOfflineBody', { machine: name }) : t('notifyCenter.machineOfflineBodyGeneric')
  }
  if (n.product === 'kite' && n.type === 'machine.upgrade_waiting') return upgradeWaitingNotice(n.source?.payload, n.body).body
  const container = n.product === 'kite' ? containerNotice(n.type, n.source?.payload) : null
  if (container) return container.body
  return n.body
}
function openCenterItem(n: CenterNotification) {
  const target = jumpTarget(n)
  if (!target) return
  if (target.kind === 'action') {
    void runAction(n, target.action)
    return
  }
  if (isUnreadNotification(n)) void center.markRead(n)
  if (target.kind === 'route') {
    goTarget(target.to)
    return
  }
  window.open(target.url, '_blank', 'noopener,noreferrer')
}

// 按目的地走：决策在当前页开「等你决定」；会话先确认还在再选中；首页上的弹框 / 设置意图留在当前页开；其余整页跳。
function goTarget(to: ResolvedNotifyTarget) {
  const tg = to.target
  if (tg?.kind === 'decision') {
    notify.close()
    const focus: { decision?: string; session?: string; view?: string } = {}
    if (tg.decisionId) focus.decision = tg.decisionId
    else if (tg.sessionId) focus.session = tg.sessionId
    else if (tg.viewId) focus.view = tg.viewId
    routeDialogs.open('waiting', focus)
    return
  }
  if (tg?.kind === 'session' && tg.sessionId) {
    openSession(tg.sessionId)
    return
  }
  const u = new URL(to.path, 'https://kite.invalid')
  if (u.pathname === '/' && (u.searchParams.has('dialog') || u.searchParams.has('settings'))) {
    const cur = router.currentRoute.value
    const intent: Record<string, string> = {}
    u.searchParams.forEach((v, k) => { intent[k] = v })
    leave(() => router.push({ path: cur.path, query: { ...cur.query, ...intent }, hash: cur.hash }))
    return
  }
  leave(() => router.push(to.path))
}
async function openSession(sessionId: string) {
  if (!fleet.hasSession(sessionId)) {
    // 很久以前结束的会话不在已加载的列表里：按编号补取，取不到才说打不开。
    const found = await fleet.resolveSession(sessionId).catch(() => null)
    if (!found) {
      toast(t('notify.sessionUnavailable'))
      return
    }
  }
  const previous = fleet.selectedSessionId
  fleet.selectSession(sessionId)
  notify.close()
  void router.push(sessionPath(sessionId)).catch(() => {
    if (previous && fleet.hasSession(previous)) fleet.selectSession(previous)
    notify.open = true
    toast(t('notify.sessionOpenFailed'))
  })
}
/** 这件事已有结果：接受 / 忽略（本次或服务端记录）。 */
function outcomeOf(n: CenterNotification): '' | 'accepted' | 'dismissed' {
  // 旧分享卡的接受 / 忽略状态不再显示（D5），改由 shareDisposition 说话。
  if (n.type === 'share.granted') return ''
  const acted = center.acted[n.id]
  if (acted === 'accepted' || acted === 'dismissed') return acted
  const st = n.source?.actionState
  return st === 'accepted' || st === 'dismissed' ? st : ''
}
/** 终态：已处理 / 已接受 / 已忽略 / 已撤回——不再有「标为已处理」可点；「全部已读」只标已读，不替用户做决定。 */
function isFinished(n: CenterNotification): boolean {
  return !!n.handledAt || !!n.revokedAt || !!outcomeOf(n) || center.acted[n.id] === 'opened'
}
/** 行内小链接：未读才有「标为已读」，没结束才有「标为已处理」；都没有就整块不画。 */
function showOps(n: CenterNotification): boolean {
  return !center.fenced && (!n.readAt || !isFinished(n))
}
async function handleItem(n: CenterNotification) {
  if (!(await center.markHandled(n))) toast(t('notifyCenter.writeFailed'))
}
async function readItem(n: CenterNotification) {
  if (!(await center.markRead(n))) toast(t('notifyCenter.writeFailed'))
}

// 行内动作（主持 2026-10-07 定：保留）。映射与 KN 一致（coord/KN/PRODUCT-ACTIONS.md）：只认 product=kite 且
// kind=product_action 的白名单 id；动作仍调云鸢原接口、认云鸢自己的权限与确认；通知里的数据只给上下文、不授权。
// 成功后**不**调 notify 的「已处理」——那由云鸢业务写回；面板先本地收起按钮，再重取这一条的权威记录。
// 旧分享卡的「接受 / 忽略」已退役：那只写过审计、从没建过授权；平台存量里还带着也不画。
// 调试页通知的「忽略」同样退役：等你看的调试页只在「等你决定」里处理，平台存量里带着也不画。
const KITE_ACTIONS: Record<string, MessageKey> = {
  'debug.open': 'debug.ask.open',
  'decision.open': 'notifyCenter.action.decide',
  'action.open': 'waiting.open',
  'session.open': 'waiting.open',
  'upgrade.open': 'tree.upgradeNowAction',
}
/** 会改变业务状态的两类：只在申请还待处理、通知没处理 / 撤回 / 过期时出现（读过不算处理）。 */
const PENDING_ONLY = new Set(['debug.open'])
const PRIMARY_ACTIONS = new Set(['debug.open'])
/** 「去哪」类：整条卡片已经是跳转，不再单独画按钮；其余（接受 / 忽略 / 立即更新 等）才是真动作。 */
const JUMP_ACTIONS = new Set(['decision.open', 'action.open', 'session.open', 'upgrade.open'])
const JUMP_ACTION_KIND: Record<string, string> = { 'decision.open': 'decision', 'action.open': 'action', 'session.open': 'session', 'upgrade.open': 'machine.upgrade' }
function isJumpAction(a: NotifyAction): boolean {
  return a.kind === 'open' || (a.kind === 'product_action' && JUMP_ACTIONS.has(a.id))
}
/** 动作所需的目标信息齐了才算可跳（缺了就不假装能点）。 */
function jumpActionReady(n: CenterNotification, a: NotifyAction): boolean {
  if (a.kind === 'open') return !!openTarget(n, a.route)
  return a.id === 'decision.open' || !!notifyActionTarget(a.id, n.source?.payload)
}
function isKiteAction(id: string): boolean {
  return Object.prototype.hasOwnProperty.call(KITE_ACTIONS, id)
}
function legacyIdOf(n: CenterNotification): string {
  return (n.source?.legacyId ?? n.legacyId ?? '').trim()
}
/** 真动作（改业务 / 做一件事）：保留为按钮，点它不触发整条跳转。 */
function itemButtons(n: CenterNotification): NotifyAction[] {
  return itemActions(n).filter((a) => !isJumpAction(a))
}
function itemActions(n: CenterNotification): NotifyAction[] {
  if (n.handledAt || n.revokedAt || center.fenced || center.acted[n.id]) return []
  const pending = n.source?.actionState === 'pending'
  return (n.actions ?? []).filter((a) => {
    if (a.kind === 'product_action') {
      if (n.product !== 'kite' || !isKiteAction(a.id)) return false
      return !PENDING_ONLY.has(a.id) || pending
    }
    if (a.kind === 'open') return !!openTarget(n, a.route)
    return false
  })
}
/** 分享 / 调试动作缺旧通知 id：显示为不可用（不拿平台 id 冒充），并重取一次权威记录。 */
function actionUnavailable(n: CenterNotification, a: NotifyAction): boolean {
  return PENDING_ONLY.has(a.id) && !legacyIdOf(n)
}
function noteUnavailable(n: CenterNotification) {
  center.refetchOnce(n)
}
watch(
  () => center.items,
  (list) => {
    for (const n of list) if (itemActions(n).some((a) => actionUnavailable(n, a))) noteUnavailable(n)
  },
  { immediate: true, deep: true },
)
function actionLabel(a: NotifyAction): string {
  return isKiteAction(a.id) ? t(KITE_ACTIONS[a.id]!) : a.label
}
function openTarget(n: CenterNotification, route?: string): string {
  const r = (route ?? '').trim()
  if (n.product === 'kite' && r.startsWith('/') && !r.startsWith('//')) return rewriteLegacyPath(r)
  return allowedNotifyLink(r)
}
function payloadString(n: CenterNotification, key: string): string {
  const v = n.source?.payload?.[key]
  return typeof v === 'string' ? v.trim() : ''
}
// 数据合并之前留下的「有个调试页想给你看」通知：现在页面请求在「等你决定」牌堆里，这里只剩一条留痕。
function isLegacyDebugAsk(n: CenterNotification): boolean {
  return !!legacyIdOf(n) && !!payloadString(n, 'machineId') && Number.isInteger(Number(n.source?.payload?.port))
}
function leave(go: () => Promise<unknown>) {
  notify.close()
  void go().catch(() => {
    notify.open = true
    toast(t('notifyCenter.openFailed'))
  })
}
const actionBusy = ref('')
async function runAction(n: CenterNotification, a: NotifyAction) {
  if (actionBusy.value) return
  if (actionUnavailable(n, a)) {
    noteUnavailable(n)
    return
  }
  actionBusy.value = n.id
  try {
    if (a.kind === 'open') {
      const target = openTarget(n, a.route)
      if (isUnreadNotification(n)) void center.markRead(n)
      if (target.startsWith('/')) leave(() => router.push(target))
      else window.open(target, '_blank', 'noopener,noreferrer')
      return
    }
    const legacyId = legacyIdOf(n)
    switch (a.id) {
      case 'debug.open': {
        if (!isLegacyDebugAsk(n)) throw new Error('missing')
        if (isUnreadNotification(n)) void center.markRead(n)
        jumpToView(legacyId)
        return
      }
      case 'decision.open':
      case 'action.open':
      case 'session.open':
      case 'upgrade.open': {
        // 通知明写的同类目的地带的定位更全（决策可按会话 / 页面卡定位），先用它。
        const explicit = centerResolved(n)
        if (explicit?.explicit && explicit.target?.kind === JUMP_ACTION_KIND[a.id]) {
          if (isUnreadNotification(n)) void center.markRead(n)
          goTarget(explicit)
          return
        }
        const tg = notifyActionTarget(a.id, n.source?.payload)
        if (!tg) throw new Error('missing')
        if (isUnreadNotification(n)) void center.markRead(n)
        goTarget({ target: tg, path: notifyTargetPath(tg) })
        return
      }
    }
  } catch {
    toast(t('notifyCenter.writeFailed'))
  } finally {
    actionBusy.value = ''
  }
}

// 全部已读 / 本类已读：点了直接生效，不再二次确认（可随时再收到新通知，标已读本身无损）。
// 点击那一刻冻结范围、截止时刻与快照游标：之后才到的通知不被误标。
const readAllBusy = ref(false)
async function onReadAllClick(scope: 'tab' | 'all') {
  if (!useCenter.value) {
    void notify.markAllReadCurrent(scope)
    return
  }
  if (readAllBusy.value) return
  const key = typeof crypto !== 'undefined' && 'randomUUID' in crypto ? crypto.randomUUID() : `ra_${Date.now()}_${Math.random().toString(36).slice(2)}`
  const frozen = center.freezeReadAll(scope, key)
  if (!frozen) {
    // 还没读到这一页（没有快照可冻结）：说清楚，而不是点了没反应。维护中按钮本就停用。
    if (!center.fenced) toast(t('notifyCenter.readAllNotReady'))
    return
  }
  readAllBusy.value = true
  try {
    const affected = await center.readAll(frozen)
    toast(affected === null ? t('notifyCenter.writeFailed') : t('notifyCenter.readAllDone'))
  } finally {
    readAllBusy.value = false
  }
}

// 通知外发设置入口：此前整页跳 /notify-settings（用户反馈「右上角还隐藏了设置」——
// 藏在抽屉标题栏、且点了会把人从当前页带走）。现改为开统一设置弹框并定位「通知」tab，不再离开当前页。
// 仍先关抽屉：抽屉 .ovl 的 z-index(100) 高于设置弹框(90)，不关会盖住它。
function openSettings(e?: Event) {
  // 锚点要在关抽屉之前取：抽屉一关，这颗齿轮就从页面上消失了。
  settingsUi.openAt('notify', e)
  notify.close()
}

function tabLabel(cat: NotifyCategory): string {
  if (cat === 'system' && !surfaceVisible(SURFACE.platformAnnouncements)) return t('notify.tab.localSystem')
  return t(`notify.tab.${cat}` as MessageKey)
}
// 子角标：该分类未读数（>0 才渲；超阈 99+）。安全/账单失败类红点由 urgent 表达，这里子角标统一中性。
function tabBadge(cat: NotifyCategory): string {
  const n = notify.categoryUnread(cat)
  return n > 99 ? '99+' : n > 0 ? String(n) : ''
}


// 定位那一条（?notification=<id>）：列表里出现了就滚过去、亮一下；一直没出现（已过期 / 在别的页签）就算了。
watch(
  () => [open.value, notify.focusId, items.value.length, center.items.length] as const,
  async ([isOpen, id]) => {
    if (!isOpen || !id) return
    await nextTick()
    const el = [...document.querySelectorAll<HTMLElement>('.nc [data-notify-id]')].find((x) => x.dataset.notifyId === id)
    if (!el) return
    notify.focusId = ''
    el.scrollIntoView?.({ block: 'center' })
    el.classList.add('focus')
    setTimeout(() => el.classList.remove('focus'), 2400)
  },
)

function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || !open.value) return
  notify.close()
}
onMounted(() => window.addEventListener('keydown', onKey))
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))

// 旧面板的条目折成同一个形状，去哪同样由 resolveNotifyTarget 决定。
function legacyResolved(it: DisplayItem): ResolvedNotifyTarget | null {
  if (it.kind === 'announcement') return null
  const disp = shareDisposition(it.notifType, it.payload, it.target)
  if (disp) return disp === 'manage' ? SHARE_TARGET : null
  const r = resolveNotifyTarget({ id: it.id, type: it.notifType, category: it.category, target: it.target, payload: it.payload })
  // 与统一中心同一个结论，不再另设可点名单（复审 B-R6）；只有公告本身就在这个面板里，不必再跳。
  return r && r.target?.kind !== 'announcement' ? r : null
}
function isPendingDebugAsk(it: DisplayItem): boolean {
  return it.kind === 'notification' && it.notifType === 'debug.tunnel.ask' && it.actionState === 'pending'
}
// 打开抽屉点开某条即标已读（公告 / 普通通知）。操作型分享 CTA 仍由 click.stop 独立处理。
function onItemClick(it: DisplayItem) {
  if (!it.read && !isPendingDebugAsk(it)) void notify.markRead(it)
  // 还在等你看的调试页：就在当前页打开「等你决定」里那张页面卡（与通知中心的「打开」同一处实现）。
  if (isPendingDebugAsk(it)) {
    jumpToView(it.id)
    return
  }
  const to = legacyResolved(it)
  if (to) goTarget(to)
}
</script>

<template>
  <div class="ovl" :class="{ open }" data-testid="notify-center" @click.self="notify.close()">
    <aside class="nc" :class="{ 'is-center': useCenter }" role="dialog" aria-modal="true" :aria-label="t('notify.title')">
      <header class="nc-head">
        <span class="nc-ttl">{{ t('notify.title') }}</span>
        <button type="button" class="nc-allread" :disabled="useCenter ? center.fenced || readAllBusy || !center.anyUnread : false" data-testid="notify-read-all" @click="onReadAllClick('all')">
          {{ t('notify.markAllRead') }}
        </button>
        <!-- 团队版的通知渠道由部署管理员在团队里统一配置，个人没有「通知外发」：不给这颗齿轮（不留空位）。 -->
        <button v-if="notifySettings" type="button" class="nc-settings" :title="t('notify.channels.title')" :aria-label="t('notify.channels.title')" data-testid="notify-settings-entry" @click="openSettings">
          <GearIcon :size="15" />
        </button>
        <button type="button" class="nc-x" :aria-label="t('common.close')" @click="notify.close()">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round">
            <path d="M6 6l12 12M18 6L6 18" />
          </svg>
        </button>
      </header>

      <!-- 统一通知中心：分类页签 + 产品筛选 -->
      <template v-if="useCenter">
        <nav class="nc-tabs" role="tablist" data-testid="notify-center-tabs">
          <button
            v-for="tab in center.visibleTabs"
            :key="tab"
            type="button"
            role="tab"
            class="nc-tab"
            :class="{ on: center.tab === tab }"
            :data-tab="tab"
            :aria-selected="center.tab === tab"
            @click="center.setTab(tab)"
          >
            {{ centerTabLabel(tab) }}
            <span v-if="centerTabBadge(tab)" class="nc-tab-badge">{{ centerTabBadge(tab) }}</span>
          </button>
        </nav>
      </template>
      <nav v-else class="nc-tabs" role="tablist">
        <button
          v-for="cat in visibleTabs()"
          :key="cat"
          type="button"
          role="tab"
          class="nc-tab"
          :class="{ on: activeTab === cat }"
          :data-tab="cat"
          :aria-selected="activeTab === cat"
          @click="notify.setTab(cat)"
        >
          {{ tabLabel(cat) }}
          <span v-if="tabBadge(cat)" class="nc-tab-badge" :class="{ urgent: cat === 'security' }">{{ tabBadge(cat) }}</span>
        </button>
      </nav>

      <div class="nc-actions">
        <span v-if="useCenter && center.unreadRemaining" class="nc-more-unread">{{ t('notifyCenter.moreUnread', { n: center.unreadRemaining }) }}</span>
        <button v-if="useCenter && (center.tabUnread(center.tab) || center.unreadOnly)" type="button" class="nc-tabread nc-unread-filter" :class="{ on: center.unreadOnly }" :aria-pressed="center.unreadOnly" data-testid="notify-unread-filter" @click="center.showUnread()">{{ t(center.unreadOnly ? 'notifyCenter.showAll' : 'notifyCenter.showUnread') }}</button>
        <!-- 「其他」页签与「其它产品」筛选下接口说不准范围：不提供「本类已读」。 -->
        <button v-if="!useCenter || center.canReadTab" type="button" class="nc-tabread" :disabled="useCenter ? center.fenced || readAllBusy || !center.tabHasUnread : false" data-testid="notify-read-tab" @click="onReadAllClick('tab')">
          {{ t('notify.markTabRead') }}
        </button>
      </div>

      <div v-if="useCenter" class="nc-body" data-testid="notify-center-body">
        <div v-if="centerError" class="nc-errbar" role="status" data-testid="notify-center-error">
          <span :data-testid="center.fenced ? 'notify-fenced' : undefined">{{ centerError }}<template v-if="center.items.length"> {{ t('notifyCenter.staleNote') }}</template></span>
          <button type="button" class="nc-retry" data-testid="notify-center-retry" @click="retryCenter">{{ t('notifyCenter.retry') }}</button>
        </div>
        <div v-if="center.loading && !center.items.length" class="nc-loading" aria-busy="true" data-testid="notify-skeleton">
          <div v-for="i in 3" :key="i" class="nc-skeleton" aria-hidden="true"><span></span><span></span></div>
          <p class="nc-loading-note" role="status">{{ t(center.slowLoading ? 'notifyCenter.loadingSlow' : 'notify.loading') }}</p>
        </div>
        <p v-else-if="center.loading && center.slowLoading" class="nc-loading-note" role="status">{{ t('notifyCenter.loadingSlow') }}</p>
        <div v-else-if="!center.items.length && !centerError && !center.nextCursor" class="nc-empty" data-testid="notify-empty"><BellIcon :size="28" /><p>{{ t(center.unreadOnly ? 'notifyCenter.noUnread' : 'notify.empty') }}</p><button type="button" class="nc-retry" @click="center.unreadOnly ? center.showUnread() : retryCenter()">{{ t(center.unreadOnly ? 'notifyCenter.showAll' : 'notifyCenter.refresh') }}</button></div>
        <ul v-if="center.items.length" class="nc-list" data-testid="notify-center-list">
          <li
            v-for="n in visibleCenterItems"
            :key="n.id"
            class="nc-item"
            :class="{ unread: isUnreadNotification(n), urgent: n.urgent, done: !!n.handledAt, jump: !!jumpTarget(n) }"
            :data-read="isUnreadNotification(n) ? '0' : '1'"
            :data-product="n.product"
            :data-jump="jumpTarget(n) ? '1' : '0'"
            :data-notify-id="n.id"
            @click="openCenterItem(n)"
          >
            <span class="nc-dot" :class="{ urgent: n.urgent }"></span>
            <div class="nc-main">
              <!-- 整张卡片是一个跳转：标题是真按钮（可 Tab、回车 / 空格触发、读屏读标题），其伪元素铺满整张卡片；
                   卡内真动作与「标为已读」另浮在其上，点它们不触发跳转。 -->
              <button v-if="jumpTarget(n)" type="button" class="nc-jump" data-testid="notify-item-jump" :aria-describedby="n.body ? `nc-body-${n.id}` : undefined">
                <span class="nc-item-ttl nc-clamp">{{ centerTitle(n) }}</span>
              </button>
              <div v-else class="nc-item-ttl nc-clamp">{{ centerTitle(n) }}</div>
              <div v-if="n.body" :id="`nc-body-${n.id}`" class="nc-item-body plain nc-clamp">{{ centerBody(n) }}</div>
              <div class="nc-item-meta">
                <span class="nc-src" data-testid="notify-item-product">{{ productName(n.product) }}</span>
                <span class="nc-time">{{ humanSince(n.createdAt) }}</span>
                <span v-if="shareDisposition(n.type, n.source?.payload, centerTarget(n)) === 'historical'" class="nc-state" data-testid="notify-share-historical">{{ t('notify.share.historical') }}</span>
                <span v-else-if="outcomeOf(n) === 'dismissed'" class="nc-state">{{ t('notify.dismissed') }}</span>
                <span v-else-if="n.handledAt" class="nc-state">{{ t('notifyCenter.handled') }}</span>
                <span v-if="!itemButtons(n).length && showOps(n)" class="nc-ops" @click.stop>
                  <button v-if="isUnreadNotification(n)" type="button" class="nc-op" data-testid="notify-item-read" @click="readItem(n)">{{ t('notifyCenter.markRead') }}</button>
                  <button v-if="!isFinished(n)" type="button" class="nc-op" data-testid="notify-item-handle" @click="handleItem(n)">{{ t('notifyCenter.markHandled') }}</button>
                </span>
              </div>
              <div v-if="shareDisposition(n.type, n.source?.payload, centerTarget(n)) === 'manage'" class="nc-cta" @click.stop>
                <button type="button" class="nc-accept" data-testid="notify-share-manage" @click="openShares">{{ t('notify.share.manage') }}</button>
              </div>
              <!-- 行内动作：仍调云鸢原接口；做完记「已处理」。 -->
              <div v-if="itemButtons(n).length" class="nc-cta" data-testid="notify-item-actions" @click.stop>
                <button
                  v-for="a in itemButtons(n)"
                  :key="a.id"
                  type="button"
                  :class="PRIMARY_ACTIONS.has(a.id) ? 'nc-accept' : 'nc-dismiss'"
                  :data-action="a.id"
                  :disabled="actionBusy === n.id || actionUnavailable(n, a)"
                  :title="actionUnavailable(n, a) ? t('notifyCenter.actionUnavailable') : undefined"
                  @click="runAction(n, a)"
                >{{ actionLabel(a) }}</button>
              </div>
            </div>
          </li>
        </ul>
        <button v-if="finishedCount > 3" type="button" class="nc-more" :aria-expanded="finishedExpanded" data-testid="notify-finished-toggle" @click="finishedExpanded = !finishedExpanded">{{ t(finishedExpanded ? 'notifyCenter.hideFinished' : 'notifyCenter.showFinished', { n: finishedCount }) }}</button>
        <button v-if="center.nextCursor" type="button" class="nc-more" :disabled="center.loadingMore" data-testid="notify-center-more" @click="center.loadMore()">{{ t(center.loadingMore ? 'notify.loading' : 'notifyCenter.more') }}</button>
      </div>
      <div v-else class="nc-body">
        <div v-if="loading" class="nc-msg">{{ t('notify.loading') }}</div>
        <div v-else-if="error" class="nc-msg nc-err">{{ error }}</div>
        <div v-else-if="!items.length" class="nc-empty">{{ t('notify.empty') }}</div>
        <ul v-else class="nc-list">
          <li
            v-for="it in items"
            :key="it.kind + it.id"
            class="nc-item"
            :class="{ unread: !it.read, urgent: it.urgent, done: it.actionState === 'dismissed' || shareDisposition(it.notifType, it.payload, it.target) === 'historical' }"
            :data-read="it.read ? '1' : '0'"
            :data-notify-id="it.id"
            :role="legacyResolved(it) ? 'button' : undefined"
            :tabindex="legacyResolved(it) ? 0 : undefined"
            @click="onItemClick(it)"
            @keydown.enter.prevent="onItemClick(it)"
            @keydown.space.prevent="onItemClick(it)"
          >
            <span class="nc-dot" :class="{ urgent: it.urgent }"></span>
            <div class="nc-main">
              <div class="nc-item-ttl">{{ (it.notifType === 'agent.notice' && agentNoticeCopy(it.payload)?.title) || it.title }}</div>
              <div v-if="it.kind === 'announcement' && it.body" class="nc-item-body">
                <MarkdownRenderer :text="it.body" />
              </div>
              <div v-else-if="it.body" class="nc-item-body plain">{{ (it.notifType === 'agent.notice' && agentNoticeCopy(it.payload)?.body) || it.body }}</div>
              <div class="nc-item-meta">
                <span class="nc-time">{{ humanSince(it.createdAt) }}</span>
                <span v-if="shareDisposition(it.notifType, it.payload, it.target) === 'historical'" class="nc-state" data-testid="notify-share-historical">{{ t('notify.share.historical') }}</span>
                <span v-else-if="it.actionState === 'dismissed' && !shareDisposition(it.notifType, it.payload, it.target)" class="nc-state">{{ t('notify.dismissed') }}</span>
              </div>
              <!-- 旧分享卡（D5）：能对上真实分享的给「去分享管理」，其余只读。 -->
              <div v-if="shareDisposition(it.notifType, it.payload, it.target) === 'manage'" class="nc-cta" @click.stop>
                <button type="button" class="nc-accept" data-testid="notify-share-manage" @click="openShares">{{ t('notify.share.manage') }}</button>
              </div>
            </div>
          </li>
        </ul>
      </div>
    </aside>
  </div>
</template>

<style scoped>
/* 蒙版（z-index 100）：居中弹框（[真机反馈 #2]：通知从右抽屉改弹框）+ 点空白关闭。 */
.ovl {
  display: none;
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  z-index: var(--z-drawer);
  align-items: flex-start;
  justify-content: center;
  padding: 6vh 20px;
}
.ovl.open {
  display: flex;
}
.nc {
  background: var(--paper);
  width: min(440px, 100%);
  max-height: 82vh;
  display: flex;
  flex-direction: column;
  border: 1px solid var(--line);
  border-radius: 16px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  overflow: hidden;
}
/* 页头、页签、操作行不随列表变长被压扁（.nc 是限高的纵向弹性容器，列表区独占可滚动高度）。 */
.nc-head,
.nc-tabs,
.nc-actions {
  flex: none;
}
.nc-head {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 14px 16px;
  border-bottom: 1px solid var(--line);
}
.nc-ttl {
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
  flex: 1;
}
.nc-allread {
  font-size: 12px;
  color: var(--azure);
  background: none;
  border: none;
  cursor: pointer;
  font-family: inherit;
}
.nc-allread:hover {
  text-decoration: underline;
}
.nc-settings {
  display: inline-flex;
  border: none;
  background: none;
  cursor: pointer;
  color: var(--ink-faint);
  padding: 2px;
  margin-left: 4px;
}
.nc-settings:hover {
  color: var(--azure);
}
.nc-x {
  display: inline-flex;
  border: none;
  background: none;
  cursor: pointer;
  color: var(--ink-faint);
  padding: 2px;
}
.nc-x:hover {
  color: var(--ink-2);
}
.nc-tabs {
  overflow-x: auto;
  display: flex;
  gap: 2px;
  padding: 8px 10px 0;
  border-bottom: 1px solid var(--line);
}
.nc-tab {
  flex: 1 0 auto;
  position: relative;
  font-size: 12.5px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-bottom: 2px solid transparent;
  padding: 8px 4px 9px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.nc-tab.on {
  color: var(--azure);
  border-bottom-color: var(--azure);
  font-weight: 600;
}
.nc-tab-badge {
  display: inline-block;
  min-width: 16px;
  padding: 0 4px;
  margin-left: 3px;
  font-size: 10px;
  line-height: 15px;
  border-radius: 999px;
  color: var(--on-accent);
  background: var(--azure);
  vertical-align: middle;
  font-weight: 600;
}
.nc-tab-badge.urgent {
  background: var(--vermilion);
}
/* 操作行：按钮靠右（与页头「全部已读」同侧），「还有 N 条未读」在左；行高固定，按钮出现 / 禁用不让列表位移。 */
.nc-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 10px;
  height: 22px;
  padding: 6px 14px 0;
}
.nc-tabread {
  font-size: 12px;
  line-height: 18px;
  color: var(--azure);
  background: none;
  border: none;
  border-radius: 5px;
  padding: 2px 6px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.nc-tabread:hover:not(:disabled) {
  background: var(--paper-3);
  text-decoration: underline;
}
.nc-tabread:disabled {
  color: var(--ink-faint);
  opacity: 0.6;
  cursor: default;
}
.nc-body {
  flex: 1;
  overflow-y: auto;
  padding: 6px 0 16px;
}
.nc-msg,
.nc-empty {
  padding: 28px 16px;
  text-align: center;
  color: var(--ink-faint);
  font-size: 13px;
}
.nc-err {
  color: var(--vermilion);
}
.nc-list {
  list-style: none;
  margin: 0;
  padding: 0;
}
.nc-item {
  display: flex;
  gap: 10px;
  padding: 12px 16px;
  border-bottom: 1px solid var(--line);
}
.nc:not(.is-center) .nc-item,
.nc-item[role='button'],
.nc-item.jump {
  cursor: pointer;
}
.nc:not(.is-center) .nc-item:hover,
.nc-item[role='button']:hover,
.nc-item.jump:hover {
  background: var(--paper-3);
}
/* 从通知链接进来要定位的那一条：亮一下再淡掉。 */
.nc-item.focus {
  background: var(--azure-wash);
  transition: background 180ms ease;
}
.nc-item[role='button']:focus-visible,
.nc-item.jump:has(.nc-jump:focus-visible) {
  outline: 2px solid var(--azure);
  outline-offset: -2px;
}
/* 统一通知中心里「整条就是一个跳转」：标题按钮的伪元素铺满整张卡片；卡内别的可点元素抬到它上面。 */
.nc-item.jump { position: relative; }
.nc-jump {
  display: block; width: 100%; margin: 0; padding: 0; border: none; background: none; text-align: left;
  font: inherit; color: inherit; cursor: pointer;
}
.nc-jump::after { content: ''; position: absolute; inset: 0; }
.nc-jump:focus-visible { outline: none; }
.nc-item.jump .nc-ops, .nc-item.jump .nc-cta { position: relative; z-index: 1; }
/* 已读降饱和；未读加粗 + 左色点（读/未读视觉差）。 */
.nc-item.done {
  opacity: 0.6;
}
.nc-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex: none;
  margin-top: 6px;
  background: transparent;
}
.nc-item.unread .nc-dot {
  background: var(--azure);
}
.nc-main {
  flex: 1;
  min-width: 0;
}
.nc-item-ttl {
  font-size: 13.5px;
  color: var(--ink-2);
}
.nc-item.unread .nc-item-ttl {
  color: var(--ink);
  font-weight: 600;
}
.nc-item-body {
  font-size: 12.5px;
  color: var(--ink-faint);
  margin-top: 3px;
  line-height: 1.5;
  word-break: break-word;
}
.nc-item-body.plain {
  white-space: pre-wrap;
}
.nc-item-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-top: 5px;
}
.nc-time {
  font-size: 11px;
  color: var(--ink-faint);
}
.nc-state {
  font-size: 11px;
  color: var(--ink-faint);
  background: var(--paper-3);
  border-radius: 4px;
  padding: 1px 6px;
}
.nc-cta {
  display: flex;
  gap: 8px;
  margin-top: 8px;
}
.nc-accept,
.nc-dismiss {
  font-size: 12px;
  border-radius: 6px;
  padding: 5px 12px;
  cursor: pointer;
  font-family: inherit;
  border: 1px solid var(--line);
}
.nc-accept {
  background: var(--azure);
  color: var(--on-accent);
  border-color: var(--azure);
}
.nc-accept:hover {
  filter: brightness(1.06);
}
.nc-dismiss {
  background: none;
  color: var(--ink-2);
}
.nc-dismiss:hover {
  background: var(--paper-3);
}
/* 统一通知中心：产品筛选、来源、行内操作、错误条、确认弹框。 */
/* 只作用于统一通知中心（.is-center）：现有面板的样式一处不改。 */
.nc.is-center { position: relative; }
.nc-more-unread { margin-right: auto; color: var(--ink-faint); font-size: 12px; white-space: nowrap; }
.nc.is-center .nc-allread:disabled { opacity: 0.45; cursor: default; text-decoration: none; }
.nc-clamp { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; overflow-wrap: anywhere; }
.nc-src { font-size: 11px; color: var(--ink-2); background: var(--paper-3); border-radius: 4px; padding: 1px 6px; white-space: nowrap; }
.nc-ops { margin-left: auto; display: flex; gap: 10px; }
.nc-op { font-size: 11.5px; color: var(--azure); background: none; border: none; padding: 0; cursor: pointer; font-family: inherit; white-space: nowrap; }
.nc-op:hover { text-decoration: underline; }
.nc-errbar {
  display: flex; align-items: center; gap: 10px; margin: 6px 14px 4px; padding: 8px 10px; border-radius: 8px;
  font-size: 12.5px; color: var(--ink-2); background: var(--paper-3);
}
.nc-errbar span { flex: 1; min-width: 0; }
.nc-retry { flex: none; font-size: 12px; color: var(--azure); background: none; border: none; cursor: pointer; font-family: inherit; }
.nc-more { display: block; margin: 10px auto 0; font-size: 12px; color: var(--azure); background: none; border: none; cursor: pointer; font-family: inherit; }
.nc.is-center .nc-accept:disabled { opacity: 0.6; cursor: default; }
/* 移动端全屏 sheet（≤680px）：占满，无原生 push 时这是唯一通知面。 */
@media (max-width: 680px) {
  .ovl {
    padding: 0;
    align-items: stretch;
    justify-content: stretch;
  }
  .nc {
    width: 100vw;
    max-height: 100vh;
    border: none;
    border-radius: 0;
  }
}
</style>

<style scoped>
.nc { animation: nc-enter 180ms ease-out; }
.nc-body { min-height: 180px; }
.nc-item, .nc-tab, .nc-state { transition: background-color 180ms, color 180ms, opacity 180ms; }
.nc button:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.nc-unread-filter { color: var(--azure); }
.nc-unread-filter.on { color: var(--azure); font-weight: 600; }
.nc-empty { display: flex; flex-direction: column; align-items: center; gap: 12px; min-height: 210px; justify-content: center; }
.nc-empty p { margin: 0; text-wrap: pretty; }
.nc-loading { padding: 10px 16px; }
.nc-skeleton { padding: 14px 0; border-bottom: 1px solid var(--line); }
.nc-skeleton span { display: block; height: 12px; width: 70%; margin: 8px 0; border-radius: 6px; background: var(--paper-3); animation: nc-pulse 1200ms ease-in-out infinite alternate; }
.nc-skeleton span + span { width: 90%; height: 9px; }
.nc-loading-note { margin: 12px 16px; color: var(--ink-faint); font-size: 12px; text-align: center; text-wrap: pretty; }
.nc-errbar { text-wrap: pretty; }
@keyframes nc-pulse { to { opacity: 0.4; } }
@keyframes nc-enter { from { opacity: 0; transform: translateY(-6px); } to { opacity: 1; transform: translateY(0); } }
@media (prefers-reduced-motion: reduce) { .nc, .nc-skeleton span { animation: none; } .nc-item, .nc-tab, .nc-state { transition: none; } }
</style>

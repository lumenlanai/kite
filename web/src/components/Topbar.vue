<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useRoute, useRouter } from 'vue-router'
import { useFleetStore } from '../stores/fleet'
import { useConnStore } from '../stores/conn'
import { useAuthStore } from '../stores/auth'
import { useNotifyStore } from '../stores/notify'
import { useActionAttentionStore } from '../stores/actionAttention'
import { inboxArrivalSeq, inboxArrivalViewIds } from '../composables/useInboxArrival'
import { useDecisionsStore } from '../stores/decisions'
import { useSettingsUiStore } from '../stores/settingsUi'
import { useWebCapsStore } from '../stores/webCaps'
import { t, locale, localeOptions, currentLocaleLabel, setLocale, type Locale } from '../i18n'
import ContactDialog from './ContactDialog.vue'
import NotificationCenter from './NotificationCenter.vue'
import OnboardingHelp from './OnboardingHelp.vue'
import BrandMark from './BrandMark.vue'
import GearIcon from './icons/GearIcon.vue'
import BellIcon from './icons/BellIcon.vue'
import MailIcon from './icons/MailIcon.vue'
import AppDownloadMenu from './AppDownloadMenu.vue'
import AnchoredPopover from './AnchoredPopover.vue'
import UserMenu from './UserMenu.vue'
import { useInboxCount, useWaitingCount } from '../composables/useWaitingCount'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { SURFACE, surfaceComponent, topbarEntryVisible } from '@lumenlanai/kite-web/surface'
import { topNavHook, type TopNavItem } from '@lumenlanai/kite-web/hooks'
import { useAppsStore } from '../stores/apps'
import { onAppsChanged } from '../apps/flowRuns'
import AppNavDialog from './AppNavDialog.vue'

const fleet = useFleetStore()
const conn = useConnStore()
const auth = useAuthStore()
const notify = useNotifyStore()
const actionAttention = useActionAttentionStore()
const decisions = useDecisionsStore()
const route = useRoute()
const settingsUi = useSettingsUiStore()
const webCaps = useWebCapsStore()
// 受限登录里不给通知中心。
const notifyShown = computed(() => webCaps.notificationCenter !== false && !auth.webEntry)
const { online, running, vendorFilter, vendorOptions } = storeToRefs(fleet)
const { connected, stale, reconnecting } = storeToRefs(conn)
const { user } = storeToRefs(auth)
const topbarBadge = surfaceComponent(SURFACE.topbarBadge)
// 头像菜单（身份 / 个人主页 / 会员中心 / 运营 / 联系我们 / 退出）抽成 UserMenu.vue，创作台顶栏共用同一个（CZ0 v6）。
// 通知中心：未读角标（DB 权威，web 启动即拉 unread-count 纠 stale；WS 重连再纠见 api/ws.ts）。
const { unreadTotal, badgeText, dotKind } = storeToRefs(notify)
// 「等你决定」的数：智能体问你的事 + 停下来等你的派出会话；0 时不显示入口。
const waitingCount = useWaitingCount()
// 想请你看的页面并进「等你决定」入口，只显示一个总数（同一件事只数一处）。
const inboxCount = useInboxCount()
// 新事到达：入口自己提示一次——数字跳一下、整块短暂亮一下，不另弹提示层。
// 同一批里来了几件也只播一次；播放中又来一批，从头再播。
const arriving = ref(false)
let arriveTimer: ReturnType<typeof setTimeout> | undefined
const waitingPill = ref<HTMLElement | null>(null)
watch(inboxArrivalSeq, () => {
  arriving.value = false
  clearTimeout(arriveTimer)
  const viewIds = [...inboxArrivalViewIds.value]
  void nextTick(() => {
    arriving.value = true
    arriveTimer = setTimeout(() => (arriving.value = false), 2400)
    // 提示真的播出来了（入口在画面上、页面在前台）才回报「页面请求已出现在屏幕上」；
    // 页面在后台或入口不在画面上，都不算。
    void nextTick(() => {
      const el = waitingPill.value
      if (el && el.getClientRects().length > 0) for (const id of viewIds) decisions.reportShown(id)
    })
  })
})
onBeforeUnmount(() => clearTimeout(arriveTimer))
const waitingTitle = computed(() => (inboxCount.value === 1 ? t('inbox.countLabel.one') : t('inbox.countLabel', { n: inboxCount.value })))
const routeDialogs = useRouteDialogsStore()
// 等你授权的单条请求（跨机待授权、接入请求）进了「等你决定」，由那个入口数（同一件事只数一处），「安全」不再另挂红点。
// 行动入口：有行动停在「等你拍板」上就亮红点——
// 有东西在等这个人，而他可能正在别的页面上。
const { waiting: actionWaiting, badgeText: actionBadge } = storeToRefs(actionAttention)

// ── 导航（工作台改版）──
// 邮件 / 项目 / 发布三格本版不开放入口（对应模块尚未提供可用页面），模块上线时再按频率补回。
// 顺序按使用频率从高到低（先按日常使用估计，上线前用真实使用统计校准）。放不下时从最右（频率最低）
// 开始依次收进「更多」，导航不出现横向滚动；选中块在格子间弹性滑动。
type NavItem = TopNavItem
// 插件可以在同一份导航上过滤、改名、追加（团队版：按版本收页、按角色多一格「团队」；公网版：按需补上「发布」「密钥」）；没有插件改写时原样。
const topNav = topNavHook()
const showTop = (name: string) => topbarEntryVisible(name)
const cloudNavItems = computed<NavItem[]>(() => [
  {
    to: '/actions', label: t('topbar.tab.actions'), match: ['/actions'], testid: 'nav-actions',
    badge: actionWaiting.value > 0 ? { text: actionBadge.value, testid: 'actions-badge' } : undefined,
  },
  // 「机器人」紧跟「会话」：到点或有事时自己跑的那些，与会话是一组（一个是你在跑的，一个是替你跑的）。
  { to: '/automations', label: t('automations.nav'), match: ['/automations'], testid: 'nav-automations' },
  { to: '/mail', label: t('topbar.tab.mail'), match: ['/mail'], testid: 'nav-mail' },
  { to: '/projects', label: t('topbar.tab.projects'), match: ['/projects'], testid: 'nav-projects' },
  { to: '/knowledge', label: t('topbar.tab.knowledge'), match: ['/knowledge', '/memory'], testid: 'nav-knowledge' },
  // 「存储」排在「知识」与「设备」之间：用量与配额、文件浏览、回收站和清理建议。
  { to: '/storage', label: t('topbar.tab.storage'), match: ['/storage'], testid: 'nav-storage' },
  { to: '/devices', label: t('devices.title'), match: ['/devices'], testid: 'nav-devices', tour: 'nav-fleet' },
  { to: '/trust', label: t('topbar.tab.security'), match: ['/trust', '/authz', '/audit'], testid: 'nav-authz', tour: 'nav-authz' }, // retired-path-ok: 旧地址窄屏整页仍归「安全」标签高亮（legacyRedirects.ts）
])
// 应用（带界面的插件，含自带的「运维」）排在核心各页之后、一道细分隔线隔开，按账号偏好显示与排序；放不下时从最后一个应用起收进「更多」。
const appsStore = useAppsStore()
const appItems = computed<NavItem[]>(() => appsStore.navApps.map((a) => ({ to: `/apps/${a.name}`, label: a.title, match: [`/apps/${a.name}`], testid: `nav-app-${a.name}` })))
const firstAppTo = computed(() => appItems.value[0]?.to ?? '')
const navAdjustOpen = ref(false)
// 只列这个版本里确实有的页面：地址落在兜底路由上（没有插件登记这一页，例如个人版的邮件 / 项目 / 存储）就不出这一格。
const router = useRouter()
const pageRegistered = (to: string) => router.resolve(to).matched.some((r) => r.path !== '/:pathMatch(.*)*')
// 「自动化」入口：relay 声明了能力位 bots.v1（网页特性里的 bots）才有。
const baseNavItems = computed(() => cloudNavItems.value.filter((it) => pageRegistered(it.to) && (it.to !== '/automations' || webCaps.bots)))
const navItems = computed<NavItem[]>(() => [...(topNav ? topNav.items(baseNavItems.value) : baseNavItems.value), ...appItems.value])
const pathOn = (prefixes: string[]) => prefixes.some((p) => route.path === p || route.path.startsWith(p + '/'))
const isNavOn = (it: NavItem) => pathOn(it.match)
// 厂商筛选只管设备（机器）页，别的页放着它是误导。
const showVendorFilter = computed(() => pathOn(['/devices']) && showTop('vendorFilter'))

const navEl = ref<HTMLElement | null>(null)
const navInd = ref<Record<string, string>>({ opacity: '0' })
const hiddenNav = ref<string[]>([])
const moreOpen = ref(false)
// 四个菜单（更多 / 厂商 / 语言 / 头像）都是 AnchoredPopover，锚点是各自的触发按钮。
const moreBtn = ref<HTMLElement | null>(null)
const vendorBtn = ref<HTMLElement | null>(null)
const langBtn = ref<HTMLElement | null>(null)
const hiddenItems = computed(() => navItems.value.filter((it) => hiddenNav.value.includes(it.to)))
const moreOn = computed(() => hiddenItems.value.some(isNavOn))
const MORE_RESERVE = 76
const ADJUST_RESERVE = 40

function placeNavInd() {
  const on = navEl.value?.querySelector<HTMLElement>(':scope > a.on:not(.nav-hidden)')
  navInd.value = on
    ? { opacity: '1', width: `${on.offsetWidth}px`, height: `${on.offsetHeight}px`, transform: `translate(${on.offsetLeft}px, ${on.offsetTop}px)` }
    : { opacity: '0' }
}
// 先全部露出来量宽，再从最右起收：整个过程在同一个微任务里完成，不会闪。
async function fitNav() {
  const nav = navEl.value
  if (!nav) return
  hiddenNav.value = []
  await nextTick()
  const links = [...nav.querySelectorAll<HTMLElement>(':scope > a')]
  const widths = links.map((a) => a.offsetWidth + 2)
  const total = widths.reduce((x, y) => x + y, 0)
  // 未量到宽度（如 jsdom 首帧）：保持当前全部显示。
  if (nav.clientWidth <= 0) { placeNavInd(); return }
  // 宽屏无溢出时应用区末会渲染独立的「调整顶栏」按钮；只有这个按钮实际会渲染才预留它的宽度。
  const reserve = appsStore.apps.length ? ADJUST_RESERVE : 0
  if (total > nav.clientWidth - reserve) {
    const avail = nav.clientWidth - MORE_RESERVE
    let used = 0
    const hidden: string[] = []
    links.forEach((a, i) => {
      used += widths[i]
      if (used > avail) hidden.push(a.getAttribute('href') ?? '')
    })
    hiddenNav.value = hidden
    await nextTick()
  }
  placeNavInd()
}
let navResize: ResizeObserver | null = null
onMounted(() => {
  void nextTick(fitNav)
  if (typeof ResizeObserver !== 'undefined' && navEl.value) {
    navResize = new ResizeObserver(() => void fitNav())
    navResize.observe(navEl.value)
  }
})
onBeforeUnmount(() => navResize?.disconnect())
// 角标数字、语言会改格子宽度；换页要把选中块挪到新格子，并收起「更多」。
watch([actionWaiting, locale, () => topNav?.key(), () => appItems.value.map((a) => `${a.to}:${a.label}`).join('|'), () => appsStore.apps.length], () => void fitNav())
watch(() => route.path, () => {
  moreOpen.value = false
  void nextTick(placeNavInd)
})

onMounted(() => {
  if (user.value) {
    topNav?.mounted?.()
    notify.refreshUnread()
    void actionAttention.refresh()
    void decisions.load()
    // 通知中心等入口按这个部署提供什么来显示：先问一次能力位（没问到就按「有」，入口不闪退）。
    void webCaps.load()
    void appsStore.load()
  }
})

// App 可能在 Web 标签页挂起期间把通知标为已读。在线 WS 会即时推权威 unread-count；
// 标签页恢复可见时再主动回源一次，覆盖浏览器冻结/连接换代造成的漏帧，避免红点残留。
// 🔴 行动红点也走这条路。
//
// 此前它只在 onMounted 回源一次：通知红点有 visibilitychange 兜底，行动红点没有。
// 于是页面开一天，行动红点就停在最后一次乐观累加的数上——在别的标签页答复了、在领队那台
// 机器上直接答了、或者干脆暂停了整场行动，一次都不回源。
function reconcileUnreadOnVisible() {
  if (document.visibilityState !== 'visible' || !user.value) return
  void notify.refreshUnread()
  void actionAttention.refresh()
  void decisions.load()
  void appsStore.load(true)
}
onMounted(() => document.addEventListener('visibilitychange', reconcileUnreadOnVisible))
onBeforeUnmount(() => document.removeEventListener('visibilitychange', reconcileUnreadOnVisible))

// 应用装好或卸载后，顶栏当场跟上，不用刷新页面。
let stopAppsChanged: (() => void) | undefined
onMounted(() => {
  stopAppsChanged = onAppsChanged(() => { if (user.value) void appsStore.load(true) })
})
onBeforeUnmount(() => stopAppsChanged?.())


// 连接面指示（WS-F ①）：断连超阈 → 「连接已断 · 陈旧」；短暂抖动 → 「重连中」。
// 在线时不显任何提示（沿用原状态栏在线/在跑读出）。
const connIndicator = computed<{ kind: 'lost' | 'reconnecting'; text: string } | null>(() => {
  if (stale.value) return { kind: 'lost', text: t('topbar.conn.lost') }
  if (reconnecting.value) return { kind: 'reconnecting', text: t('topbar.conn.reconnecting') }
  return null
})

// 推进 conn 的 stale 时钟：断连期间每秒 tick 一次，让「重连中→陈旧」按真实墙钟翻转。
let clockTimer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  clockTimer = setInterval(() => conn.tick(), 1000)
})
onBeforeUnmount(() => {
  if (clockTimer) clearInterval(clockTimer)
})

// ── 厂商筛选下拉 ──（pill 当前值 = 选中 vendor 名 / 全部）
const vendorOpen = ref(false)
const vendorLabel = computed(() => vendorFilter.value ?? t('topbar.vendor.all'))
function pickVendor(v: string | null) {
  fleet.vendorFilter = v
  vendorOpen.value = false
}

// ── 语言下拉 ──
const langOpen = ref(false)
function pickLang(l: Locale) {
  setLocale(l)
  langOpen.value = false
}

// 统一设置弹框：齿轮从直开「终端外观」改为开设置弹框——终端外观降为其中一个 tab。
// 开合态在 store（入口有五处：本齿轮 / 通知抽屉齿轮 / 老路由深链），不各自持 ref。
function openSettings(e?: Event) {
  // 把点击事件交给 store：弹框从这颗齿轮的位置长出来，关闭后焦点回到它。
  settingsUi.openAt(undefined, e)
}
const TopbarActivity = surfaceComponent(SURFACE.topbarActivity)
const TrafficPanelSlot = surfaceComponent(SURFACE.trafficPanel)
// 「创作 | 开发」切换由版本给。
const ModeSwitch = surfaceComponent(SURFACE.modeSwitch)

// 联系我们 / 商务合作：顶栏常驻入口弹 ContactDialog。
const contactOpen = ref(false)
function openContact() {
  contactOpen.value = true
}

// 点任一 pill 时关掉另一个菜单（避免多个同时开）。
function toggleVendor() {
  vendorOpen.value = !vendorOpen.value
  moreOpen.value = false
  langOpen.value = false
}
function toggleLang() {
  langOpen.value = !langOpen.value
  moreOpen.value = false
  vendorOpen.value = false
}
function toggleMore() {
  moreOpen.value = !moreOpen.value
  vendorOpen.value = false
  langOpen.value = false
}

// 控制台版本号已迁入设置弹框「关于」tab——头像菜单不再承载它。
</script>

<template>
  <div class="topbar">
    <router-link class="brand" to="/"
      ><BrandMark :size="22" /><span class="brand-name">{{ t('brand.name') }}</span><span v-if="locale === 'zh'" class="en wb-narrow-hide">KITE</span></router-link
    >
    <!-- 「创作 | 开发」切换（CZ0 v4）：与创作台顶栏同一个组件、同一个位置；切过去即改默认模式。 -->
    <component :is="ModeSwitch" v-if="ModeSwitch && showTop('modeSwitch')" current="developer" class="tb-mode" />
    <div class="status">
      <span><span class="dot" :class="{ off: !connected }"></span>{{ t('topbar.online', { n: online }) }}</span>
      <span class="sep">·</span><span>{{ t('topbar.running', { n: running }) }}</span>
      <!-- 连接面指示：断连诚实可见（红线 G1），不伪造在线。 -->
      <span
        v-if="connIndicator"
        class="conn-indicator"
        :class="connIndicator.kind"
        :data-conn="connIndicator.kind"
        role="status"
        ><span class="conn-dot"></span>{{ connIndicator.text }}</span
      >
    </div>
    <nav ref="navEl" class="nav-tabs">
      <span class="nav-ind" :style="navInd" aria-hidden="true"></span>
      <!-- data-tour 锚点：driver.js tour 高亮这些永驻 tab，跨路由不丢高亮。
           行动 / 调试 / 安全有事等你时挂红点计数——有东西在等这个人，而他可能正在别的页面上。 -->
      <router-link
        v-for="it in navItems"
        :key="it.to"
        :to="it.to"
        :class="{ on: isNavOn(it), 'nav-authz': !!it.badge, 'nav-hidden': hiddenNav.includes(it.to), 'nav-app-first': it.to === firstAppTo }"
        :data-tour="it.tour"
        :data-testid="it.testid"
      >
        {{ it.label }}
        <span v-if="it.badge" class="nav-badge" :data-testid="it.badge.testid">{{ it.badge.text }}</span>
      </router-link>
      <button
        v-if="appsStore.apps.length && !hiddenNav.length"
        type="button"
        class="nav-apps-adjust"
        :title="t('apps.nav.adjust')"
        :aria-label="t('apps.nav.adjust')"
        data-testid="nav-apps-adjust"
        @click="navAdjustOpen = true"
      >
        <span class="wb-ico" style="--src: url(/icons/wb/edit.svg)" aria-hidden="true"></span>
      </button>
      <div v-show="hiddenNav.length" class="nav-more" :class="{ on: moreOn }">
        <button ref="moreBtn" type="button" class="nav-more-btn" aria-haspopup="menu" :aria-expanded="moreOpen" data-testid="nav-more" @click="toggleMore">
          {{ t('topbar.tab.more') }}<span class="ca">▾</span>
        </button>
        <AnchoredPopover :open="moreOpen" :anchor="moreBtn" placement="bottom-start" :gap="4" role="menu" @close="moreOpen = false">
          <div class="nav-more-menu">
            <router-link v-for="it in hiddenItems" :key="it.to" :to="it.to" :class="{ on: isNavOn(it) }" role="menuitem" :data-testid="`more-${it.testid}`">
              {{ it.label }}
              <span v-if="it.badge" class="nav-badge">{{ it.badge.text }}</span>
            </router-link>
            <button v-if="appsStore.apps.length" type="button" class="nav-more-adjust" role="menuitem" data-testid="nav-more-adjust" @click="moreOpen = false; navAdjustOpen = true">{{ t('apps.nav.adjust') }}</button>
          </div>
        </AnchoredPopover>
      </div>
    </nav>
    <AppNavDialog v-if="navAdjustOpen" @close="navAdjustOpen = false" />
    <div class="top-right">
      <!-- 手机应用下载入口（位置由 owner 在指定为「全部厂商」左边）：
           把活派出去之后，「有人在等你回复」那一刻往往发生在用户离开电脑之后——
           手机端得在网页上拿得到。只出一个文字 pill，两个二维码在浮层里：顶栏是寸土之地。 -->
      <AppDownloadMenu v-if="showTop('apps')" class="wb-narrow-hide" />

      <!-- 厂商筛选：真控件，写 fleet.vendorFilter -->
      <div v-if="showVendorFilter" class="pill-wrap">
        <button ref="vendorBtn" type="button" class="pill" :class="{ active: vendorFilter }" @click="toggleVendor">
          {{ vendorLabel }}<span class="ca">▾</span>
        </button>
        <AnchoredPopover :open="vendorOpen" :anchor="vendorBtn" placement="bottom-end" :gap="4" role="menu" @close="vendorOpen = false">
          <div class="menu">
            <button
              type="button"
              class="menu-item"
              :class="{ on: vendorFilter === null }"
              @click="pickVendor(null)"
            >
              {{ t('topbar.vendor.all') }}
            </button>
            <button
              v-for="v in vendorOptions"
              :key="v"
              type="button"
              class="menu-item"
              :class="{ on: vendorFilter === v }"
              @click="pickVendor(v)"
            >
              {{ v }}
            </button>
          </div>
        </AnchoredPopover>
      </div>

      <component :is="TopbarActivity" v-if="TopbarActivity" />

      <!-- 等你决定：铃铛旁一个带数字的入口，有事才出现。
           弹框规范：点它在当前页打开「等你决定」弹框，不再整页跳走。 -->
      <button
        v-if="inboxCount > 0"
        ref="waitingPill"
        type="button"
        class="pill waiting-pill"
        :class="[`lang-${locale}`, { on: routeDialogs.active === 'waiting', calm: !waitingCount, arrive: arriving }]"
        data-testid="topbar-waiting"
        aria-haspopup="dialog"
        :title="waitingTitle"
        :aria-label="waitingTitle"
        @click="routeDialogs.open('waiting')"
      >
        <span class="waiting-ic" aria-hidden="true"></span>
        <span class="waiting-label">{{ waitingCount ? t('decision.queue.title') : t('inbox.views.title') }}</span>
        <span :key="inboxCount" class="waiting-num" data-testid="topbar-waiting-count">{{ inboxCount > 99 ? '99+' : inboxCount }}</span>
      </button>

      <!-- 通知中心铃铛：单色 SVG，未读角标（红点=安全/账单失败，否则中性点；零未读不渲）。 -->
      <button
        v-if="notifyShown"
        type="button"
        class="pill icon-pill bell-pill"
        :title="t('notify.title')"
        :aria-label="t('notify.title')"
        data-testid="notify-bell"
        @click="notify.openCenter()"
      >
        <BellIcon :size="17" />
        <span
          v-if="unreadTotal > 0"
          class="bell-badge"
          :class="dotKind"
          :data-urgent="dotKind === 'urgent' ? '1' : '0'"
          >{{ badgeText }}</span
        >
      </button>

      <!-- 会员中心入口 + 会员标识（[真机反馈 #1/#2]）：皇冠 SVG + 「Pro / 试用 N天 / 待续费 / 已过期」文字，
           一眼看到会员态与到期；点开会员中心弹窗。颜色按紧迫度。 -->
      <component :is="topbarBadge" v-if="topbarBadge" />

      <!-- 设置：齿轮此前直开「终端外观」——最像设置的入口被一个具体功能占用。
           现开统一设置弹框（外观 / 通知 / 安全 / 隐私 / 关于），齿轮名副其实。 -->
      <button
        type="button"
        class="pill icon-pill settings-pill"
        :title="t('settings.title')"
        :aria-label="t('settings.title')"
        data-testid="settings-topbar-entry"
        @click="openSettings"
      >
        <GearIcon :size="17" />
      </button>

      <!-- 联系我们常驻入口：顶栏一直可见，不藏头像下拉；点弹 ContactDialog（邮箱可复制）。 -->
      <button
        v-if="showTop('contact')"
        type="button"
        class="pill icon-pill"
        :title="t('contact.entry')"
        :aria-label="t('contact.entry')"
        data-testid="contact-topbar-entry"
        @click="openContact"
      >
        <MailIcon :size="17" />
      </button>

      <!-- 首登引导帮助中心 / 重看入口：「?」→ 重看上手引导 + 演示视频。 -->
      <OnboardingHelp />

      <!-- 语言切换：真控件，切 locale -->
      <div class="pill-wrap">
        <button ref="langBtn" type="button" class="pill" @click="toggleLang">
          {{ currentLocaleLabel }}<span class="ca">▾</span>
        </button>
        <AnchoredPopover :open="langOpen" :anchor="langBtn" placement="bottom-end" :gap="4" role="menu" @close="langOpen = false">
          <div class="menu">
            <button
              v-for="o in localeOptions"
              :key="o.value"
              type="button"
              class="menu-item"
              :class="{ on: locale === o.value }"
              @click="pickLang(o.value)"
            >
              {{ o.nativeLabel }}
            </button>
          </div>
        </AnchoredPopover>
      </div>

      <!-- 头像菜单：与创作台顶栏共用 UserMenu（CZ0 v6） -->
      <UserMenu />
    </div>
    <ContactDialog v-if="contactOpen" @close="contactOpen = false" />
    <component :is="TrafficPanelSlot" v-if="TrafficPanelSlot" />
    <NotificationCenter v-if="notifyShown" />
  </div>
</template>

<style scoped>
/* 导航不横向滚动：放不下的从最右起收进「更多」（见 fitNav）。 */
.status { flex: none; white-space: nowrap; }
.nav-tabs { position: relative; align-items: center; flex: 1 1 auto; min-width: 0; }
.nav-tabs a { position: relative; z-index: 1; flex: none; white-space: nowrap; transition: color 0.2s; }
.nav-tabs a.on { background: transparent; }
.nav-tabs a.nav-hidden { display: none; }
/* 选中块：只有一个，在格子间弹性滑动 */
.nav-ind {
  position: absolute;
  left: 0;
  top: 0;
  z-index: 0;
  border-radius: 7px;
  background: var(--azure-wash);
  box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--azure-soft) 50%, transparent);
  pointer-events: none;
  transition: transform 0.52s cubic-bezier(0.34, 1.62, 0.5, 1), width 0.4s cubic-bezier(0.34, 1.4, 0.6, 1), opacity 0.2s;
}
.nav-more { position: relative; flex: none; }
/* 核心各页与应用之间一道细分隔线（挂在第一个应用的左缘，不另占格位） */
.nav-tabs a.nav-app-first { margin-left: 9px; }
.nav-tabs a.nav-app-first::before { content: ''; position: absolute; left: -6px; top: 25%; bottom: 25%; width: 1px; background: var(--line); }
/* 宽屏无溢出时应用区末的独立「调整顶栏」触发按钮（紧凑，只占 28px + 边距，与 ADJUST_RESERVE=32 对齐）。 */
.nav-apps-adjust { position: relative; z-index: 1; flex: none; display: inline-flex; align-items: center; justify-content: center; width: 26px; height: 26px; margin-left: 2px; padding: 0; border: 0; border-radius: 7px; background: none; color: var(--ink-faint); cursor: pointer; }
.nav-apps-adjust:hover { background: var(--paper-3); color: var(--ink); }
.nav-apps-adjust:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.nav-apps-adjust .wb-ico { width: 14px; height: 14px; }
.nav-more-adjust { display: block; width: 100%; margin-top: 4px; padding: 7px 10px; border: 0; border-top: 1px solid var(--line-2); border-radius: 0 0 7px 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; text-align: left; cursor: pointer; }
.nav-more-adjust:hover { background: var(--paper-3); color: var(--ink); }
.nav-more-btn {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 6px 11px;
  border: 0;
  border-radius: 7px;
  background: none;
  font: inherit;
  font-size: 13px;
  color: var(--ink-2);
  cursor: pointer;
}
.nav-more-btn:hover { background: var(--paper-3); }
.nav-more-btn .ca { color: var(--ink-faint); font-size: 10px; }
.nav-more.on .nav-more-btn { color: var(--azure); font-weight: 600; background: var(--azure-wash); }
.nav-more-menu {
  min-width: 120px;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.nav-more-menu a { display: flex; align-items: center; gap: 6px; padding: 7px 10px; border-radius: 7px; font-size: 13px; color: var(--ink-2); }
.nav-more-menu a:hover { background: var(--paper-3); }
.nav-more-menu a.on { color: var(--azure); background: var(--azure-wash); }
@media (prefers-reduced-motion: reduce) { .nav-ind { transition: none; } }

/* 连接面指示（断连 / 重连中）：醒目但不喧宾，断连态诚实可见（红线 G1）。 */
.conn-indicator {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  margin-left: 10px;
  font-size: 12px;
  padding: 2px 9px;
  border-radius: 999px;
  white-space: nowrap;
}
.conn-indicator .conn-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex: none;
  background: currentColor;
}
.conn-indicator.reconnecting {
  color: var(--gold-ink);
  background: var(--gold-wash);
}
.conn-indicator.reconnecting .conn-dot {
  animation: conn-blink 1.1s ease-in-out infinite;
}
.conn-indicator.lost {
  color: var(--vermilion);
  background: var(--verm-wash);
}
/* 桌面窄窗仍保留完整操作区，导航是自身收缩的弹性段（放不下的收进「更多」）。此前 topbar 所有分段都是
   flex:none，932px 报告视口会把整个 document 固定撑到 972px，授权页因此出现横向滚动。 */
@media (max-width: 1024px) {
  .topbar {
    gap: 8px;
    padding-inline: 10px;
  }
  .brand .en,
  .brand .brand-name,
  .status {
    display: none;
  }
  .nav-tabs {
    margin-left: 0;
  }
  .nav-tabs a,
  .nav-more-btn {
    /* 放不下的收进「更多」，这一档字与内边距各收一点，品牌名只留标记。 */
    font-size: 12px;
    padding: 6px 7px;
  }
  .top-right {
    margin-left: 0;
    gap: 2px;
  }
}
/* 离线时把在线读出的小圆点降级为灰，不再绿着假装一切正常。 */
.status .dot.off {
  background: var(--ink-faint);
}
@keyframes conn-blink {
  0%,
  100% {
    opacity: 1;
  }
  50% {
    opacity: 0.3;
  }
}
/* 授权中心 nav 入口红点计数：警朱 pill，等宽数字，与铃铛角标一套观感。 */
.nav-authz {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.nav-badge {
  min-width: 16px;
  height: 16px;
  padding: 0 5px;
  border-radius: 999px;
  font-family: var(--mono);
  font-size: 10px;
  line-height: 16px;
  font-weight: 600;
  color: var(--on-accent);
  text-align: center;
  background: var(--vermilion);
  font-variant-numeric: tabular-nums;
}
.pill-wrap {
  position: relative;
}
/* pill 现在是真按钮：去掉 cursor:default，沿用 .pill 基础样式（外部 kite.css）。
 *
 * 🔴 每条选择器都带一份 :deep 变体，**顶栏 pill 的外观只此一处**。
 *
 * 缘由：scoped 样式不会落到子组件**内部**的元素上。AppDownloadMenu 是个独立组件，
 * 它那个 class="pill" 于是去用了全局 kite.css 里的 .pill——那一份带底色和边框，
 * 适配的是别的场景。结果就是深色顶栏上贴了块浅色补丁，而它左右两边的齿轮、信封都是
 * 透明无边的（owner 验收实拍：「token 不对，位置不对，深色模式没适配」）。
 *
 * 窄视口里的 .pill-wrap 和 .menu 必须遵守相同的定位约束，避免横向溢出。
 * 同一套规则也负责菜单触发按钮的外观。
 *
 * 选的是「提到一处共享」而不是「在子组件里写全」：写全就成了第三处会漂的副本，
 * 而顶栏里的 pill 本来就该长成顶栏的样子——今后再往顶栏加元素，它自动也对。
 */
.pill,
:deep(.pill) {
  font-size: 13px;
  color: var(--ink-2);
  padding: 6px 11px;
  border-radius: 7px;
  cursor: pointer;
  background: none;
  border: none;
  font-family: inherit;
}
.pill:hover,
:deep(.pill:hover) {
  background: var(--paper-3);
}
.pill.icon-pill,
:deep(.pill.icon-pill) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  line-height: 1;
  padding: 7px 8px;
  color: var(--ink-faint);
}
.pill.icon-pill:hover,
:deep(.pill.icon-pill:hover) {
  color: var(--ink-2);
}
/* 700 上下的中等宽度（手机档不动）：按钮内边距各收一点，英文文案下右侧一排也放得进一行，不把整页撑出横向滚动条。 */
@media (min-width: 641px) and (max-width: 760px) {
  .pill,
  :deep(.pill) {
    padding-inline: 7px;
  }
  .pill.icon-pill,
  :deep(.pill.icon-pill) {
    padding-inline: 5px;
  }
}
/* 等你决定入口：金色小字 + 数字，与铃铛同排；比铃铛醒目，但只占一个 pill。 */
.waiting-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  color: var(--gold-ink);
  text-decoration: none;
  white-space: nowrap;
}
.waiting-pill.on,
.waiting-pill:hover {
  background: var(--gold-wash);
}
/* 标签收起的宽度下换成小图标 + 数字：只剩一个圆点数字看不出是什么（PENDING 138）。 */
.waiting-ic {
  display: none;
  flex: none;
  width: 15px;
  height: 15px;
  background: currentColor;
  -webkit-mask: url(/icons/wb/waiting.svg) center / contain no-repeat;
  mask: url(/icons/wb/waiting.svg) center / contain no-repeat;
}
.waiting-label {
  font-size: 12.5px;
  font-weight: 600;
  line-height: 1;
}
.waiting-num {
  min-width: 16px;
  height: 16px;
  padding: 0 4px;
  box-sizing: border-box;
  border-radius: 999px;
  font-size: 10px;
  font-weight: 700;
  line-height: 16px;
  text-align: center;
  color: var(--on-accent);
  background: var(--gold);
  font-variant-numeric: tabular-nums;
}
.waiting-pill.calm {
  color: var(--azure-ink);
}
.waiting-pill.calm.on,
.waiting-pill.calm:hover {
  background: var(--azure-wash);
}
.waiting-pill.calm .waiting-num {
  background: var(--azure);
}
/* 新事到达：整块亮一下（底色淡入淡出两次）、数字跳一下。只播一次，不循环、不常亮。 */
.waiting-pill.arrive {
  animation: wp-glow 2.4s ease-out 1;
}
.waiting-pill.calm.arrive {
  animation-name: wp-glow-calm;
}
.waiting-pill.arrive .waiting-num {
  animation: wp-bump 0.5s cubic-bezier(0.34, 1.56, 0.64, 1) 1;
}
@keyframes wp-glow {
  0%, 100% { background: transparent; box-shadow: none; }
  15%, 55% { background: var(--gold-wash); box-shadow: 0 0 0 2px color-mix(in srgb, var(--gold) 45%, transparent); }
  35% { background: transparent; box-shadow: none; }
}
@keyframes wp-glow-calm {
  0%, 100% { background: transparent; box-shadow: none; }
  15%, 55% { background: var(--azure-wash); box-shadow: 0 0 0 2px color-mix(in srgb, var(--azure) 40%, transparent); }
  35% { background: transparent; box-shadow: none; }
}
@keyframes wp-bump {
  0% { transform: scale(1); }
  40% { transform: scale(1.35); }
  100% { transform: scale(1); }
}
/* 减少动态：不跳、不闪，只静静亮 2 秒，然后恢复。 */
@media (prefers-reduced-motion: reduce) {
  .waiting-pill.arrive,
  .waiting-pill.calm.arrive,
  .waiting-pill.arrive .waiting-num {
    animation: none;
  }
  .waiting-pill.arrive {
    background: var(--gold-wash);
  }
  .waiting-pill.calm.arrive {
    background: var(--azure-wash);
  }
}
/* 顶栏寸土：英文标签长，1400 以下只留数字（悬停与读屏仍读出「N 件事等你决定」）；中文 1280 以下同理。
   视觉门在 1280 英文下实测过：带全文标签会把整页横向撑出 87px。 */
@media (max-width: 1399px) {
  .waiting-pill.lang-en .waiting-label {
    display: none;
  }
  .waiting-pill.lang-en .waiting-ic {
    display: inline-block;
  }
}
@media (max-width: 1279px) {
  .waiting-pill .waiting-label {
    display: none;
  }
  .waiting-pill .waiting-ic {
    display: inline-block;
  }
}
/* 通知铃铛未读角标：红点=安全/账单失败类未读，中性点=其余；零未读不渲。 */
.bell-pill {
  position: relative;
}
.bell-badge {
  position: absolute;
  top: 1px;
  right: 0;
  min-width: 15px;
  height: 15px;
  padding: 0 4px;
  border-radius: 999px;
  font-size: 9.5px;
  line-height: 15px;
  font-weight: 600;
  color: var(--on-accent);
  text-align: center;
  background: var(--azure);
  box-shadow: 0 0 0 1.5px var(--paper);
}
.bell-badge.urgent {
  background: var(--vermilion);
}
.pill.active {
  color: var(--azure);
}
.pill .ca {
  color: var(--ink-faint);
  font-size: 10px;
  margin-left: 3px;
}
.menu {
  min-width: 128px;
}
.menu-item {
  display: block;
  width: 100%;
  text-align: left;
  font-size: 13px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-radius: 6px;
  padding: 7px 10px;
  cursor: pointer;
  font-family: inherit;
}
.menu-item:hover {
  background: var(--paper-3);
}
.menu-item.on {
  color: var(--azure);
  font-weight: 600;
  background: var(--azure-wash);
}
.tb-mode { margin-left: 10px; }
@media (max-width: 1100px) { .tb-mode { margin-left: 6px; } }
</style>

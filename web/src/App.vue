<script setup lang="ts">
import TerminalDock from './components/TerminalDock.vue'
import { useTerminalDockStore } from './stores/terminalDock'
import { computed, defineAsyncComponent, onMounted, onUnmounted, watch } from 'vue'
import { getActivePinia } from 'pinia'
import { useRoute, useRouter } from 'vue-router'
import SettingsDialog from './components/settings/SettingsDialog.vue'
import RouteDialogHost from './components/RouteDialogHost.vue'
import OpPasswordDialog from './components/OpPasswordDialog.vue'
import WaitingOnlyPage from './components/agentloop/WaitingOnlyPage.vue'
import BrowserOnlyHint from './components/BrowserOnlyHint.vue'
import ToastHost from './components/ToastHost.vue'
import { installInboxArrival } from './composables/useInboxArrival'
import ConsentGate from './components/ConsentGate.vue'
import { useAuthStore } from './stores/auth'
import { setConvCacheAccount } from './util/convCache'
import { useNotifyStore, visibleTabs } from './stores/notify'
import { useUiModeStore } from './stores/uiMode'
import { useUiModeGate } from './composables/useUiModeGate'
import { useSettingsUiStore, isSettingsTab } from './stores/settingsUi'
import { useRouteDialogsStore, isRouteDialog, parseDialogFocus } from './stores/routeDialogs'
import { HOST_QUERY } from './router/hostQuery'
import { useAgentQuotaStore } from './stores/agentQuota'
import { useDecisionsStore } from './stores/decisions'
import { runPluginSetups, secretsHook, shellsHook, useUsageGate } from '@lumenlanai/kite-web/hooks'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import ExternalLinkDialog from './components/ExternalLinkDialog.vue'
import { config } from './api/config'
import { pluginsApi } from './api/plugins'
import { toast, toastError } from './composables/useToast'
import { t } from './i18n'
import { kite } from './api/ws'
import { useViewport } from './composables/useViewport'
import { useViewportFallback } from './composables/useViewportFallback'
import { useIdleTimeout } from './composables/useIdleTimeout'
import { shellOf } from './layouts/shellKind'
import { preloadOtherShell } from './layouts/shellPreload'
import { clearOpsPluginCache } from './apps/hostOpen'

// 两个外壳各自懒加载：创作台首屏不带控制台，控制台首屏不带创作台（scripts/check-mode-boundary.mjs 把关）。
// 进了一边之后，浏览器空闲时先把另一边的代码取下来（不挂载），切过去那一刻不用现取（layouts/shellPreload.ts）。
// 创作台与窄屏的手机应用下载页由版本给（公网版有，团队版没有）。
const { creator: loadCreatorShell, zhaoye: ZhaoyeDownloadView } = shellsHook()
const loadConsoleShell = () => import('./layouts/ConsoleShell.vue')
const CreatorShell = loadCreatorShell && defineAsyncComponent(loadCreatorShell)
const ConsoleShell = defineAsyncComponent(loadConsoleShell)

// 桌面（>680）承载云鸢 web 控制台；窄屏（≤680）统一分流到手机应用下载页。
// narrow 仍取自单一断点真相源 useViewport（模块级单例 ref + 单一 resize 监听）。
const { narrow } = useViewport()

const route = useRoute()
const router = useRouter()
const terminalDock = useTerminalDockStore()
const auth = useAuthStore()
// 开发预览（mock）：带 ?opsEligible=1|0|404 时给一个演示用户，顶栏才有头像菜单可点（生产包里整段摇树）。
// 要在各 store 挂监听之前设好，否则「换账号清空」会把启动检查的结果清掉。
if (import.meta.env.DEV && config.mock && !auth.user && new URLSearchParams(location.search).has('opsEligible')) {
  auth.user = { id: 'u_ops', nickname: 'Ops Demo', avatarUrl: '', role: '', adminLevel: '' } as unknown as NonNullable<typeof auth.user>
}
// 版本自己的东西（会员、协议同意、创作能力、生态连接、运营待办、团队资料）由插件的 setup 挂（文件末尾 runPluginSetups）；
// 版本自己的全站弹框从插槽来。
const usage = useUsageGate()
const rootDialogs = surfaceComponent(SURFACE.rootDialogs)
const afterOpPassword = surfaceComponent(SURFACE.shellAfterOpPassword)
const appNotice = surfaceComponent(SURFACE.appNotice)
const uiMode = useUiModeStore()
const agentQuota = useAgentQuotaStore()

// E5 会话超时：前台无操作超阈值自动登出 → /login?reason=idle（后台短暂切走静默续期、
// 不暴力重登，治微信频繁切后台。autoBind:false → 仅 !config.mock 时在 onMounted 手动 start，mock 原型不锁）。
const idleGuard = useIdleTimeout({
  isAuthed: () => auth.isAuthed,
  onIdle: () => {
    void doIdleLogout()
  },
  autoBind: false,
})
async function doIdleLogout() {
  try {
    await auth.logout()
  } catch {
    auth.markUnauthed() // 服务端没退成也锁上：登录页见到已登录的人会直接送走
  } finally {
    void router.push({ name: 'login', query: { reason: 'idle' } })
  }
}

// 账号的「使用方式」（极客 / 对话）：登录后读一次；登出清空。needsChoice 驱动首次登录的选择框。
// 读不到（网络 / 服务暂时不可用）不弹框、不挡界面。回到页面时再跟服务端对一次，在别处（比如让智能体替你切换）改的会跟过来。
// 开发预览（mock）没有登录用户，也照样走一遍（mock 默认账号已选过，不弹框；?mockUiMode=new 扮演新账号）。
const { active: uiModeActive, consentGateVisible } = useUiModeGate(() => route.name)
function syncUiMode(active: boolean) {
  if (active) void uiMode.load()
  else uiMode.reset()
}
function refreshUiModeOnFocus() {
  if (uiModeActive.value && document.visibilityState === 'visible') void uiMode.refresh()
}

// 视口高度 JS 兜底：仅 X5 旧内核 / 老 iOS（!supportsDvh）才写 --app-vh，治 100vh 抖动 +
// 无 dvh；本 plan 全屏面（invite / 降级卡 / 视频）经 var(--kb-vh, var(--app-vh, 100dvh)) 级联消费。常驻一次。
useViewportFallback()

// 全页禁用浏览器原生右键菜单：本应用用自定义右键菜单（机器 / 会话节点）。文本输入区
// （input / textarea / contenteditable）例外，保留浏览器原生右键以便复制 / 粘贴 / 拼写检查。
function onContextMenu(e: MouseEvent) {
  const el = e.target as HTMLElement | null
  if (el?.closest?.('input, textarea, [contenteditable=""], [contenteditable="true"]')) return
  e.preventDefault()
}

// 挂哪个外壳（登录门页 / 创作台 / 手机应用页 / 窄屏功能页 / 控制台），判断顺序见 layouts/shellKind.ts。
const shell = computed(() => shellOf(route, narrow.value))
preloadOtherShell(() => shell.value, () => narrow.value, { creator: loadCreatorShell, console: loadConsoleShell })
// 办事要用的弹框（操作密码、升级与购买、等你决定、密钥）：除登录门页外每个外壳都挂，手机上也能办完。
const hasTaskDialogs = computed(() => shell.value !== 'gate')
// 设置与协议同意：只在创作台与控制台下挂（窄屏的手机应用页、功能页、登录门页都不挂）。
const hasDialogs = computed(() => shell.value === 'creator' || shell.value === 'console')

// 启动骨架：真模式下 bootstrap 未跑完（!ready）时渲 KITE 骨架而非整页空白。
// mock 模式 main.ts 不跑 bootstrap、ready 永 false——必须排除，否则永卡骨架。
const showSkeleton = computed(() => !config.mock && !auth.ready)

// 设置深链承接：老路由 /security、/notify-settings、/privacy/rights 收编进设置弹框后
// 不删、改由 router redirect 落到 ?settings=<tab>（老书签 / 邮件外链 / 移动端既有 router.push 都不断）。
// 这里承接：开弹框 + 定位 tab，随后抹掉 query——它是一次性意图，留在 URL 上会让刷新/后退重复弹框。
const settingsUi = useSettingsUiStore()
let settingsIntent = 0
// 自己清理 settings 参数触发的 watcher 不应取消正在打开弹框的这次意图；用户离开页面/改参数仍会推进。
let settingsCleanStep = 0
let settingsCleanPath = ''
watch(
  () => route.query[HOST_QUERY.settings],
  async (v) => {
    if (!isSettingsTab(v)) {
      if (settingsCleanStep === settingsIntent && route.path === settingsCleanPath) {
        settingsCleanStep = 0
        return
      }
      settingsIntent++
      return
    }
    const mine = ++settingsIntent
    settingsUi.beginSettingsIntent()
    const path = route.path
    const hash = route.hash
    const stillHere = () => mine === settingsIntent && route.path === path && route.query[HOST_QUERY.settings] === v
    try {
      const q = { ...route.query }
      delete q[HOST_QUERY.settings]
      // compat: T-40 旧深链 ?settings=plugins&plugin=<id>：先单条确认是不是应用，是就换到应用页签（保留 item 定位）。
      // 带 add= 的是安装流程（plugin 是目录名不是编号），直接交给插件页，别误打成 404 单条查询。
      if (v === 'plugins' && typeof q.plugin === 'string' && q.plugin && !q.add) {
        try {
          const item = await pluginsApi.get(q.plugin)
          if (!stillHere()) return
          if (item.app) {
            delete q.plugin
            await router.replace({ path, query: { ...q, settings: 'apps', item: item.installId }, hash }).catch(() => {})
            return
          }
        } catch {
          if (!stillHere()) return
        }
      }
      if (!stillHere()) return
      // 窄屏的「智能体接入」走整页（钥匙列表与命令块在窄弹框里放不下）：带着其余参数跳过去。
      if (v === 'agents' && narrow.value) {
        router.replace({ path: '/settings/agents', query: q }).catch(() => {})
        return
      }
      // 带上 hash：只给 {path,query} 会把 /fleet?settings=x#anchor 的 #anchor 抹掉。
      // 先抹掉一次性 query 再开弹框：面板里的深链读取不会与这次 replace 抢同一份旧 query。
      settingsCleanStep = mine
      settingsCleanPath = path
      await router.replace({ path, query: q, hash }).catch(() => {})
      if (mine !== settingsIntent) return
      settingsUi.openAt(v)
    } finally {
      settingsUi.endSettingsIntent()
    }
  },
  { immediate: true },
)

// 窄屏在设置弹框里切到「智能体接入」（或宽屏开着时窗口收窄）：关掉弹框，改走整页。
watch(
  () => [settingsUi.open, settingsUi.activeTab, narrow.value] as const,
  ([open, tab, isNarrow]) => {
    if (!open || tab !== 'agents' || !isNarrow) return
    settingsUi.close()
    router.push('/settings/agents').catch(() => {})
  },
)

// ?notification=<id> 打开通知中心并定位对应条目，随后清除该查询参数。
// 窄屏没有通知面板（控制台交给手机应用），只抹掉。
watch(
  () => route.query[HOST_QUERY.notification],
  (v) => {
    if (typeof v !== 'string' || !v) return
    if (!narrow.value) {
      void useNotifyStore().openCenter(v)
    }
    const q = { ...route.query }
    delete q[HOST_QUERY.notification]
    router.replace({ path: route.path, query: q, hash: route.hash }).catch(() => {})
  },
  { immediate: true },
)

// 弹框深链承接（弹框规范）：/waiting、/shares 这类旧地址由路由改写成「当前页 +
// ?dialog=<名>[&dialogFocus=<定位>]」，这里开弹框并抹掉这两个 query（一次性意图，同上面的 settings）。
// 窄屏不承接：控制台整体交给手机应用，弹框也不挂（与此前「这些页面在手机上交给手机应用」一致）；只有「等你决定」例外，见下。
const routeDialogs = useRouteDialogsStore()
const decisions = useDecisionsStore()
// 密钥请求的粘贴框由版本给（公网）；没有时下面的深链只抹掉参数，不打开任何东西。
const secrets = secretsHook()
// 新事到达：顶栏入口提示一次 + 标签页标题带上件数（不弹提示层）。
installInboxArrival()
watch(
  () => route.query[HOST_QUERY.dialog],
  (v) => {
    if (typeof v !== 'string' || !v) return
    if (!narrow.value) {
      if (!usage.openDialog?.(v) && isRouteDialog(v)) routeDialogs.open(v, parseDialogFocus(route.query[HOST_QUERY.dialogFocus]))
    } else if (v === 'waiting') {
      // 窄屏唯一例外：系统通知、授权页里点「等你决定」进来的，照样在这一页弹牌堆。
      routeDialogs.open('waiting', parseDialogFocus(route.query[HOST_QUERY.dialogFocus]))
    }
    const q = { ...route.query }
    delete q[HOST_QUERY.dialog]
    delete q[HOST_QUERY.dialogFocus]
    router.replace({ path: route.path, query: q, hash: route.hash }).catch(() => {})
  },
  { immediate: true },
)
// 推送里的「去粘贴」深链 /keys?request=sr_…：桌面、以及窄屏上由云鸢渲染的页面，都由那一页自己承接；窄屏上整体交给手机应用的，
// 页面不会挂上，就在这里开同一个粘贴框（SecretRequestHost），已经处理过的给一句提示。
// 没登录时不读请求，与其它控制台页一样先看到手机应用页。
watch(
  () => [route.query[HOST_QUERY.request], narrow.value, auth.isAuthed] as const,
  async ([v, isNarrow, authed]) => {
    if (!isNarrow || shell.value === 'narrow' || typeof v !== 'string' || !v.startsWith('sr_')) return
    if (!authed && !config.mock) return
    const q = { ...route.query }
    delete q[HOST_QUERY.request]
    router.replace({ path: route.path, query: q, hash: route.hash }).catch(() => {})
    try {
      if ((await secrets?.openRequestById(v)) === 'handled') toast(t('keys.handled'))
    } catch (e) {
      toastError(e instanceof Error ? e.message : t('keys.err.unknown'))
    }
  },
  { immediate: true },
)
// 视口缩到窄屏：桌面弹框随桌面壳一起卸掉，状态也清掉，免得放大回来时凭空弹出。
// 只办「等你决定」的那一屏不关：弹框就是它的全部内容。
watch(narrow, (isNarrow) => {
  if (isNarrow && shell.value !== 'waiting') routeDialogs.close()
})

// WS 连接闸：仅登录成功后连一次（mock 模式由 main.ts 启动时已连）。登出则断开。
let wsStarted = false
function syncWs(authed: boolean) {
  if (config.mock) return
  if (authed && !wsStarted) {
    kite.init(getActivePinia()!)
    wsStarted = true
  } else if (!authed && wsStarted) {
    kite.disconnect()
    wsStarted = false
  }
}

onMounted(() => {
  // 开发预览直接使用真实控制台与通知 store；生产没有这个打开入口。
  // 挂载后处理，使 useViewport 先同步尺寸，窄屏仍按既有规则交给手机应用。
  if (import.meta.env.DEV && config.mock) {
    const notify = useNotifyStore()
    watch(() => route.query[HOST_QUERY.notify], (value) => {
      if (narrow.value && shell.value !== 'console') return
      const category = visibleTabs().find(tab => tab === value)
      if (!category) return
      notify.activeTab = category
      void notify.openCenter()
      void notify.refreshUnread()
    }, { immediate: true })
  }
  window.addEventListener('contextmenu', onContextMenu)
  document.addEventListener('visibilitychange', refreshUiModeOnFocus)
  // 首屏 bootstrap 已可能命中已登录态，立即同步一次。
  syncWs(auth.isAuthed)
  syncUiMode(uiModeActive.value)
  // E5 idle 守卫：真模式才启用（mock 原型不锁）。常驻整个 App 生命周期。
  if (!config.mock) idleGuard.start()
})
onUnmounted(() => {
  window.removeEventListener('contextmenu', onContextMenu)
  document.removeEventListener('visibilitychange', refreshUiModeOnFocus)
  idleGuard.stop()
})

watch(
  () => auth.isAuthed,
  (authed) => {
    syncWs(authed)
    // 登出就清掉按账号隔离的独立运维缓存。
    if (!authed) clearOpsPluginCache()
    // 重新登录：刷新 lastActive，避免拿登出前的陈旧时间一上来就判 idle。
    if (authed && !config.mock) idleGuard.markActive()
  },
)

watch(uiModeActive, (active) => {
  syncUiMode(active)
})

// provider 额度属于当前 account actor，不能跨登出/换号留在内存里。单看 isAuthed 抓不到
// A→B 这种始终为 true 的身份切换，因此以稳定 user.id 为边界；同 actor 的资料刷新不误清。
watch(
  () => auth.user?.id ?? '',
  (actorId, previousActorId) => {
    if (actorId !== previousActorId) {
      agentQuota.reset()
      terminalDock.reset(actorId)
      clearOpsPluginCache()
    }
  },
)

// 等你决定（含授权卡）同样属于当前 actor：登出或 A→B 换号时清空牌堆、作废在途的列表 / 详情 / 答复，
// 收起「等你决定」与看全文层，并让 WS 以新身份重连——旧身份的卡和帧一律不落到新身份的界面上。
watch(
  () => auth.user?.id ?? '',
  (actorId, previousActorId) => {
    decisions.setActor(actorId)
    setConvCacheAccount(actorId) // 对话的浏览器缓存按账号隔离：退出登录 / 换号清掉上一个账号的
    if (previousActorId === undefined || actorId === previousActorId) return
    if (routeDialogs.active === 'waiting') routeDialogs.close()
    if (actorId && previousActorId && wsStarted && !config.mock) kite.reconnect()
  },
  { immediate: true },
)

// 各版本自己的启动同步（插件的 setup）：在这里挂，它们的 onMounted / watch 排在上面这些之后。
runPluginSetups({ uiModeActive })
</script>

<template>
  <TerminalDock />
  <!-- 启动骨架：bootstrap 未判定完（真模式）时渲 KITE 骨架，不让整页空白卡死 -->
  <div v-if="showSkeleton" class="boot-skel" role="status" aria-busy="true">
    <div class="boot-mark">KITE</div>
    <div class="boot-bar"><span></span></div>
  </div>
  <template v-else>
    <!-- 外壳：登录门页整页渲染（无顶栏）；创作台是独立界面（桌面与手机同一套，不套控制台顶栏）；
         窄屏的控制台整体交给手机应用，功能性页面例外、仍由云鸢自己渲染（清单在 util/mobileHandoff.ts，与守卫共用同一份）。 -->
    <router-view v-if="shell === 'gate' || shell === 'narrow'" />
    <component :is="CreatorShell" v-else-if="shell === 'creator' && CreatorShell" />
    <WaitingOnlyPage v-else-if="shell === 'waiting'" />
    <component :is="ZhaoyeDownloadView" v-else-if="shell === 'zhaoye' && ZhaoyeDownloadView" />
    <ConsoleShell v-else />
    <!-- 全局弹层，全站只挂这一份。 -->
    <template v-if="hasTaskDialogs">
      <OpPasswordDialog />
      <component :is="afterOpPassword" v-if="afterOpPassword" />
      <component :is="rootDialogs" v-if="rootDialogs" />
    </template>
    <template v-if="hasDialogs">
      <SettingsDialog v-if="settingsUi.present" />
      <ConsentGate v-if="consentGateVisible" />
    </template>
    <RouteDialogHost v-if="hasTaskDialogs" />
  </template>
  <!-- 受限能力诚实降级卡：全局单挂、跨 gate/main 常驻；挂在 App 顶层 = 无 transform 祖先，保 position:fixed 不退化飘走。 -->
  <BrowserOnlyHint />
  <!-- 全局瞬时提示（toast）：跨 gate/main 常驻单挂。 -->
  <ToastHost />
  <!-- 外部链接确认框：全站单挂，正文与终端里点的外链都经 linkGate 走这里。 -->
  <ExternalLinkDialog />
  <!-- 仅在移动应用的内嵌页面显示深链等待提示，由 App 根统一挂载。 -->
  <component :is="appNotice" v-if="appNotice" />
</template>

<style scoped>
.boot-skel {
  position: fixed;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 18px;
  background: var(--paper);
}
/* 启动标记走等宽墨灰字标，与登录/回调页 KITE 同一套观感（不另立绿主色，不抢眼）。 */
.boot-mark {
  font-family: var(--mono);
  font-size: 20px;
  font-weight: 500;
  letter-spacing: 0.2em;
  color: var(--ink-faint);
}
/* 进度条 = 一根牵线：azure-wash 底 + azure 段游走，呼应「拨向 relay」的连线意象。 */
.boot-bar {
  width: 140px;
  height: 3px;
  border-radius: 999px;
  background: var(--azure-wash);
  overflow: hidden;
}
.boot-bar span {
  display: block;
  height: 100%;
  width: 40%;
  border-radius: 999px;
  background: var(--azure);
  animation: boot-slide 1.1s ease-in-out infinite;
}
@keyframes boot-slide {
  0% {
    transform: translateX(-110%);
  }
  100% {
    transform: translateX(360%);
  }
}
</style>


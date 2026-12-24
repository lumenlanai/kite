// 首页去哪：有机器 → 行动页（会话并进行动后，会话在行动列表里）；没有机器 → 设备页（空态教你安装与连入）。
// 首页、未知地址、登录后落点、品牌标、弹框类旧地址的外部兜底、原生壳未知深链都经这里，query 原样带过去。
//
// 分流只以「机器列表真的到了」为准，不设超时兜底：冷启动时机器列表要等 App 挂载后连上才来，
// 守卫里等不到它（main.ts 先 router.isReady 再 mount）。所以没到时首页先落一个「正在打开」的占位页
// （views/HomeGate.vue），列表一到就 replace 到落点——浏览器历史里只有落点，也不会先跳错页再改。
import { getActivePinia } from 'pinia'
import type { LocationQuery, LocationQueryRaw, RouteLocationRaw } from 'vue-router'
import { config } from '../api/config'
import { isNarrowViewport } from '../composables/useViewport'
import { useAppsStore } from '../stores/apps'
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import { useFocusStore } from '../stores/focus'
import { useUiModeStore } from '../stores/uiMode'

/** 现在就能定的落点；机器列表还没到返回 null（由占位页等到了再分流）。 */
export function homeLocation(query: LocationQuery | LocationQueryRaw): RouteLocationRaw | null {
  const q = query as LocationQueryRaw
  // 默认模式是创作：首页就是创作台（桌面与手机都是，不看有没有机器）。
  // 默认模式在账号偏好里：已登录时要等它读回来（读到或读不到都算）才能定，免得先按控制台落点、再被改写。
  if (getActivePinia()) {
    const prefs = useUiModeStore()
    if ((useAuthStore().isAuthed || (import.meta.env.DEV && config.mock)) && !prefs.settled) return null
    // 用户在顶栏偏好里指了一个应用当首页：应用列表到了才能判断它还在不在、有没有停用（不在就落默认，读时忽略）。
    if (prefs.appNav?.home && !isNarrowViewport()) {
      const apps = useAppsStore()
      if (!apps.loaded) { void apps.load(); return null }
      if (apps.homeApp) return { path: apps.homeApp.path, query: q }
    }
    if (useFocusStore().effective === 'creator') return { path: '/create', query: q }
  }
  // 窄屏的控制台整体交给手机应用：不等机器列表，直接去行动页（由 App.vue 换成手机应用入口页，与此前一致）。
  if (isNarrowViewport() || !getActivePinia()) return { path: '/actions', query: q }
  const fleet = useFleetStore()
  const auth = useAuthStore()
  if (!fleet.synced && (config.mock || auth.isAuthed)) return null
  return { path: fleet.activeMachines.length ? '/actions' : '/devices', query: q }
}

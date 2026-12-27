import type { App } from 'vue'
import { config } from '../api/config'
import { syncHtmlLang } from '../i18n'
import { connectShellBridge, initShellBridge } from '../shell/bridgeAdapter'
import { useAuthStore } from '../stores/auth'
import { useConnStore } from '../stores/conn'
import { useFleetStore } from '../stores/fleet'
import { setUnauthorizedHandler, type AuthProvider } from './auth'
import type { KitePlugin } from './plugin'
import { returnAddress } from '../util/mobileHandoff'
import { bootKiteApp, createKiteApp, kiteRouterOf } from './createKiteApp'

/** 一个版本的入口：身份提供方、插件，以及挂载前要先加载的版本资源。 */
interface KiteEdition {
  auth: AuthProvider
  plugins: KitePlugin[]
  prepare?: () => Promise<unknown>
}

/** 起应用：建好后先静默续登再挂载，挂上之后接桌面壳。返回的 Promise 在启动结束（成功或失败）后完成。 */
export function startKite(edition: KiteEdition): Promise<void> {
  // 在挂载应用前同步注册 WebView 桥监听。原生应用可能在 iframe 刚加载时
  // 帧入 onDeepLink，而 mount 要等 bootstrap（网络）；先装监听缓存事件，mount 后 connect 回放。
  initShellBridge()

  // 启动即把 <html lang> 同步成持久化的 locale（zh 默认）。
  syncHtmlLang()

  const app = createKiteApp({ auth: edition.auth, plugins: edition.plugins })
  return boot(app, edition).catch(() => {
    /* boot 内部已各自兜错；此 catch 防 unhandledrejection（不吞 boot 内已处理的错误语义） */
  })
}

async function boot(app: App, edition: KiteEdition) {
  const router = kiteRouterOf(app)
  await edition.prepare?.()
  if (!config.mock) installUnauthorizedRedirect(app)
  await bootKiteApp(app)
  // 相二：mount 后注入依赖 + 回放缓存深链 + appReady 握手（非壳内 no-op）。
  connectShellBridge({
    router,
    fleet: app.runWithContext(() => useFleetStore()),
    conn: app.runWithContext(() => useConnStore()),
  })
}

/**
 * 会话失效时（版本的账号实现经 notifyUnauthorized 通知）：清登录态，走 router 导航到登录页（不整页跳、不丢未存态），
 * 带上原地址与 reason（本人断开了应用 = disconnected，其余 = expired）。lib 层不直依赖 router 单例。
 */
export function installUnauthorizedRedirect(app: App): void {
  const router = kiteRouterOf(app)
  const auth = app.runWithContext(() => useAuthStore())
  setUnauthorizedHandler((reason) => {
    auth.markUnauthed()
    const cur = router.currentRoute.value
    if (cur.name === 'login' || cur.name === 'callback') return
    void router.replace({ name: 'login', query: { redirect: returnAddress(cur), reason: reason === 'disconnected' ? 'disconnected' : 'expired' } })
  })
}

import { createApp, inject, type App, type InjectionKey } from 'vue'
import { createPinia, type Pinia } from 'pinia'
import type { Router } from 'vue-router'
import KiteRoot from '../App.vue'
import { config } from '../api/config'
import { registerMessages } from '../i18n'
import { kite } from '../api/ws'
import { rail } from '../directives/rail'
import { createKiteRouter } from '../router'
import { useAuthStore } from '../stores/auth'
import { useRunOptionsStore } from '../stores/runOptions'
import { useThemeStore } from '../stores/theme'
import { installAuthProvider, type AuthProvider } from './auth'
import type { KitePlugin } from './plugin'
import { installPluginHooks, loadPluginMock } from './hooks'
import { installPluginSurfaces } from './surface'

const kiteAppKey: InjectionKey<{ pinia: Pinia; router: Router }> = Symbol('kiteApp')

function kiteAppOf(app: App) {
  const state = app.runWithContext(() => inject(kiteAppKey))
  if (!state) throw new Error('Vue app was not created by createKiteApp')
  return state
}

export function kiteRouterOf(app: App): Router {
  return kiteAppOf(app).router
}

export function createKiteApp(opts: { auth: AuthProvider; plugins: KitePlugin[] }): App {
  for (const plugin of opts.plugins) if (plugin.messages) registerMessages(plugin.messages)
  // 插槽与设置分页的改写先装好：早于路由、任何埋点调用与首屏挂载。
  installPluginSurfaces(opts.plugins)
  installPluginHooks(opts.plugins)
  const router = createKiteRouter(opts.plugins)
  const pinia = createPinia()
  const app = createApp(KiteRoot)
  // 开发态性能打点：?vuePerf=1 打开 Vue 的组件渲染计时（性能门按它数每个组件的重渲染；生产包里这一行整段摇掉）。
  if (import.meta.env.DEV && new URLSearchParams(location.search).get('vuePerf') === '1') {
    app.config.performance = true
    // TEMP-DIAG
    Error.stackTraceLimit = 80
    const trig: unknown[] = ((window as unknown as { __perfTrig: unknown[] }).__perfTrig = [])
    app.mixin({ renderTriggered(this: { $options: { __name?: string } }, e: { type: string; key: unknown; target: unknown }) { const n = this.$options.__name; if (n === 'ChatPane' || n === 'ChatView') trig.push([Math.round(performance.now()), n, e.type, String(e.key), Object.prototype.toString.call(e.target), (e.target as { id?: string })?.id ?? '', (new Error().stack ?? '').split('\n').filter((l) => l.includes('/src/')).slice(0, 6).map((l) => l.replace(/\(?https?:\/\/[^/]+/, '(').replace(/\?t=\d+/g, '').trim()).join(' | ')]) } })
  }
  app.directive('rail', rail)
  app.use(pinia)
  app.provide(kiteAppKey, { pinia, router })
  // 页面与接口层取令牌、读账号地址经 ./auth 的模块函数，和登录状态用的是同一个提供方。
  installAuthProvider(opts.auth)
  useAuthStore(pinia).useProvider(opts.auth)

  // 主题：首帧的 data-theme 已由 index.html 内联脚本落好（防白闪），这里**建立 store**
  // 是为了后续的活态——「跟随系统」要实时响应 OS 主题切换（判据 2），监听得有人挂着。
  // 顶层建（而非等设置弹框首次打开）：用户可能从不开设置，但 OS 切暗色时页面照样得跟上。
  // mount 之前建也无妨：store 只碰 <html> 的属性与 localStorage，不依赖任何组件。
  useThemeStore(pinia)
  // Subscribe before the first fleet snapshot so opening any picker can reuse its response.
  useRunOptionsStore(pinia)
  // 注意：router 的安装（app.use(router)）挪进 bootKiteApp()、放到 bootstrap 之后——见下方的修复注释。
  // 不要在这里 app.use(router)：install 会**立即发起首屏导航**并跑登录守卫，那时 bootstrap 还没判完。
  return app
}

export async function bootKiteApp(app: App): Promise<void> {
  const { pinia, router } = kiteAppOf(app)
  if (config.mock) {
    // 版本自带的演示数据先取回来（只在开发预览里有，生产包里没有这段），后面喂设备、会话与对话时同步读。
    if (import.meta.env.DEV) await loadPluginMock()
    // mock 模式跳过登录门：直接连（注入原型同款数据），保原型可离线跑。
    app.use(router)
    kite.init(pinia)
    app.mount('#app')
    return
  }

  // 真模式：先静默续登（凭 account 会话 cookie），再挂载。
  // 登录成功后才连 WS——由 App.vue watch isAuthed 触发（含本次 bootstrap 命中已登录的情形）。
  const auth = useAuthStore(pinia)
  try {
    await auth.bootstrap()
  } catch {
    // bootstrap 内部已吞错并置 ready；这里仅兜底，未登录交登录门。
  }
  // 修复「未登录不跳登录」：router.install 一旦执行就立即发起首屏导航 + 跑 beforeEach 守卫。
  // 若像以前那样在 bootstrap 之前 use(router)，守卫会在 ready=false 时被逃生闸放行到 /fleet，
  // 且此后不再重导航 → 未登录永远停在 /fleet、不跳 /login。改为 **bootstrap 完成后再 use(router)**，
  // 让首屏守卫拿到确定的 ready/isAuthed 态做正确重定向；再 await router.isReady() 等导航落定后才 mount，
  // 避免先闪 /fleet 再跳 /login。
  app.use(router)
  await router.isReady()
  app.mount('#app')
}

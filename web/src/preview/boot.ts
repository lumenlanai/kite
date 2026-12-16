// 预览页的启动：只装一个组件需要的公共件（vue、pinia、样式、文案），不经过 App.vue、路由和 ConsoleShell。
// 页内所有 /api、/ws 请求都在这里拦下，不会打到 relay 代理。只在开发服务器里用，生产构建不含这个目录。
import { createApp, type App, type VNode } from 'vue'
import { createPinia } from 'pinia'
import { config } from '../api/config'
import { locale } from '../i18n'
import '../styles/kite.css'
import '../styles/workbench.css'
import '../styles/sessionPolish.css'
import '../styles/statusMotion.css'
import '../styles/statusRing.css'
import '../styles/convFrame.css'

/** 同源的 /api、/ws 一律回 503 并留一条警告；别的地址（图标、字体）照常取。 */
function guardNetwork(): void {
  const originalFetch = window.fetch.bind(window)
  const blocked = (path: string) => path.startsWith('/api/') || path.startsWith('/ws')
  window.fetch = (input, init) => {
    const url = new URL(typeof input === 'string' ? input : input instanceof URL ? input.href : input.url, location.href)
    if (url.origin === location.origin && blocked(url.pathname)) {
      console.warn('[preview] unmocked', url.pathname)
      return Promise.resolve(new Response('{}', { status: 503 }))
    }
    return originalFetch(input, init)
  }
  const OriginalWebSocket = window.WebSocket
  window.WebSocket = class extends OriginalWebSocket {
    constructor(url: string | URL, protocols?: string | string[]) {
      const target = new URL(String(url), location.href)
      if (target.host === location.host && blocked(target.pathname)) {
        console.warn('[preview] unmocked', target.pathname)
        throw new DOMException('blocked by preview', 'SecurityError')
      }
      super(url, protocols)
    }
  }
}

/** 建好应用、装上 pinia、按 ?lang= 与 ?theme= 设语言与主题；还没挂载，调用方先跑场景的 seed 再挂。 */
export async function bootPreview(render: () => VNode): Promise<App> {
  if (!import.meta.env.DEV) throw new Error('preview is development only')
  window.__KITE_RUNTIME__ = { accountBaseUrl: location.origin }
  config.mock = true
  guardNetwork()
  const query = new URLSearchParams(location.search)
  const lang = query.get('lang')
  if (lang === 'zh' || lang === 'en') locale.value = lang
  const theme = query.get('theme')
  if (theme) document.documentElement.dataset.theme = theme
  const app = createApp({ render })
  app.use(createPinia())
  return app
}

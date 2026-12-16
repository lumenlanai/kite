// 预览页入口：/preview.html?scene=<场景>[&case=<状态>]，只挂一个组件的几种状态。
// 场景写在 scenes/ 下，一份一个文件，按需加载；没有 scene 或认不出就列出全部场景。
// 启动只装一个组件需要的公共件（vue、pinia、样式、文案），不经过 App.vue、路由和 ConsoleShell；
// 页内所有 /api、/ws 请求都在这里拦下，不会打到 relay 代理。只在开发服务器里用，生产构建不含这个目录。
import { createApp, h, type App, type Component, type VNode } from 'vue'
import { createPinia } from 'pinia'
import { config } from '../api/config'
import { locale } from '../i18n'
import '../styles/kite.css'
import '../styles/workbench.css'
import '../styles/sessionPolish.css'
import '../styles/statusMotion.css'
import '../styles/statusRing.css'
import '../styles/convFrame.css'

/** 一个场景：一个组件，加上要看的几种状态（props，需要示例数据时先跑 seed）。 */
export interface Scene {
  component: Component
  cases: Record<string, { props: Record<string, unknown>; seed?: () => void | Promise<void> }>
}
type SceneModule = { default: Scene }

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
async function bootPreview(render: () => VNode): Promise<App> {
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

const scenes = import.meta.glob<SceneModule>('./scenes/*.ts')
const idOf = (path: string) => path.replace(/^\.\/scenes\//, '').replace(/\.ts$/, '')
const root = document.getElementById('app')!

function showText(text: string): void {
  const pre = document.createElement('pre')
  pre.textContent = text
  root.replaceChildren(pre)
}

async function run(): Promise<void> {
  const query = new URLSearchParams(location.search)
  const id = query.get('scene') ?? ''
  const path = Object.keys(scenes).find((p) => idOf(p) === id)
  if (!path) return showText(['scenes:', ...Object.keys(scenes).map(idOf)].join('\n'))
  const scene = (await scenes[path]!()).default
  const only = query.get('case')
  const names = Object.keys(scene.cases).filter((name) => !only || name === only)
  const cell = (name: string): VNode => h('figure', { 'data-case': name, style: 'margin:0;display:flex;flex-direction:column;align-items:flex-start;gap:8px' }, [
    h(scene.component, scene.cases[name]!.props),
    h('figcaption', { style: 'font:12px monospace' }, name),
  ])
  const app = await bootPreview(() => h('div', { style: 'display:flex;flex-wrap:wrap;gap:24px;padding:24px' }, names.map(cell)))
  for (const name of names) await scene.cases[name]!.seed?.()
  app.mount(root)
}

run().catch((error: unknown) => {
  console.error('[preview]', error)
  showText(`preview failed: ${error instanceof Error ? error.message : String(error)}`)
})

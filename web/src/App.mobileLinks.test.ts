// 手机上打开带着明确目的的地址：没登录先登录、回到完整原地址，再直接看到那件事；没有目的的首页仍是手机应用下载页。
// 走真实的路由、守卫与 App；整页去账号中心再回来 = 卸掉应用、从回调地址重新启动。
import { afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest'
import { h, onMounted, type App } from 'vue'
import { useRoute } from 'vue-router'
import { kiteRouterOf, type AuthProvider, type KitePlugin } from '@lumenlanai/kite-web'
import { config } from './api/config'
import { bootKiteApp, createKiteApp } from './kite-core/createKiteApp'

const user = { id: 'u1', nickname: 'Lin', avatarUrl: '', role: 'user', adminLevel: '' }
const at = '2026-12-20T09:00:00Z'
const ask = (id: string) => ({ id, kind: 'ask', status: 'pending', question: `问题 ${id}`, options: ['好', '不好'], asker: { kind: 'session', name: 'Claude Code' }, createdAt: at })
const page = { id: 'vw_1', kind: 'view', status: 'pending', question: '', asker: { kind: 'session', name: 'Claude Code' }, createdAt: at, view: { port: 5173, title: '预约页', machineId: 'm1', machineLabel: '书房电脑', revision: 1 } }
const run = { id: 'fr_1', kind: 'flow_run', status: 'pending', question: '开始这次发布？', options: ['confirm', 'reject'], context: JSON.stringify({ action: 'confirm', kind: 'release', runId: 'rn_1', planDigest: 'd', stepId: 's1' }), createdAt: at }
const cloudflare = { id: 'cloudflare', name: { zh: 'Cloudflare', en: 'Cloudflare' }, blurb: { zh: '', en: '' }, source: 'official', authKind: 'token', fields: [], provides: ['resources'], tools: [], help: { zh: '', en: '' } }
const replies: Record<string, unknown> = {
  '/api/decisions': { decisions: [ask('d1'), ask('d2'), page, run], kinds: ['ask', 'view', 'flow_run'], accessPending: { total: 0, complete: true } },
  '/api/me/ui-prefs': { uiMode: 'easy', focus: 'developer', revision: 1, setBy: 'user' },
  '/api/debug-tunnels': { tunnels: [], enabled: true },
  '/api/ops/catalog/cloudflare': { ...cloudflare, version: '1.0.0', previewHash: 'ph' },
  '/api/ops/overview': { connections: [] },
}

const openRequestById = vi.fn(async (_id: string) => 'opened' as const)
const Keys = {
  setup() {
    const id = String(useRoute().query.request ?? '')
    onMounted(() => { if (id) void openRequestById(id) })
    return () => h('div', { 'data-testid': 'keys-page' })
  },
}
const plugin: KitePlugin = {
  id: 'phone-app',
  routes: [{ name: 'keys', path: '/keys', component: Keys }, { name: 'devices', path: '/devices', component: { render: () => null } }],
  shells: { zhaoye: { render: () => h('div', { 'data-testid': 'download' }) }, mobileLinks: [{ name: 'keys', query: { request: 'sr_' } }] },
  secrets: { answering: () => false, openRequest: () => {}, openRequestById },
}
const login = vi.fn(async (_returnTo?: string) => {})
const logout = vi.fn(async () => {})
let app: App | undefined
async function open(address: string, signedIn: boolean) {
  app?.unmount()
  history.replaceState({}, '', address)
  document.body.innerHTML = '<div id="app"></div>'
  const auth: AuthProvider = {
    bootstrap: async () => (signedIn ? { user } : null),
    login,
    logout,
    accessToken: async () => 'tok',
    issuer: () => ({ baseURL: 'https://account.test', host: 'account.test', clientId: 'kiteapp' }),
    completeLogin: async () => ({ session: { user }, redirect: login.mock.calls.at(-1)?.[0] ?? '/' }),
  }
  app = createKiteApp({ auth, plugins: [plugin] })
  await bootKiteApp(app)
  return kiteRouterOf(app)
}
const find = (selector: string) => document.body.querySelector<HTMLElement>(selector)
const seen = (selector: string) => vi.waitFor(() => expect(find(selector), selector).not.toBeNull(), { timeout: 20_000 })
const width = (px: number) => Object.defineProperty(window, 'innerWidth', { value: px, configurable: true })

beforeAll(() => import('./views/LoginView.vue')) // 首次载入页面代码的耗时不算进某一条用例
beforeEach(() => {
  config.mock = false
  login.mockClear()
  openRequestById.mockClear()
  vi.stubGlobal('WebSocket', class { static OPEN = 1; readyState = 0; send() {} close() {} addEventListener() {} removeEventListener() {} })
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    const { pathname, search } = new URL(url, location.origin)
    // 全量概况一直不返回：手机「去连接」不能等它。
    if (pathname === '/api/ops/overview' && !search.includes('probe=false')) return new Promise<Response>(() => {})
    const reply = replies[pathname]
    return new Response(JSON.stringify(reply ?? { error: 'not_found' }), { status: reply ? 200 : 404 })
  }))
})
afterEach(() => {
  app?.unmount()
  app = undefined
  window.__KITE_RUNTIME__ = undefined
  localStorage.clear()
  sessionStorage.clear()
  vi.unstubAllGlobals()
})

const top = '[data-testid="waiting-deck-top"]'
it.each([
  { address: '/?dialog=waiting&dialogFocus=decision:d2', shows: `${top} [data-decision-id="d2"]` },
  { address: '/waiting?decision=d2', original: '/?dialog=waiting&dialogFocus=decision:d2', shows: `${top} [data-decision-id="d2"]` },
  { address: '/waiting?view=vw_1', original: '/?dialog=waiting&dialogFocus=view:vw_1', shows: `${top} .vc` },
  { address: '/waiting?session=s_9', original: '/?dialog=waiting&dialogFocus=session:s_9', shows: `${top} [data-decision-id="d1"]` },
  { address: '/?dialog=waiting&dialogFocus=decision:fr_1', shows: `${top} [data-decision-id="fr_1"] [data-testid="flow-card-yes"]` },
  { address: '/keys?request=sr_abcdefgh', shows: '[data-testid="keys-page"]' },
  { address: '/apps/debug-pages', shows: '[data-testid="app-notice"]' },
  { address: '/apps/debug-pages?ask=vw_1', shows: '[data-testid="app-notice"]' },
  { address: '/debug?ask=vw_1', original: '/apps/debug-pages?ask=vw_1', shows: '[data-testid="app-notice"]' },
  { address: '/ops?connect=cloudflare&card=mx_1', original: '/apps/ops?connect=cloudflare&card=mx_1', shows: '[data-testid="ops-add-dialog"]' },
])('手机上没登录打开 $address：登录后回到原地址，直接看到那件事', async ({ address, original = address, shows }) => {
  width(390)
  await open(address, false)
  await seen('button.login__btn')
  find('button.login__btn')!.click()
  await vi.waitFor(() => expect(login).toHaveBeenCalledTimes(1))
  expect(decodeURIComponent(login.mock.calls[0]![0]!)).toBe(original)

  const router = await open('/callback?code=c&state=s', false)
  await seen(shows)
  expect(find('[data-testid="download"]')).toBeNull()
  expect(openRequestById.mock.calls).toEqual(address.startsWith('/keys') ? [['sr_abcdefgh']] : []) // 只有一处接管
  // 之后自己走到没有目的的地址，照旧是下载页。
  for (const plain of ['/actions', '/apps/ops', '/']) {
    await router.push(plain)
    await seen('[data-testid="download"]')
  }
}, 60_000)

it('手机上直接打开首页仍是下载页，不送去登录', async () => {
  width(390)
  await open('/', false)
  await seen('[data-testid="download"]')
  expect(find('button.login__btn')).toBeNull()
})

it('已登录的人打开登录页直接去站内的目标，站外写法一律去首页；主动退出后停在登录页', async () => {
  width(1280)
  for (const [redirect, lands] of [
    ['/debug?ask=vw_1', '/apps/debug-pages?ask=vw_1'],
    ['//elsewhere.example/a', '/'],
    ['/\\elsewhere.example/a', '/'],
    ['/\t/elsewhere.example/a', '/'],
    ['https://elsewhere.example/a', '/'],
    ['/login?redirect=/debug', '/'],
  ] as const) {
    localStorage.setItem('kite.auth.signedIn', '1')
    const router = await open(`/login?redirect=${encodeURIComponent(redirect)}`, true)
    await vi.waitFor(() => expect(router.currentRoute.value.fullPath, redirect).toBe(lands))
  }
  expect(login).not.toHaveBeenCalled()
  expect(sessionStorage.getItem('kite.auth.autoResumeAt')).toBeNull()

  // 头像菜单里退出；空闲太久自动退出，退出请求没成也一样停在登录页，不被送回控制台。
  const leave = {
    menu: async () => {
      await seen('[data-testid="user-menu"]')
      find('[data-testid="user-menu"]')!.click()
      await seen('[data-testid="user-menu-list"] .logout')
      logout.mockImplementationOnce(async () => { localStorage.removeItem('kite.auth.signedIn') })
      find('[data-testid="user-menu-list"] .logout')!.click()
    },
    idle: async () => {
      logout.mockRejectedValueOnce(new Error('offline'))
      document.dispatchEvent(new Event('visibilitychange'))
    },
  }
  for (const how of ['menu', 'idle'] as const) {
    window.__KITE_RUNTIME__ = how === 'idle' ? { idleTimeoutMs: 1, strictAuth: true } : undefined
    const router = await open('/debug', true)
    await seen('[data-testid="app-notice"]')
    await leave[how]()
    await seen('button.login__btn')
    expect(router.currentRoute.value.name, how).toBe('login')
  }
  expect(login).not.toHaveBeenCalled()
}, 60_000)

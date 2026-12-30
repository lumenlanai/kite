// 应用请云鸢打开调试页（debug.open / debug.copy / debug.new）：窗口、地址、进入票都归云鸢，应用只知道有没有改。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { defineComponent, h } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../api/config'
import { dismissToast, useToasts } from '../composables/useToast'
import { useAppsStore } from '../stores/apps'
import { useFleetStore } from '../stores/fleet'
import { installTestAuth } from '../test/auth.fixture'
import AppHostDialogs from './AppHostDialogs.vue'
import { useHostOpen } from './hostOpen'

const TUNNEL = { id: 'tn_1', machineId: 'm1', port: 3000, title: '登录页改版', url: 'https://d1.example.test', openUrl: 'https://d1.example.test/login', createdAt: '', expiresAt: '' }
const VIEW = { id: 'vw_1', kind: 'view', status: 'pending', question: '', asker: { kind: 'session', name: 'Claude Code' }, createdAt: '2026-12-30T00:00:00Z', view: { port: 5173, title: '预约页', machineId: 'm1', machineLabel: '书房电脑', revision: 1 } }

let ticket: Record<string, unknown>
let reqs: { at: string; body?: string }[]
let wrapper: VueWrapper | undefined
let api: ReturnType<typeof useHostOpen>
const copied = vi.fn(async (_text: string) => {})
const opened = vi.fn()
const window_ = () => ({ opener: window as unknown, closed: false, location: { href: '' }, close: vi.fn() })

beforeEach(() => {
  config.mock = false
  installTestAuth('tok')
  setActivePinia(createPinia())
  ticket = { ...TUNNEL, enterUrl: 'https://d1.example.test/__kite/enter?t=TICKET&next=%2Flogin' }
  reqs = []
  copied.mockClear()
  opened.mockReset()
  vi.stubGlobal('open', opened)
  Object.defineProperty(navigator, 'clipboard', { value: { writeText: copied }, configurable: true })
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const path = new URL(url, location.origin).pathname.replace(/^\/api/, '')
    reqs.push({ at: `${init?.method ?? 'GET'} ${path}`, ...(init?.body ? { body: String(init.body) } : {}) })
    const reply = path === '/debug-tunnels/tn_1/ticket' ? ticket
      : path === '/debug-tunnels' ? { tunnels: [TUNNEL], enabled: true }
      : path === '/decisions' ? { decisions: [VIEW], kinds: ['ask', 'view'], accessPending: { total: 0, complete: true } }
      : path === '/decisions/vw_1/open' ? { tunnel: ticket, already: false } : undefined
    return new Response(JSON.stringify(reply ?? { code: 'tunnel.not_found' }), { status: reply ? 200 : 404 })
  }))
  const app = { installId: 'ad_debug', name: 'debug-pages', title: '调试', canOpen: [] }
  useAppsStore().setPlugins([{
    installId: 'ad_debug', name: 'debug-pages', kind: 'package', state: 'active', source: 'builtin', version: '1.0.0', displayName: { zh: '调试', en: 'Debug' },
    app: { views: [], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/debug-pages' }, permissions: { tools: [], hosts: [], runOptions: [], app: [{ id: 'debug_manage', state: 'allowed' }] },
  } as never])
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { render: () => null } }] })
  wrapper = mount(defineComponent({
    setup() {
      api = useHostOpen({ push: () => {}, here: () => ({ path: '/', query: {} }), app: () => app })
      return () => h(AppHostDialogs, { dialog: api.dialog.value })
    },
  }), { attachTo: document.body, global: { plugins: [router] } })
})
afterEach(() => {
  wrapper?.unmount()
  for (const it of [...useToasts().items.value]) dismissToast(it.id)
  document.body.innerHTML = ''
  vi.unstubAllGlobals()
})
const say = () => useToasts().items.value.map((it) => it.message)

it('收到消息当下就开窗，领到票再跳转；新窗够不着云鸢，回包里没有地址', async () => {
  const win = window_()
  opened.mockReturnValue(win)
  const done = api.open('debug.open', { id: 'tn_1', path: '/orders?tab=1' })!
  expect(opened.mock.calls).toEqual([['', '_blank']]) // 还没等任何请求
  expect(await done).toEqual({ changed: false })
  expect([win.opener, win.location.href]).toEqual([null, 'https://d1.example.test/__kite/enter?t=TICKET&next=%2Forders%3Ftab%3D1'])
  expect([reqs.map((r) => r.at), win.close.mock.calls.length, say()]).toEqual([['POST /debug-tunnels/tn_1/ticket'], 0, []])
})

it('窗口被浏览器拦下：先问用户，点了「打开」才领票开窗', async () => {
  opened.mockReturnValueOnce(null)
  const done = api.open('debug.open', { id: 'tn_1' })!
  await vi.waitFor(() => expect(document.querySelector('[data-testid="app-page-confirm"]')).not.toBeNull())
  const box = document.querySelector('[data-testid="app-page-confirm"]')!
  expect(box.textContent).toContain('打开“登录页改版”？')
  expect(reqs.map((r) => r.at)).toEqual(['GET /debug-tunnels'])
  const win = window_()
  opened.mockReturnValue(win)
  box.querySelector<HTMLElement>('.cd-confirm')!.click()
  expect(opened).toHaveBeenCalledTimes(2)
  expect(await done).toEqual({ changed: false })
  expect(win.location.href).toBe('https://d1.example.test/__kite/enter?t=TICKET&next=%2Flogin')
})

it.each([
  { name: 'http 且没说是自己的端口池', more: { enterUrl: 'http://10.0.0.5:20001/__kite/enter?t=T' }, lands: '' },
  { name: 'http 且明说不是', more: { enterUrl: 'http://10.0.0.5:20001/__kite/enter?t=T', plainHttp: false }, lands: '' },
  { name: 'http 且是自己的端口池', more: { enterUrl: 'http://10.0.0.5:20001/__kite/enter?t=T', plainHttp: true }, lands: 'http://10.0.0.5:20001/__kite/enter?t=T' },
  { name: '脚本地址', more: { enterUrl: 'javascript:alert(1)', plainHttp: true }, lands: '' },
])('进入地址的协议：$name', async ({ more, lands }) => {
  for (const id of ['tn_1', 'vw_1']) {
    ticket = { ...TUNNEL, ...more }
    const win = window_()
    opened.mockReturnValue(win)
    await api.open('debug.open', { id })
    expect([id, win.location.href, win.close.mock.calls.length]).toEqual([id, lands, lands ? 0 : 1])
  }
  expect(say().every((x) => x === '这个地址不安全，没有打开')).toBe(true)
  expect(say().length > 0).toBe(!lands)
})

it('路径带协议、双斜杠、反斜杠或往上走：一律不收，也不开窗', async () => {
  for (const path of ['https://evil.test/', '//evil.test', '/a//b', '/\\evil.test', 'login', '/a/../b', '/a b', 1]) {
    expect(api.open('debug.open', { id: 'tn_1', path }), String(path)).toBeNull()
  }
  expect([opened.mock.calls.length, reqs.length]).toEqual([0, 0])
})

it('请你看的那一页：走原来的「去看看」，记为看过；已经不在了就关掉空窗说一声', async () => {
  const win = window_()
  opened.mockReturnValue(win)
  expect(await api.open('debug.open', { id: 'vw_1', path: '/b' })).toEqual({ changed: true })
  expect([opened.mock.calls.length, win.opener, win.location.href]).toEqual([1, null, 'https://d1.example.test/__kite/enter?t=TICKET&next=%2Flogin'])
  expect(JSON.parse(reqs.find((r) => r.at === 'POST /decisions/vw_1/open')!.body!)).toMatchObject({ path: '/b' })
  for (const [id, message] of [['vw_gone', '这条请求已经处理过了。'], ['tn_gone', '这个调试页已经不在了。']] as const) {
    const blank = window_()
    opened.mockReturnValue(blank)
    expect(await api.open('debug.open', { id })).toEqual({ changed: false })
    expect([blank.location.href, blank.close.mock.calls.length, say().pop()]).toEqual(['', 1, message])
  }
})

it('复制地址：复制的不含进入票，浮层说一声；没有这一页只提示用户', async () => {
  expect(await api.open('debug.copy', { id: 'tn_1' })).toEqual({ changed: false })
  await vi.waitFor(() => expect(say()).toEqual(['链接已复制']))
  expect(copied.mock.calls).toEqual([['https://d1.example.test/login']])
  expect(await api.open('debug.copy', { id: 'nope' })).toEqual({ changed: false })
  await vi.waitFor(() => expect(say()).toEqual(['链接已复制', '打不开这一项，它可能已经不在了']))
})

it('新开调试页：说了哪台电脑直接到那一步，没说先选；端口不对不收', async () => {
  useFleetStore().machines = [{ id: 'm1', hostname: 'study', displayName: '书房电脑', online: true, agents: [] }] as never
  expect(api.open('debug.new', { port: 70000 })).toBeNull()
  expect(await api.open('debug.new', { machineId: 'not-mine' })).toEqual({ changed: false })
  const picking = api.open('debug.new', {})!
  await vi.waitFor(() => expect(document.querySelector('[data-testid="app-debug-next"]')).not.toBeNull())
  expect(document.querySelector<HTMLButtonElement>('[data-testid="app-debug-next"]')!.disabled).toBe(true)
  document.querySelector<HTMLElement>('[data-testid="app-debug-cancel"]')!.click()
  expect(await picking).toEqual({ changed: false })
  const direct = api.open('debug.new', { machineId: 'm1', port: 3000 })!
  await vi.waitFor(() => expect(reqs.map((r) => r.at)).toContain('GET /machines/m1/listening-ports'))
  await flushPromises()
  expect(document.querySelector('[data-testid="app-debug-next"]')).toBeNull()
  api.close()
  await direct
})

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import AppHostView from './AppHostView.vue'
import { appsApi } from '../api/apps'
import { useAppsStore } from '../stores/apps'
import { useDecisionsStore } from '../stores/decisions'
import { dismissToast, useToasts } from '../composables/useToast'

// 应用宿主：沙箱框架、端口通道、需要确认的调用、没有响应 / 离开云鸢时的替换内容。
// 框架里的应用用一个假窗口与一个真的 MessageChannel 端口扮演：宿主只认第一条 ui/initialize，
// 之后一切消息只走宿主转移给它的那个端口。
vi.mock('../api/apps', async (orig) => ({
  ...(await orig<typeof import('../api/apps')>()),
  appsApi: { openView: vi.fn(), call: vi.fn(), getCall: vi.fn(), getState: vi.fn(), putState: vi.fn() },
}))

interface Rpc { jsonrpc?: string; id?: number; method?: string; params?: Record<string, unknown>; result?: Record<string, unknown>; error?: { code: number; data?: Record<string, unknown> } }
const api = vi.mocked(appsApi)
const plugin = (over: Record<string, unknown> = {}) => ({
  installId: 'ad_ops', name: 'ops', kind: 'package', state: 'active', source: 'builtin', version: '1.0.0', displayName: { zh: '运维', en: 'Ops' },
  app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/ops' }, permissions: { tools: [], hosts: [], runOptions: [] }, ...over,
}) as never
const probe: string[] = []
const DecisionCard = { setup: () => ({ approve: () => { const st = useDecisionsStore(); probe.push(st === (pinia && useDecisionsStore(pinia)) ? 'approve:same' : 'approve:other'); return st.items.splice(0) } }), template: '<button data-testid="dc-approve" @click="approve">同意</button>' }
const settle = async (cond: () => unknown) => {
  const t0 = performance.now()
  while (!cond() && performance.now() - t0 < 3000) await new Promise<void>((r) => setImmediate(r))
  expect(cond()).toBeTruthy()
}
// 等确认卡进入可点状态：计时用假时钟，每次推进一小步，直到卡上标出已生效（卡上的计时是挂载之后才起的）。
const arm = () => settle(() => { vi.advanceTimersByTime(100); return document.querySelector('.ac-card')?.getAttribute('data-armed') === 'true' })
const q = (id: string) => document.querySelector(`[data-testid="${id}"]`) as HTMLElement | null

let pinia: Pinia
let wrapper: VueWrapper | undefined
let ports: MessagePort[] = []

// 打开一个应用页，返回框架与「应用那一侧」的假窗口；握手之前的一切都还没发生。
async function open(over: Record<string, unknown> = {}) {
  useAppsStore().setPlugins([plugin(over)])
  api.openView.mockResolvedValue({ url: '/v1/apps/views/t1', expiresAt: '', sha256: '', version: '1.0.0' })
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/apps/:name/:rest(.*)*', component: AppHostView }] })
  await router.push('/apps/ops')
  wrapper = mount(AppHostView, { attachTo: document.body, global: { plugins: [pinia, router], stubs: { DecisionCard } } })
  await flushPromises()
  const frame = document.querySelector('iframe') as HTMLIFrameElement
  const win = { postMessage: vi.fn() }
  Object.defineProperty(frame, 'contentWindow', { value: win, configurable: true })
  return { frame, win }
}
const fromWindow = (source: unknown, data: Rpc) => window.dispatchEvent(new MessageEvent('message', { data: { jsonrpc: '2.0', ...data }, source: source as MessageEventSource }))

// 应用完成握手：发 ui/initialize，拿到端口，收到应答后发 initialized。
async function handshake(win: { postMessage: ReturnType<typeof vi.fn> }) {
  fromWindow(win, { id: 1, method: 'ui/initialize', params: {} })
  await settle(() => win.postMessage.mock.calls.length === 1)
  const port = win.postMessage.mock.calls[0][2][0] as MessagePort
  ports.push(port)
  const inbox: Rpc[] = []
  port.onmessage = (e) => inbox.push(e.data as Rpc)
  await settle(() => inbox.some((m) => m.id === 1))
  port.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/initialized' })
  const call = (id: number, name = 'kite_get_ops_overview') => port.postMessage({ jsonrpc: '2.0', id, method: 'tools/call', params: { name, arguments: {} } })
  const reply = async (id: number) => { await settle(() => inbox.find((m) => m.id === id)); return inbox.find((m) => m.id === id)! }
  return { port, inbox, call, reply }
}
const seeCard = (id = 'mx_1') => useDecisionsStore().items.push({ id, opsCall: { toolLabel: '开机', serviceName: '阿里云', risk: 'cost' } } as never)
const needs = { status: 'needs_confirmation', callId: 'c1', decision: { status: 'needs_confirmation', callId: 'c1', decisionIds: ['mx_1'], preview: null } } as never

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  pinia = createPinia()
  setActivePinia(pinia)
  vi.spyOn(useDecisionsStore(), 'load').mockResolvedValue(undefined)
  for (const m of [api.openView, api.call, api.getCall, api.getState, api.putState]) m.mockReset()
  api.getState.mockResolvedValue({ state: null, maxBytes: 65536 })
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  for (const p of ports) p.close()
  ports = []
  document.body.innerHTML = ''
  vi.useRealTimers()
})

describe('应用宿主', () => {
  it('需要确认的调用：同意取回结果，不同意是 -32001，稍后是 -32002 且卡留在「等你决定」', async () => {
    const { win } = await open()
    const app = await handshake(win)
    api.call.mockResolvedValue(needs)
    // 取结果有两处会读：宿主每 2 秒看一眼调用落定没有，通道在卡落定后取结果；所以按调用返回固定结果，不用只管一次的回包。
    api.getCall.mockResolvedValue({ status: 'done', result: { structuredContent: { ok: true } } })
    seeCard()
    app.call(10)
    await settle(() => q('app-confirm'))
    await arm()
    q('dc-approve')!.click()
    expect((await app.reply(10)).result).toEqual({ structuredContent: { ok: true } })
    expect(api.call.mock.calls[0][1]).toMatchObject({ view: 'main', name: 'kite_get_ops_overview', idempotencyKey: expect.stringMatching(/^app:[0-9a-f]{56}$/) })

    seeCard()
    api.getCall.mockResolvedValue({ status: 'failed', code: 'ops_call_rejected' })
    app.call(11)
    await settle(() => q('app-confirm'))
    await arm()
    q('dc-approve')!.click()
    expect((await app.reply(11)).error?.code).toBe(-32001)

    // 同意的请求没成功（决定被放回「等你决定」）：卡重新出现并提示；应用那边的调用继续等这张卡的结果
    for (const x of useToasts().items.value) dismissToast(x.id)
    seeCard()
    api.getCall.mockResolvedValue({ status: 'needs_confirmation', callId: 'c1' } as never)
    app.call(13)
    await settle(() => q('app-confirm'))
    await arm()
    probe.length = 0
    const cap = () => probe.push('doc-capture')
    const bub = () => probe.push('doc-bubble')
    document.addEventListener('click', cap, true)
    document.addEventListener('click', bub, false)
    const before = { items: useDecisionsStore().items.length, armed: document.querySelector('.ac-card')?.getAttribute('data-armed') }
    q('dc-approve')!.click()
    const afterClick = useDecisionsStore().items.length
    document.removeEventListener('click', cap, true)
    document.removeEventListener('click', bub, false)
    const gone = performance.now()
    try { await settle(() => !q('app-confirm')) } catch (e) {
      console.log('DIAG c13-stuck', JSON.stringify({ probe, before, afterClick, ms: Math.round(performance.now() - gone), items: useDecisionsStore().items.map((d) => d.id), layers: document.querySelectorAll('[data-testid="app-confirm"]').length, armed: [...document.querySelectorAll('.ac-card')].map((x) => x.getAttribute('data-armed')), approveBtns: document.querySelectorAll('[data-testid="dc-approve"]').length, getCall: api.getCall.mock.calls.length, toasts: useToasts().items.value.map((x) => x.message), stage: document.querySelector('.ah-stage')?.innerHTML.slice(0, 300) }))
      throw e
    }
    seeCard()
    await settle(() => q('app-confirm'))
    expect(useToasts().items.value.map((x) => x.message)).toEqual(['没能提交，请再试一次'])
    expect(app.inbox.some((m) => m.id === 13)).toBe(false)
    await arm()
    api.getCall.mockResolvedValue({ status: 'failed', code: 'ops_call_rejected' })
    q('dc-approve')!.click()
    expect((await app.reply(13)).error?.code).toBe(-32001)

    seeCard()
    app.call(12)
    await settle(() => q('app-confirm'))
    q('app-confirm-later')!.click()
    const deferred = await app.reply(12)
    expect([deferred.error?.code, deferred.error?.data?.decisionId]).toEqual([-32002, 'mx_1'])
    expect(useDecisionsStore().items.map((d) => d.id)).toEqual(['mx_1'])
    expect(q('app-confirm')).toBeNull()
  })

  it('卡出现 500 毫秒内点「同意」无效；到时间才生效；卡在时应用区不可操作', async () => {
    const { win } = await open()
    const app = await handshake(win)
    api.call.mockResolvedValue(needs)
    api.getCall.mockResolvedValue({ status: 'done', result: {} })
    seeCard()
    app.call(20)
    await settle(() => q('app-confirm'))
    expect(document.querySelector('iframe')!.hasAttribute('inert')).toBe(true)
    vi.advanceTimersByTime(499)
    q('dc-approve')!.click()
    expect(useDecisionsStore().items).toHaveLength(1)
    vi.advanceTimersByTime(1)
    q('dc-approve')!.click()
    await app.reply(20)
    expect([useDecisionsStore().items.length, q('app-confirm'), document.querySelector('iframe')!.hasAttribute('inert')]).toEqual([0, null, false])
  })

  it('第三方应用常驻一条细条；框架只给 allow-scripts，不带来源页地址', async () => {
    await open({ source: 'third_party' })
    expect(q('app-third-strip')?.textContent).toContain('第三方')
    const frame = document.querySelector('iframe')!
    expect([frame.getAttribute('sandbox'), frame.getAttribute('referrerpolicy')]).toEqual(['allow-scripts', 'no-referrer'])
    wrapper!.unmount()
    document.body.innerHTML = ''
    await open({ source: 'builtin' })
    expect(q('app-third-strip')).toBeNull()
  })

  it('框架第二次 load（应用自己跳走了）：关端口、换成说明页、挂起的结果不再送达', async () => {
    const { frame, win } = await open()
    const app = await handshake(win)
    let finish!: (v: { status: 'done'; result: unknown }) => void
    api.call.mockReturnValue(new Promise((r) => { finish = r }))
    frame.dispatchEvent(new Event('load'))
    app.call(30)
    await settle(() => api.call.mock.calls.length === 1)
    frame.dispatchEvent(new Event('load'))
    await flushPromises()
    expect(q('app-notice')?.getAttribute('data-block')).toBe('left')
    expect(document.querySelector('iframe')).toBeNull()
    finish({ status: 'done', result: { late: true } })
    await flushPromises()
    await new Promise<void>((r) => setImmediate(r))
    expect(app.inbox.some((m) => m.id === 30)).toBe(false)
  })

  it('握手后 10 秒仍没有 initialized：先重换一次界面地址，再没有就是没有响应', async () => {
    const { win } = await open()
    fromWindow(win, { id: 1, method: 'ui/initialize', params: {} })
    await settle(() => win.postMessage.mock.calls.length === 1)
    vi.advanceTimersByTime(10_000)
    await flushPromises()
    expect(api.openView).toHaveBeenCalledTimes(2)
    expect(q('app-notice')).toBeNull()
    const second = { postMessage: vi.fn() }
    Object.defineProperty(document.querySelector('iframe')!, 'contentWindow', { value: second, configurable: true })
    fromWindow(second, { id: 1, method: 'ui/initialize', params: {} })
    await settle(() => second.postMessage.mock.calls.length === 1)
    vi.advanceTimersByTime(10_000)
    await flushPromises()
    expect(q('app-notice')?.getAttribute('data-block')).toBe('noResponse')
    expect(api.openView).toHaveBeenCalledTimes(2)
  })

  it('端口通道：窗口上只受理首次 load 前的第一条 ui/initialize，只转移一次端口，之后一切走端口', async () => {
    const { frame, win } = await open()
    fromWindow({}, { id: 1, method: 'ui/initialize', params: {} }) // 不是本框架的窗口
    fromWindow(win, { id: 2, method: 'tools/call', params: { name: 'x' } }) // 不是握手
    expect(win.postMessage).not.toHaveBeenCalled()
    const app = await handshake(win)
    fromWindow(win, { id: 3, method: 'ui/initialize', params: {} }) // 同一窗口的第二条
    frame.dispatchEvent(new Event('load'))
    fromWindow(win, { id: 4, method: 'ui/initialize', params: {} }) // 首次 load 之后
    await flushPromises()
    expect(win.postMessage).toHaveBeenCalledTimes(1)
    const [message, target, transfer] = win.postMessage.mock.calls[0]
    expect([message, target, transfer.length]).toEqual([{ jsonrpc: '2.0', method: 'kite/port' }, '*', 1])
    const hello = app.inbox.find((m) => m.id === 1)!.result as { hostContext: { theme: string; styles: { variables: Record<string, string> } }; hostCapabilities: Record<string, unknown> }
    expect(hello.hostContext.theme).toMatch(/^(light|dark)$/)
    expect(Object.keys(hello.hostContext.styles.variables)).toContain('--color-background-primary')
    expect(hello.hostCapabilities).toHaveProperty('viewState')
    expect((hello.hostContext as Record<string, unknown>)['com.lumenlan.kite/terminals']).toEqual({}) // 自带应用拿得到每台服务器的终端会话数
    api.call.mockResolvedValue({ status: 'done', result: { n: 1 } })
    app.call(5)
    expect((await app.reply(5)).result).toEqual({ n: 1 })
    // 走端口的第二次 load：端口关了，再发的消息没有任何回应
    frame.dispatchEvent(new Event('load'))
    await flushPromises()
    app.call(6)
    await new Promise<void>((r) => setImmediate(r))
    await new Promise<void>((r) => setImmediate(r))
    expect(app.inbox.some((m) => m.id === 6)).toBe(false)
    expect(api.call).toHaveBeenCalledTimes(1)
  })
})

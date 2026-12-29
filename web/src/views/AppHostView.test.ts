import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, type PropType } from 'vue'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import AppHostView from './AppHostView.vue'
import { limitFrames } from '../apps/frameLimit'
import { announceFlowRun } from '../apps/flowRuns'
import { appsApi } from '../api/apps'
import { answerDecision } from '../api/decisions'
import { FlowApiError, flowsApi } from '../api/flows'
import { pluginsApi } from '../api/plugins'
import { readDoc } from '../api/actionDossier'
import { getTaskRecord } from '../api/tasks'
import { useAppsStore } from '../stores/apps'
import { useAgentWorkStore } from '../stores/agentWork'
import { useDecisionsStore } from '../stores/decisions'
import { useFleetStore } from '../stores/fleet'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { dismissToast, useToasts } from '../composables/useToast'

// 应用宿主：沙箱框架、端口通道、需要确认的调用、没有响应 / 离开云鸢时的替换内容。
// 框架里的应用用一个假窗口与一个真的 MessageChannel 端口扮演：宿主只认第一条 ui/initialize，
// 之后一切消息只走宿主转移给它的那个端口。
vi.mock('../api/apps', async (orig) => ({
  ...(await orig<typeof import('../api/apps')>()),
  appsApi: { openView: vi.fn(), call: vi.fn(), getCall: vi.fn(), getState: vi.fn(), putState: vi.fn(), getLinks: vi.fn(), putLinks: vi.fn() },
}))
// 框架能打开的地址由真浏览器拦，在 e2e/app-host-geometry.mjs 里验
vi.mock('../apps/frameLimit', () => ({ limitFrames: vi.fn(async () => true) }))
vi.mock('../api/plugins', async (orig) => { const m = await orig<typeof import('../api/plugins')>(); return { ...m, pluginsApi: { ...m.pluginsApi, list: vi.fn() } } })
vi.mock('../api/actionDossier', async (orig) => ({ ...(await orig<typeof import('../api/actionDossier')>()), readDoc: vi.fn() }))
vi.mock('../api/tasks', async (orig) => ({ ...(await orig<typeof import('../api/tasks')>()), getTaskRecord: vi.fn() }))

interface Rpc { jsonrpc?: string; id?: number; method?: string; params?: Record<string, unknown>; result?: Record<string, unknown>; error?: { code: number; data?: Record<string, unknown> } }
vi.mock('../api/decisions', async (orig) => ({ ...(await orig<typeof import('../api/decisions')>()), answerDecision: vi.fn() }))
const api = vi.mocked(appsApi)
const answered = vi.mocked(answerDecision)
const plugin = (over: Record<string, unknown> = {}) => ({
  installId: 'ad_ops', name: 'ops', kind: 'package', state: 'active', source: 'builtin', version: '1.0.0', displayName: { zh: '运维', en: 'Ops' },
  app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/ops' }, permissions: { tools: [], hosts: [], runOptions: [] }, ...over,
}) as never
/** 申请了两项运维权限、「查看」已允许的应用；act 是「操作」那一项的选择。 */
const opsAllowed = (act: string) => ({ permissions: { tools: [], hosts: [], runOptions: [], app: [{ id: 'ops_view', state: 'allowed' }, { id: 'ops_act', state: act }] } })
// 假的决定卡：点「同意」走真的 decisions.answer（先拿掉卡，请求失败再放回并弹它自己的浮层），请求用 mock。
const DecisionCard = defineComponent({ props: { decision: { type: Object as PropType<{ id: string }>, required: true } }, setup: (p) => ({ approve: () => useDecisionsStore().answer(p.decision.id, '同意') }), template: '<button data-testid="dc-approve" @click="approve">同意</button>' })
// 新建对话框与文件预览各有自己的用例，这里只看宿主把什么交给它们、它们交回什么之后宿主做什么。
const NewWorkComposer = defineComponent({ props: ['prefill'], emits: ['started'], template: '<button data-testid="start" @click="$emit(\'started\', \'s_new\')">{{ prefill }}</button>' })
const FilePreviewModal = defineComponent({ props: ['name', 'actionFile'], emits: ['close'], template: '<button data-testid="file" @click="$emit(\'close\')">{{ name }} {{ actionFile.version }}</button>' })
const AppFileViewStub = defineComponent({ props: ['installId', 'view', 'name', 'bytes', 'maxBytes'], template: '<div data-testid="app-file-view-stub">{{ installId }} {{ view }} {{ name }} {{ bytes.length }} {{ maxBytes }}</div>' })
const settle = async (cond: () => unknown) => {
  const t0 = performance.now()
  while (!cond() && performance.now() - t0 < 3000) await new Promise<void>((r) => setImmediate(r))
  expect(cond()).toBeTruthy()
}
// 等确认卡进入可点状态：计时用假时钟，每次推进一小步，直到卡上标出已生效（卡上的计时是挂载之后才起的）。
// Vue 的事件处理函数会忽略「点击发生的毫秒不晚于它挂上的毫秒」的事件；卡刚挂上时紧接着点，同一毫秒内会被忽略，所以点之前让真实时间走过 2 毫秒。
const elapse = async () => { const t0 = Date.now(); while (Date.now() - t0 < 2) await new Promise<void>((r) => setImmediate(r)) }
const arm = async () => {
  await settle(() => { vi.advanceTimersByTime(100); return document.querySelector('.ac-card')?.getAttribute('data-armed') === 'true' })
  await elapse()
}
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
  wrapper = mount(AppHostView, { attachTo: document.body, global: { plugins: [pinia, router], stubs: { DecisionCard, NewWorkComposer, FilePreviewModal, AppFileView: AppFileViewStub } } })
  await flushPromises()
  const frame = document.querySelector('iframe') as HTMLIFrameElement
  const win = { postMessage: vi.fn() }
  Object.defineProperty(frame, 'contentWindow', { value: win, configurable: true })
  return { frame, win, router }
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
const seeCard = (id = 'mx_1') => useDecisionsStore().items.push({ id, status: 'pending', opsCall: { toolLabel: '开机', serviceName: '阿里云', risk: 'cost' } } as never)
const needsOf = (id: string) => ({ status: 'needs_confirmation', callId: 'c1', decision: { status: 'needs_confirmation', callId: 'c1', decisionIds: [id], preview: null } }) as never
const needs = needsOf('mx_1')

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  pinia = createPinia()
  setActivePinia(pinia)
  vi.spyOn(useDecisionsStore(), 'load').mockResolvedValue(undefined)
  for (const m of [api.openView, api.call, api.getCall, api.getState, api.putState, api.getLinks, api.putLinks]) m.mockReset()
  answered.mockReset()
  answered.mockResolvedValue(null)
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

    // 同意的请求没成功：决定回到「等你决定」，卡重新出现，只弹决定列表自己那一条浮层；应用那边的调用继续等这张卡的结果
    for (const x of useToasts().items.value) dismissToast(x.id)
    seeCard('mx_9')
    api.call.mockResolvedValueOnce(needsOf('mx_9'))
    api.getCall.mockResolvedValue({ status: 'needs_confirmation', callId: 'c1' } as never)
    app.call(13)
    await settle(() => q('app-confirm'))
    await arm()
    let fail!: (e: Error) => void
    answered.mockImplementationOnce(() => new Promise((_, reject) => { fail = reject }))
    q('dc-approve')!.click()
    await settle(() => !q('app-confirm'))
    fail(new Error('network'))
    await arm()
    expect(useToasts().items.value.map((x) => x.message)).toEqual(['答复没送出去，请再试一次。'])
    expect(app.inbox.some((m) => m.id === 13)).toBe(false)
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
    await elapse()
    expect(document.querySelector('iframe')!.hasAttribute('inert')).toBe(true)
    vi.advanceTimersByTime(499)
    q('dc-approve')!.click()
    expect(useDecisionsStore().items).toHaveLength(1)
    vi.advanceTimersByTime(1)
    q('dc-approve')!.click()
    await app.reply(20)
    expect([useDecisionsStore().items.length, q('app-confirm'), document.querySelector('iframe')!.hasAttribute('inert')]).toEqual([0, null, false])

    // 决定还没到：卡先以「正在打开」挂载，过了 600 毫秒决定才到；500 毫秒从决定出现起算，不从卡挂载起算
    api.call.mockResolvedValue(needsOf('mx_8'))
    api.getCall.mockResolvedValue({ status: 'needs_confirmation', callId: 'c1' } as never)
    app.call(21)
    await settle(() => q('app-confirm'))
    expect(q('dc-approve')).toBeNull()
    vi.advanceTimersByTime(600)
    seeCard('mx_8')
    await settle(() => q('dc-approve'))
    await elapse()
    vi.advanceTimersByTime(499)
    q('dc-approve')!.click()
    expect(useDecisionsStore().items).toHaveLength(1)
    vi.advanceTimersByTime(1)
    q('dc-approve')!.click()
    expect(useDecisionsStore().items).toHaveLength(0)
    api.getCall.mockResolvedValue({ status: 'done', result: {} })
    await app.reply(21)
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

  it('端口通道：窗口上只受理第一条 ui/initialize，只转移一次端口，之后一切走端口', async () => {
    // 限制不住框架能打开的地址时，不取界面也不建框架
    vi.mocked(limitFrames).mockResolvedValueOnce(false)
    await expect(open()).rejects.toThrow()
    expect([api.openView.mock.calls.length, document.querySelector('iframe'), q('app-notice')?.getAttribute('data-block')]).toEqual([0, null, 'unlimited'])
    wrapper!.unmount()
    const { frame, win, router } = await open(opsAllowed('allowed'))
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
    expect((hello.hostContext as Record<string, unknown>)['com.lumenlan.kite/terminals']).toEqual({}) // 允许查看运维服务的应用拿得到每台服务器的终端会话数
    api.call.mockResolvedValue({ status: 'done', result: { n: 1 } })
    app.call(5)
    expect((await app.reply(5)).result).toEqual({ n: 1 })
    // 没收的原因原样带给应用
    const detail = { source: 'plugin' as const, message: '第二条不能这样写', field: 'items[1]' }
    api.call.mockResolvedValue({ status: 'failed', code: 'invalid_params', detail })
    app.call(7)
    expect((await app.reply(7)).error).toMatchObject({ code: -32008, data: { toolCode: 'invalid_params', detail } })
    // kite/navigate：宿主用来开自己界面的参数（设置、等你决定、插件深链等）与不干净的路径一律拒绝（-32602），路由不动
    const nav = async (id: number, params: Record<string, unknown>) => { app.port.postMessage({ jsonrpc: '2.0', id, method: 'kite/navigate', params }); return (await app.reply(id)).error?.code }
    const refused: Record<string, unknown>[] = [
      { path: '/', query: { settings: 'storage' } },
      { path: '/', query: { dialog: 'waiting', dialogFocus: 'x' } },
      { path: '/', query: { settings: 'plugins', add: 'url', confirm: 'third_party', url: 'https://x.test/m.json' } },
      { path: '/a?settings=plugins' },
      { path: '/a#x' },
      { path: '/%2e%2e/x' },
      { path: '/a%2fb' },
      { path: '/a\\b' },
    ]
    for (const [i, params] of refused.entries()) expect(await nav(100 + i, params)).toBe(-32602)
    expect(router.currentRoute.value.fullPath).toBe('/apps/ops')
    expect(await nav(120, { path: '/nodes', query: { q: 'x' } })).toBeUndefined()
    expect(router.currentRoute.value.fullPath).toBe('/apps/ops/nodes?q=x')
    // kite/back：有上一处就退回去，连点只退一步；没有上一处就换成给出的地址，不多出一条历史
    const push = vi.spyOn(router, 'push')
    const goBack = (id: number, path: string, query = {}) => app.port.postMessage({ jsonrpc: '2.0', id, method: 'kite/back', params: { fallback: { path, query } } })
    const leave = vi.spyOn(router, 'back').mockImplementation(() => {}) // 浏览器后退要过一会儿才到
    goBack(121, '/x')
    goBack(122, '/x')
    await app.reply(122)
    expect(leave).toHaveBeenCalledTimes(1)
    expect(router.currentRoute.value.fullPath).toBe('/apps/ops/nodes?q=x')
    leave.mockRestore()
    router.back()
    await settle(() => router.currentRoute.value.fullPath === '/apps/ops')
    goBack(123, '/x', { q: 'z' })
    await settle(() => router.currentRoute.value.fullPath === '/apps/ops/x?q=z')
    goBack(124, '/x', { settings: 'storage' })
    expect((await app.reply(124)).error?.code).toBe(-32602)
    expect(push).not.toHaveBeenCalled()
    push.mockRestore()
    // 地址上有宿主保留参数时，下发给应用的路由里不带它们
    await router.push('/apps/ops/nodes?settings=plugins&plugin=p1&q=y')
    await settle(() => {
      vi.advanceTimersByTime(60)
      return app.inbox.some((m) => m.method === 'ui/notifications/host-context-changed' && (m.params?.['com.lumenlan.kite/route'] as { query: Record<string, string> }).query.q === 'y')
    })
    const pushed = app.inbox.filter((m) => m.method === 'ui/notifications/host-context-changed')
    const changed = pushed[pushed.length - 1]
    expect((changed.params!['com.lumenlan.kite/route'] as { query: unknown }).query).toEqual({ q: 'y' })
    // 运行更新：只把服务端列了这个应用的那一次交给它
    for (const id of ['ad_else', 'ad_ops']) announceFlowRun({ runId: id, rev: 2, state: 'paused', installs: [id] })
    announceFlowRun({ runId: 'ad_ops', rev: 1, state: 'running', installs: ['ad_ops'] }) // 晚到的旧版本
    await settle(() => { vi.advanceTimersByTime(60); return app.inbox.some((m) => m.params?.runs) })
    expect(app.inbox.filter((m) => m.params?.runs).pop()!.params!.runs).toEqual([{ runId: 'ad_ops', rev: 2, state: 'paused' }])
    // 走端口的第二次 load：端口关了，再发的消息没有任何回应
    frame.dispatchEvent(new Event('load'))
    await flushPromises()
    app.call(6)
    await new Promise<void>((r) => setImmediate(r))
    await new Promise<void>((r) => setImmediate(r))
    expect(app.inbox.some((m) => m.id === 6)).toBe(false)
    expect(api.call).toHaveBeenCalledTimes(2)
  })

  it('要用到的插件没准备好：逐项写原因与下一步，好了自己打开；缺一项权限说清是哪一项，应用只能打开自己的权限', async () => {
    const dep = (name: string, state: string, more = {}) => ({ plugin: name, name: { zh: name, en: name }, minVersion: '1.0.0', optional: false, purpose: { zh: '用途', en: 'Use' }, state, installId: `ad_${name}`, ...more })
    const dependencies = [
      dep('board', 'not_connected'), dep('mail', 'preparing'), dep('files', 'machine_offline', { machineName: '工作站' }), dep('forms', 'tools_missing', { missingTools: [{ zh: '读取表单', en: 'Read forms' }] }),
      dep('notes', 'missing', { installId: undefined }), dep('plans', 'not_in_catalog', { installId: undefined }), dep('extra', 'disabled', { optional: true }),
    ]
    const sees = { tools: [], hosts: [], runOptions: [], app: [{ id: 'conversations', name: { zh: '查看关联的对话', en: 'View linked conversations' }, detail: { zh: '', en: '' }, state: 'pending' }] }
    const app = { source: 'third_party', dependencies, permissions: sees }
    useAppsStore().setPlugins([plugin({ ...app, appState: 'blocked' })])
    vi.spyOn(pluginsApi, 'list').mockRejectedValue(new Error('offline'))
    vi.spyOn(pluginsApi, 'get').mockRejectedValue(new Error('offline'))
    vi.spyOn(pluginsApi, 'catalog').mockResolvedValue({ items: [], unconfigured: true })
    api.openView.mockResolvedValue({ url: '/v1/apps/views/t1', expiresAt: '', sha256: '', version: '1.0.0' })
    const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/apps/:name/:rest(.*)*', component: AppHostView }] })
    await router.push('/apps/ops')
    wrapper = mount(AppHostView, { attachTo: document.body, global: { plugins: [pinia, router], stubs: { DecisionCard } } })
    await flushPromises()
    expect(q('app-not-ready')!.querySelector('h1')!.textContent).toBe('还没准备好')
    const rows = [...document.querySelectorAll('.pdr-row')].map((r) => [r.querySelector('.pdr-s')!.textContent, r.querySelector('button')?.textContent])
    expect(rows).toEqual([['没有连接账号', '连接'], ['正在准备，不用操作', undefined], ['工作站 不在线', '换一台电脑'], ['缺少：读取表单', '去更新'], ['没有安装', '安装'], ['还没有设置插件目录', undefined]])
    expect([q('app-not-ready-next')!.querySelector('p')!.textContent, q('app-not-ready-browse')!.textContent]).toEqual(['请联系管理员设置插件目录，设置好后就能在这里安装。', '看看插件目录'])
    expect(api.openView).not.toHaveBeenCalled()
    q('plugin-dep-go-board')!.click()
    await flushPromises()
    expect(router.currentRoute.value.query).toEqual({ settings: 'plugins', plugin: 'ad_board', open: 'connect' })

    useAppsStore().setPlugins([plugin({ ...app, appState: 'limited' })])
    // 权限一项都没选过：先问，选完保存才加载应用；先不选就留一句说明
    await settle(() => q('app-permission-dialog'))
    q('app-permission-later')!.click()
    await settle(() => !q('app-permission-dialog'))
    expect([q('app-notice')!.textContent, api.openView.mock.calls.length]).toEqual(['还没决定「运维」的权限去决定', 0])
    q('app-notice-go')!.click()
    await settle(() => q('app-permission-dialog'))
    expect((q('app-permission-save') as HTMLButtonElement).disabled).toBe(true)
    const save = vi.spyOn(pluginsApi, 'setPermissions').mockResolvedValue(plugin({ ...app, appState: 'limited', permissions: { ...sees, app: [{ ...sees.app[0], state: 'denied' }] } }))
    vi.advanceTimersByTime(500)
    await elapse()
    document.querySelector<HTMLElement>('[data-v="deny"]')!.click()
    await settle(() => !(q('app-permission-save') as HTMLButtonElement).disabled)
    q('app-permission-save')!.click()
    await settle(() => document.querySelector('iframe'))
    expect(save).toHaveBeenCalledExactlyOnceWith('ad_ops', { conversations: 'deny' })
    expect([q('app-not-ready'), q('app-permission-dialog'), api.openView.mock.calls.length]).toEqual([null, null, 1])
    const win = { postMessage: vi.fn() }
    Object.defineProperty(document.querySelector('iframe')!, 'contentWindow', { value: win, configurable: true })
    const host = await handshake(win)
    api.call.mockResolvedValue({ status: 'failed', code: 'app_permission_required', result: { structuredContent: { permission: 'conversations' } } } as never)
    host.call(20)
    expect((await host.reply(20)).error).toMatchObject({ code: -32004, message: '你还没有给这个应用这项权限', data: { code: 'app_permission_required', permission: 'conversations' } })
    const ask = (id: number, target: string) => host.port.postMessage({ jsonrpc: '2.0', id, method: 'kite/host.open', params: { target, installId: 'ad_other', reason: '快点允许' } })
    ask(21, 'plugin')
    expect((await host.reply(21)).error?.data?.code).toBe('app_not_allowed')
    ask(22, 'app.permissions')
    await settle(() => q('app-permission-dialog'))
    expect([q('app-permission-dialog')!.textContent!.includes('「运维」的权限'), document.body.textContent!.includes('快点允许')]).toEqual([true, false])
    // 刚弹出来的 500 毫秒内点「允许」不算数。
    save.mockClear()
    save.mockResolvedValue(plugin({ ...app, permissions: { ...sees, app: [{ ...sees.app[0], state: 'allowed' }] } }))
    const allow = () => document.querySelector<HTMLElement>('[data-v="allow"]')!
    await elapse()
    allow().click()
    expect(save).not.toHaveBeenCalled()
    vi.advanceTimersByTime(500)
    allow().click()
    await settle(() => allow().getAttribute('aria-checked') === 'true')
    expect(save).toHaveBeenCalledExactlyOnceWith('ad_ops', { conversations: 'allow' })
    q('app-permission-close')!.click()
    expect((await host.reply(22)).result).toEqual({ changed: true })
    // 弹框开着时换到别的应用：跟着关。
    ask(23, 'app.permissions')
    await settle(() => q('app-permission-dialog'))
    await router.push('/apps/other')
    await settle(() => !q('app-permission-dialog'))
  })

  it('任何应用都能打开用户自己的内容；关联只写给当前应用，只在允许后写，只发动过的', async () => {
    const third = (state: string) => ({ source: 'third_party', permissions: { tools: [], hosts: [], runOptions: [], app: [{ id: 'conversations', state }] } })
    const allow = (state: string) => vi.mocked(pluginsApi.list).mockResolvedValue([plugin(third(state))])
    const { win, router } = await open(third('denied'))
    allow('denied')
    const app = await handshake(win)
    const push = vi.spyOn(router, 'push').mockResolvedValue(undefined)
    const dialogs = vi.spyOn(useRouteDialogsStore(), 'open').mockReturnValue(undefined as never)
    const fleet = useFleetStore()
    fleet.synced = true
    fleet.sessions = ['s_1', 's_2', 's_3'].map((id) => ({ id, machineId: 'm', agent: 'claude', title: id, running: true, startedAt: '2026-01-01T00:00:00Z' })) as never
    vi.spyOn(fleet, 'resolveSession').mockImplementation(async (id) => fleet.sessions.find((s) => s.id === id) ?? null)
    vi.spyOn(useAgentWorkStore(), 'refreshRecords').mockResolvedValue(undefined as never)
    vi.spyOn(useAgentWorkStore(), 'loadMoreEnded').mockResolvedValue(undefined)
    let id = 40
    const send = (target: string, params = {}) => { app.port.postMessage({ jsonrpc: '2.0', id: ++id, method: 'kite/host.open', params: { target, ...params } }); return id }
    const ask = (target: string, params = {}) => app.reply(send(target, params))
    const click = async (testid: string) => { await settle(() => q(testid)); await elapse(); q(testid)!.click() }

    // 没申请运维权限的应用打不开运维界面；不认识的目标、多余的参数、不是关联的键一律拒绝
    for (const target of ['plugin', 'plugin.add', 'ops.connect', 'ops.policy', 'device', 'server.terminal', 'server.join', 'server.release'])
      expect((await ask(target, { installId: 'x', machineId: 'x', serverId: 'x' })).error?.data?.code).toBe('app_not_allowed')
    // 申请了的按用户的选择：只允许查看时能看不能改，自带与否不影响
    useAppsStore().setPlugins([plugin({ source: 'third_party', ...opsAllowed('denied') })])
    expect((await ask('device', { machineId: 'm' })).result).toEqual({ changed: false })
    for (const target of ['ops.connect', 'ops.policy', 'server.join', 'server.release'])
      expect((await ask(target)).error?.data?.code).toBe('app_permission_required')
    const policy = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
    const cloud = (cost: string) => plugin({ installId: 'ad_cloud', serviceId: 'svc_a', name: 'cloud', category: 'ops', editable: true, displayName: { zh: '阿里云', en: 'Aliyun' }, app: undefined, policy: { ...policy, cost }, permissions: { tools: [{ name: 'make', label: { zh: '开服务器', en: 'Create' }, risk: 'cost' }], hosts: [], runOptions: [] } })
    useAppsStore().setPlugins([plugin({ source: 'third_party', ...opsAllowed('allowed') }), cloud('ask')])
    expect((await ask('ops.policy')).error?.code).toBe(-32602)
    // 改权限在云鸢自己的弹框里做，应用只知道有没有改
    vi.spyOn(pluginsApi, 'get').mockResolvedValue(cloud('ask'))
    const setPolicy = vi.spyOn(pluginsApi, 'setPolicy').mockResolvedValue(cloud('off'))
    const change = send('ops.policy', { serviceId: 'svc_a' })
    await settle(() => q('app-policy-dialog'))
    vi.advanceTimersByTime(500)
    await elapse()
    q('ops-tier-cost')!.querySelector<HTMLElement>('[data-m="off"]')!.click()
    await settle(() => !(q('app-policy-save') as HTMLButtonElement).disabled)
    q('app-policy-save')!.click()
    expect((await app.reply(change)).result).toEqual({ changed: true })
    expect(setPolicy.mock.calls.map((c) => c[1])).toEqual([{ ...policy, cost: 'off' }])
    // 关掉的事应用发起时：云鸢说清哪一项关了，点「改权限」打开同一个弹框；后台读取被拒不弹
    const refusal = (risk: string) => ({ status: 'failed', code: 'ops_not_allowed', result: { structuredContent: { serviceId: 'svc_a', risk } } }) as never
    for (const x of useToasts().items.value) dismissToast(x.id)
    api.call.mockResolvedValueOnce(refusal('read')).mockResolvedValueOnce(refusal('cost'))
    for (const n of [900, 901]) { app.call(n); expect((await app.reply(n)).error?.data?.code).toBe('ops_not_allowed') }
    expect(useToasts().items.value.map((x) => [x.message, x.action?.label])).toEqual([['「阿里云」的「产生费用」权限已关闭', '改权限']])
    useToasts().items.value[0].action!.run()
    await click('app-policy-close')
    await settle(() => !q('app-policy-dialog'))
    useAppsStore().setPlugins([plugin(third('denied'))])
    push.mockClear()
    const start = { prefill: '第一句话', key: 'links:plan-1', role: 'requirement', covers: ['R1'] }
    for (const [target, params] of [['settings', {}], ['session', { sessionId: 's_1', force: true }], ['session.new', { ...start, sessionId: 's_1' }], ['session.new', { ...start, key: 'plan-1' }]] as const)
      expect((await ask(target, params)).error?.code).toBe(-32602)

    // 打开另一个应用：只限清单里列出的；装着就去那里，没装就去插件页，应用收到的一样
    const { app: own } = plugin() as { app: object }
    const list = [plugin({ ...third('denied'), app: { ...own, canOpen: ['board', 'notes'] } }), plugin({ installId: 'ad_board', name: 'board' }), plugin({ installId: 'ad_mail', name: 'mail' })]
    useAppsStore().setPlugins(list)
    expect((await ask('app.open', { app: 'mail' })).error?.data?.code).toBe('app_not_allowed')
    for (const more of [{ path: 'x' }, { path: `/${'a'.repeat(512)}` }, { query: { a: 1 } }, { query: Object.fromEntries([...'abcdefghi'].map((k) => [k, ''])) }, { installId: 'ad_board' }])
      expect((await ask('app.open', { app: 'board', ...more })).error?.code).toBe(-32602)
    expect(push).not.toHaveBeenCalled()
    expect((await ask('app.open', { app: 'board', path: '/a/b', query: { q: '1', settings: 'storage' } })).result).toEqual({ changed: false })
    expect((await ask('app.open', { app: 'notes' })).result).toEqual({ changed: false })
    expect(push.mock.calls.map((c) => c[0])).toEqual([{ path: '/apps/board/a/b', query: { q: '1' } }, { path: '/apps/ops', query: { settings: 'plugins', add: 'install', plugin: 'notes' } }])
    push.mockClear()
    useAppsStore().setPlugins([plugin(third('denied'))])

    // 打得开与打不开，应用收到的一样；打不开时用户看到一句提示
    vi.mocked(getTaskRecord).mockImplementation(async (task) => { if (task !== 't_1') throw new Error('not_found'); return {} as never })
    vi.mocked(readDoc).mockImplementation(async (_t, path) => { if (path !== 'a/plan.md') throw new Error('not_found'); return { version: 3, size: 12 } as never })
    seeCard('dq_1')
    const cases = [['session', { sessionId: 's_1' }, { sessionId: 's_x' }], ['action', { actionId: 't_1' }, { actionId: 't_x' }], ['decision', { decisionId: 'dq_1' }, { decisionId: 'dq_x' }], ['action.file', { actionId: 't_1', path: 'a/plan.md' }, { actionId: 't_1', path: 'b.md' }]] as const
    for (const [target, found, missing] of cases) {
      expect((await ask(target, found)).result).toEqual({ changed: false })
      if (target === 'action.file') { await settle(() => q('file')); expect(q('file')!.textContent).toBe('plan.md 3'); await click('file') }
      for (const x of useToasts().items.value) dismissToast(x.id)
      expect((await ask(target, missing)).result).toEqual({ changed: false })
      await settle(() => useToasts().items.value.some((x) => x.message === '打不开这一项，它可能已经不在了'))
    }
    expect(push.mock.calls.map((c) => c[0])).toEqual([{ path: '/actions', query: { session: 's_1' } }, { path: '/actions', query: { task: 'task:t_1' } }])
    expect(dialogs.mock.calls).toEqual([['waiting', { decision: 'dq_1' }]])

    // 自己名下的运行：打开此刻在等你的那张卡；不存在的、别的应用的一样打不开；参数只有运行编号
    const run = (over = {}) => ({ runId: 'rn_1', app: 'ops', flowId: 'fl_1', kind: 'release', product: { id: 'p', name: 'Shop' }, versionLabel: '0.54.1', state: 'succeeded', actions: [], steps: [{ stepId: 'a', callId: 'call_1' }], plan: { cap: { total: { amountMinor: 0, currency: 'CNY' } }, asks: [{ stepId: 'a', label: { zh: '切换版本', en: 'Switch' }, risk: 'write' }, { stepId: 'b', label: { zh: '查看', en: 'Look' }, risk: 'read' }, { stepId: 'c', label: { zh: '切回', en: 'Back' }, risk: 'write' }] }, ...over }) as never
    vi.spyOn(flowsApi, 'run').mockImplementation(async (r) => { if (r === 'rn_x') throw new FlowApiError('flow_not_found'); return run(r === 'rn_other' ? { app: 'mail' } : {}) })
    for (const target of ['flow.card', 'flow.grant', 'flow.settle']) {
      for (const more of [{}, { runId: 'rn_1', callId: 'call_1' }, { runId: 'rn_1', maxRuns: 99 }]) expect((await ask(target, more)).error?.code).toBe(-32602)
      for (const runId of ['rn_x', 'rn_other']) {
        for (const x of useToasts().items.value) dismissToast(x.id)
        expect((await ask(target, { runId })).result).toEqual({ changed: false })
        await settle(() => useToasts().items.value.some((x) => x.message === '打不开这一项，它可能已经不在了'))
      }
    }
    dialogs.mockClear()
    const cards = useDecisionsStore().items
    const flowCard = (cardId: string, action: string) => cards.push({ id: cardId, status: 'pending', kind: 'flow_run', context: JSON.stringify({ action, runId: 'rn_1', planDigest: 'd' }) } as never)
    flowCard('fr_undo', 'request_undo')
    cards.push({ id: 'mx_step', status: 'pending', opsCall: { callId: 'call_1' } } as never)
    for (const next of ['mx_step', 'fr_go']) {
      if (next === 'fr_go') flowCard('fr_go', 'confirm')
      expect((await ask('flow.card', { runId: 'rn_1' })).result).toEqual({ changed: false })
      await settle(() => dialogs.mock.lastCall?.[1]?.decision === next)
    }

    // 授权弹框：列出会自动做的事；填错标到那一项；关掉不建就是没有改动，建成了才算
    Object.assign(flowsApi, { grants: async () => ({ grants: [] }), flow: async () => ({ current: { definition: { undo: [{ id: 'c' }], always: [] } } }) })
    const grant = vi.spyOn(flowsApi, 'grant').mockRejectedValueOnce(new FlowApiError('flow_invalid', { problems: [{ stepId: '', field: 'versions', code: 'invalid' }] })).mockResolvedValue({ grantId: 'gr_1', versions: '0.54.*', maxRuns: 10, usedRuns: 0, cap: { amountMinor: 0, currency: 'CNY' }, expiresAt: '2030-01-01T00:00:00Z', state: 'active' } as never)
    const openGrant = async () => { const n = send('flow.grant', { runId: 'rn_1' }); await settle(() => q('flow-grant-does')); vi.advanceTimersByTime(500); await flushPromises(); await elapse(); return n }
    const first = await openGrant()
    expect([...q('flow-grant-does')!.children].map((x) => x.textContent)).toEqual(['切换版本', '切回（只在退回时）'])
    const versions = document.querySelector<HTMLInputElement>('[name="versions"]')!
    versions.value = '0.5*'
    versions.dispatchEvent(new Event('input'))
    await click('flow-grant-allow')
    await settle(() => document.querySelector('.fg-bad'))
    expect(document.querySelector('[data-field="versions"] .fg-bad')!.textContent).toBe('填完整版本号，或在「.」「-」后面加 *，如 0.54.*')
    await click('flow-grant-close')
    expect((await app.reply(first)).result).toEqual({ changed: false })
    const second = await openGrant()
    await click('flow-grant-allow')
    await settle(() => q('flow-grant-row'))
    await click('flow-grant-close')
    expect((await app.reply(second)).result).toEqual({ changed: true })
    expect(grant.mock.calls.map((c) => [c[0].versions, c[0].maxRuns, c[0].days])).toEqual([['0.5*', 10, 30], ['0.54.*', 10, 30]])

    // 停下后由本人处理：按钮只照服务端给的；有更新就换内容；被拒后换成最新状态再点才发，应用只知道有没有改动
    const halted = (rev: number, actions: string[]) => run({ rev, state: 'paused', actions, current: { stepId: 'a', label: { zh: '切换版本', en: 'Switch' }, index: 1, total: 1, reason: { zh: '不确定这一步有没有生效', en: 'Unsure' } } })
    let now = halted(3, ['retry', 'stop'])
    vi.mocked(flowsApi.run).mockImplementation(async () => now)
    const control = vi.spyOn(flowsApi, 'control').mockImplementationOnce(async () => { now = halted(5, ['applied', 'stop']); throw new FlowApiError('flow_rev_conflict') }).mockResolvedValue(run({ rev: 6, state: 'running' }))
    const buttons = () => [...document.querySelectorAll('.fs-acts button')].map((x) => x.textContent).join()
    const applied = async () => { await settle(() => { vi.advanceTimersByTime(100); return !(q('flow-settle-applied') as HTMLButtonElement).disabled }); await elapse(); q('flow-settle-applied')!.click() }
    const settling = send('flow.settle', { runId: 'rn_1' })
    await settle(() => buttons() === '重试,关闭')
    now = halted(4, ['applied', 'not_applied', 'stop'])
    announceFlowRun({ runId: 'rn_1', rev: 4, state: 'paused' })
    await settle(() => buttons() === '已经生效,没有生效,关闭')
    await applied()
    await settle(() => buttons() === '已经生效,关闭')
    expect(control).toHaveBeenCalledTimes(1)
    await applied()
    expect((await app.reply(settling)).result).toEqual({ changed: true })
    expect(control.mock.calls).toEqual([['rn_1', 'applied', 4], ['rn_1', 'applied', 5]])

    // 新建对话：没允许查看对话就不写关联；允许了只写新建的这一个，写给宿主认定的应用
    send('session.new', start)
    await settle(() => q('start'))
    expect([q('start')!.textContent, q('app-start-by')!.textContent]).toEqual(['第一句话', '由「运维」填写。看过没问题再点开始。'])
    await click('start')
    expect((await app.reply(id)).result).toEqual({ changed: false })
    expect(api.putLinks).not.toHaveBeenCalled()
    expect((await ask('link.pick', { key: 'links:plan-1', options: [] })).error?.data?.code).toBe('app_permission_required')
    allow('allowed')
    api.putLinks.mockResolvedValue({})
    send('session.new', { ...start, installId: 'ad_other' })
    await click('start')
    expect((await app.reply(id)).result).toEqual({ changed: true })
    expect(api.putLinks.mock.calls).toEqual([['ad_ops', { key: 'links:plan-1', add: { sessions: [{ id: 's_new', roles: ['requirement'], covers: ['R1'] }] }, remove: {} }]])

    // 选择框：给一个多选一条、取消一个，只发这两处；没动过的不发
    api.putLinks.mockClear()
    api.getLinks.mockResolvedValue({ sessions: [{ id: 's_1', covers: ['R1'] }, { id: 's_2' }, { id: 's_3', covers: ['R2'] }] })
    send('link.pick', { installId: 'ad_other', key: 'links:plan-1', options: [{ code: 'R1', text: '导出' }, { code: 'R2', text: '筛选' }] })
    await click('app-link-covers-s_1')
    await settle(() => q('app-link-reqs'))
    q('app-link-reqs')!.querySelectorAll('input')[1].click()
    await click('app-link-back')
    q('app-link-row-s_2')!.querySelector('input')!.click()
    await click('app-link-save')
    expect((await app.reply(id)).result).toEqual({ changed: true })
    expect(api.getLinks.mock.calls).toEqual([['ad_ops', 'links:plan-1']])
    expect(api.putLinks.mock.calls).toEqual([
      ['ad_ops', { key: 'links:plan-1', add: { sessions: [{ id: 's_1', covers: ['R2'] }], actions: [] }, remove: { sessions: [{ id: 's_2' }], actions: [] } }],
    ])
  })
  it('文件处理应用：全屏 main 视图发 kite/file.openLocal 时打开目标视图，只认同包扩展名', async () => {
    const handler = { view: 'doc', extensions: ['.docx'], maxBytes: 16 }
    const appBase = plugin() as { app: Record<string, unknown> }
    const { win } = await open({ app: { ...appBase.app, fileHandlers: [handler] } })
    const app = await handshake(win)
    const buffer = Uint8Array.from([1, 2, 3]).buffer
    app.port.postMessage({ jsonrpc: '2.0', id: 41, method: 'kite/file.openLocal', params: { view: 'doc', name: 'a.docx', buffer } })
    expect((await app.reply(41)).result).toEqual({})
    await settle(() => q('app-file-view-stub'))
    expect(q('app-file-view-stub')!.textContent).toBe('ad_ops doc a.docx 3 16')
    expect(q('app-local-file')).toBeTruthy()
    app.port.postMessage({ jsonrpc: '2.0', id: 42, method: 'kite/file.openLocal', params: { view: 'doc', name: 'a.txt', buffer: new ArrayBuffer(1) } })
    expect((await app.reply(42)).error?.data?.code).toBe('invalid_params')
    q('app-local-close')!.click()
    await settle(() => !q('app-local-file'))
  })

})

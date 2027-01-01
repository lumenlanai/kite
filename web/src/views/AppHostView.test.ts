import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, nextTick, type PropType } from 'vue'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import AppHostView from './AppHostView.vue'
import { limitFrames } from '../apps/frameLimit'
import { announceAppEvent, announceFlowRun } from '../apps/flowRuns'
import { startContainer, stopContainer } from '../api/containers'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { locale, t } from '../i18n'
import { useContainersStore } from '../stores/containers'
import { useWebCapsStore } from '../stores/webCaps'
import { appsApi } from '../api/apps'
import { answerDecision } from '../api/decisions'
import { FlowApiError, flowsApi } from '../api/flows'
import { OpsApiError, opsApi } from '../api/ops'
import { pluginsApi } from '../api/plugins'
import { readDoc } from '../api/actionDossier'
import { getTaskRecord } from '../api/tasks'
import { useAppsStore } from '../stores/apps'
import { useAgentWorkStore } from '../stores/agentWork'
import { useDecisionsStore } from '../stores/decisions'
import { useFleetStore } from '../stores/fleet'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { dismissToast, useToasts } from '../composables/useToast'

vi.mock('../api/apps', async (orig) => ({
  ...(await orig<typeof import('../api/apps')>()),
  appsApi: { openView: vi.fn(), call: vi.fn(), getCall: vi.fn(), getState: vi.fn(), putState: vi.fn(), getLinks: vi.fn(), putLinks: vi.fn() },
}))
vi.mock('../apps/frameLimit', () => ({ limitFrames: vi.fn(async () => true) }))
vi.mock('../api/plugins', async (orig) => { const m = await orig<typeof import('../api/plugins')>(); return { ...m, pluginsApi: { ...m.pluginsApi, list: vi.fn(), catalog: vi.fn() } } })
vi.mock('../api/actionDossier', async (orig) => ({ ...(await orig<typeof import('../api/actionDossier')>()), readDoc: vi.fn() }))
vi.mock('../api/tasks', async (orig) => ({ ...(await orig<typeof import('../api/tasks')>()), getTaskRecord: vi.fn() }))

vi.mock('../api/containers', async (orig) => ({ ...(await orig<typeof import('../api/containers')>()), listContainers: vi.fn(async () => []), startContainer: vi.fn(), stopContainer: vi.fn() }))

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
const DecisionCard = defineComponent({ props: { decision: { type: Object as PropType<{ id: string }>, required: true } }, setup: (p) => ({ approve: () => useDecisionsStore().answer(p.decision.id, '同意') }), template: '<button data-testid="dc-approve" @click="approve">同意</button>' })
const NewWorkComposer = defineComponent({ props: ['prefill'], emits: ['started'], template: '<button data-testid="start" @click="$emit(\'started\', \'s_new\')">{{ prefill }}</button>' })
const FilePreviewModal = defineComponent({ props: ['name', 'actionFile'], emits: ['close'], template: '<button data-testid="file" @click="$emit(\'close\')">{{ name }} {{ actionFile.version }}</button>' })
const AppFileViewStub = defineComponent({ props: ['installId', 'view', 'name', 'bytes', 'maxBytes'], emits: ['failed'], template: '<div data-testid="app-file-view-stub">{{ installId }} {{ view }} {{ name }} {{ bytes.length }} {{ maxBytes }}</div>' })
const settle = async (cond: () => unknown) => {
  const t0 = performance.now()
  while (!cond() && performance.now() - t0 < 3000) await new Promise<void>((r) => setImmediate(r))
  expect(cond()).toBeTruthy()
}
const elapse = async () => { const t0 = Date.now(); while (Date.now() - t0 < 2) await new Promise<void>((r) => setImmediate(r)) }
const arm = async () => {
  await settle(() => { vi.advanceTimersByTime(100); return document.querySelector('.ac-card')?.getAttribute('data-armed') === 'true' })
  await elapse()
}
const q = (id: string) => document.querySelector(`[data-testid="${id}"]`) as HTMLElement | null

let pinia: Pinia
let wrapper: VueWrapper | undefined
let ports: MessagePort[] = []

async function open(over: Record<string, unknown> = {}, at = '/apps/ops', stubs: Record<string, typeof DecisionCard> = { DecisionCard }) {
  useAppsStore().setPlugins([plugin(over)])
  api.openView.mockResolvedValue({ url: '/v1/apps/views/t1', expiresAt: '', sha256: '', version: String(over.version ?? '1.0.0') })
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/apps/:name/:rest(.*)*', component: AppHostView }] })
  await router.push(at)
  wrapper = mount(AppHostView, { attachTo: document.body, global: { plugins: [pinia, router], stubs: { ...stubs, NewWorkComposer, FilePreviewModal, AppFileView: AppFileViewStub } } })
  await flushPromises()
  const frame = document.querySelector('iframe') as HTMLIFrameElement
  const win = { postMessage: vi.fn() }
  Object.defineProperty(frame, 'contentWindow', { value: win, configurable: true })
  return { frame, win, router }
}
const fromWindow = (source: unknown, data: Rpc) => window.dispatchEvent(new MessageEvent('message', { data: { jsonrpc: '2.0', ...data }, source: source as MessageEventSource }))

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
    // 算不准费用没开机：自带的运维应用自己说，确认卡不再弹；旧版、别的应用、点了「稍后」、别的原因都照弹。
    for (const [source, version, code, later, shown] of [['builtin', '1.1.4', 'server_billing_unknown', false, false], ['builtin', '1.1.3', 'server_billing_unknown', false, true], ['third_party', '1.1.4', 'server_billing_unknown', false, true], ['builtin', '1.1.4', 'server_billing_unknown', true, true], ['builtin', '1.1.4', 'mcp_upstream_timeout', false, true]] as const) {
      const opsCall = { callId: 'c1', status: 'failed', code, tool: 'start_server', kind: 'call', risk: 'cost', who: { kind: 'app', name: 'ops' } } as never
      wrapper!.unmount()
      for (const x of useToasts().items.value) dismissToast(x.id)
      api.getCall.mockResolvedValue({ status: 'failed', code })
      vi.spyOn(opsApi, 'confirm').mockImplementation(async () => { if (later) q('app-confirm-later')!.click(); throw new OpsApiError(code, 409, '', opsCall) })
      const next = await handshake((await open({ source, version }, '/apps/ops', {})).win)
      useDecisionsStore().items.splice(0, 9, { id: 'mx_1', kind: 'ops_call', status: 'pending', question: '', asker: { kind: 'product', name: 'Ops' }, createdAt: '', opsCall } as never)
      next.call(20)
      await arm()
      q('ops-call-approve')!.click()
      expect([(await next.reply(20)).error?.code === -32002, useToasts().items.value.map((x) => x.message)]).toEqual([later, shown ? [code === 'server_billing_unknown' ? t('ops.err.startBillingUnknown') : '没有执行成功：对方没有及时回应，请稍后再试'] : []])
    }
  }, 15_000)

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
    const detail = { source: 'plugin' as const, message: '第二条不能这样写', field: 'items[1]' }
    api.call.mockResolvedValue({ status: 'failed', code: 'invalid_params', detail })
    app.call(7)
    expect((await app.reply(7)).error).toMatchObject({ code: -32008, data: { toolCode: 'invalid_params', detail } })
    const references = [{ kind: 'action', id: 'tk_1', name: '登录改版' }]
    const candidates = [{ id: 'r1', seq: 1, oneLine: '一条' }]
    api.call.mockResolvedValue({ status: 'failed', code: 'tier_in_use', result: { isError: true, structuredContent: { code: 'tier_in_use', references, candidates, current: { revision: 2 } } } })
    app.call(8)
    expect((await app.reply(8)).error).toMatchObject({ data: { toolCode: 'tier_in_use', references, candidates, current: { revision: 2 } } })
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
    await router.push('/apps/ops/nodes?settings=plugins&plugin=p1&q=y')
    await settle(() => {
      vi.advanceTimersByTime(60)
      return app.inbox.some((m) => m.method === 'ui/notifications/host-context-changed' && (m.params?.['com.lumenlan.kite/route'] as { query: Record<string, string> }).query.q === 'y')
    })
    const pushed = app.inbox.filter((m) => m.method === 'ui/notifications/host-context-changed')
    const changed = pushed[pushed.length - 1]
    expect((changed.params!['com.lumenlan.kite/route'] as { query: unknown }).query).toEqual({ q: 'y' })
    for (const id of ['ad_else', 'ad_ops']) announceFlowRun({ runId: id, rev: 2, state: 'paused', installs: [id] })
    announceFlowRun({ runId: 'ad_ops', rev: 1, state: 'running', installs: ['ad_ops'] }) // 晚到的旧版本
    await settle(() => { vi.advanceTimersByTime(60); return app.inbox.some((m) => m.params?.runs) })
    expect(app.inbox.filter((m) => m.params?.runs).pop()!.params!.runs).toEqual([{ runId: 'ad_ops', rev: 2, state: 'paused' }])
    frame.dispatchEvent(new Event('load'))
    await flushPromises()
    app.call(6)
    await new Promise<void>((r) => setImmediate(r))
    await new Promise<void>((r) => setImmediate(r))
    expect(app.inbox.some((m) => m.id === 6)).toBe(false)
    expect(api.call).toHaveBeenCalledTimes(3)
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

    for (const target of ['plugin', 'plugin.add', 'ops.connect', 'ops.policy', 'device', 'server.terminal', 'server.join', 'server.release'])
      expect((await ask(target, { installId: 'x', machineId: 'x', serverId: 'x' })).error?.data?.code).toBe('app_not_allowed')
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
  it('文件处理应用：全屏 main 视图发 kite/file.openLocal 时按 (view, ext) 打开目标视图，永久失败隐藏重试', async () => {
    const handlers = [{ view: 'doc', extensions: ['.docx'], maxBytes: 16 }, { view: 'doc', extensions: ['.pptx'], maxBytes: 32 }]
    const appBase = plugin() as { app: Record<string, unknown> }
    const { win } = await open({ app: { ...appBase.app, fileHandlers: handlers } })
    const app = await handshake(win)
    const buffer = Uint8Array.from([1, 2, 3]).buffer
    app.port.postMessage({ jsonrpc: '2.0', id: 41, method: 'kite/file.openLocal', params: { view: 'doc', name: 'a.pptx', buffer } })
    expect((await app.reply(41)).result).toEqual({})
    await settle(() => q('app-file-view-stub'))
    expect(q('app-file-view-stub')!.textContent).toBe('ad_ops doc a.pptx 3 32')
    wrapper!.findComponent(AppFileViewStub).vm.$emit('failed', 'ooxml_encrypted')
    await settle(() => q('app-local-error'))
    expect(q('app-local-retry')).toBeNull()
    app.port.postMessage({ jsonrpc: '2.0', id: 42, method: 'kite/file.openLocal', params: { view: 'doc', name: 'a.txt', buffer: new ArrayBuffer(1) } })
    expect((await app.reply(42)).error?.data?.code).toBe('invalid_params')
    q('app-local-close')!.click()
    await settle(() => !q('app-local-file'))
  })

})

// 每张应用卡的标题，逐条写死。
const TITLES: [string, string, string, string][] = [
  ['app_action', 'container_create', '想新建云电脑「甲」，同意吗？', 'Wants to create cloud computer "甲". Allow it?'],
  ['app_action', 'container_start', '想给云电脑「甲」开机，同意吗？', 'Wants to start cloud computer "甲". Allow it?'],
  ['app_action', 'container_stop', '想保存并关闭云电脑「甲」，同意吗？', 'Wants to save and shut down cloud computer "甲". Allow it?'],
  ['app_action', 'container_restart', '想保存并重启云电脑「甲」，同意吗？', 'Wants to save and restart cloud computer "甲". Allow it?'],
  ['app_action', 'container_remove', '想删除云电脑「甲」，同意吗？', 'Wants to delete cloud computer "甲". Allow it?'],
  ['app_action', 'container_rename', '想给云电脑「甲」改名，同意吗？', 'Wants to rename cloud computer "甲". Allow it?'],
  ['app_action', 'container_export', '想导出云电脑「甲」的文件，同意吗？', 'Wants to export the files in cloud computer "甲". Allow it?'],
  ['app_action', 'container_restore', '想恢复已归档的云电脑「甲」，同意吗？', 'Wants to restore cloud computer "甲" from the archive. Allow it?'],
  ['app_action', 'debug_renew', '想延长调试页「甲」，同意吗？', 'Wants to extend debug page "甲". Allow it?'],
  ['app_action', 'debug_close', '想关闭调试页「甲」，同意吗？', 'Wants to close debug page "甲". Allow it?'],
  ['app_action', 'debug_dismiss', '想忽略调试页「甲」，同意吗？', 'Wants to dismiss debug page "甲". Allow it?'],
  ['app_action', 'dispatch_policy', '想修改派活分档，同意吗？', 'Wants to change task tiers. Allow it?'],
  ['app_action', 'rule_write', '想新建守则，同意吗？', 'Wants to create a rule. Allow it?'],
  ['app_action', 'rule_update', '想修改守则，同意吗？', 'Wants to change a rule. Allow it?'],
  ['app_action', 'rule_merge', '想合并守则，同意吗？', 'Wants to merge rules. Allow it?'],
  ['app_action', 'rule_retire', '想退役守则，同意吗？', 'Wants to retire a rule. Allow it?'],
  ['app_action', 'rule_restore', '想恢复守则，同意吗？', 'Wants to restore a rule. Allow it?'],
  ['app_action', 'action_draft', '想新建一个会话，同意吗？', 'Wants to create a session. Allow it?'],
  ['app_action', 'action_rename', '想给会话「甲」改名，同意吗？', 'Wants to rename session "甲". Allow it?'],
  ['app_action', 'todo_state', '想修改会话「甲」里的一条待办，同意吗？', 'Wants to change a to-do in session "甲". Allow it?'],
  ['app_action', 'todo_reply', '想回复会话「甲」里的一条待办，同意吗？', 'Wants to reply to a to-do in session "甲". Allow it?'],
  ['app_action', 'dependency_add', '想给会话「甲」加上一项前置，同意吗？', 'Wants to add a dependency to session "甲". Allow it?'],
  ['app_action', 'dependency_remove', '想给会话「甲」去掉一项前置，同意吗？', 'Wants to remove a dependency from session "甲". Allow it?'],
  ['app_action', 'action_update', '想修改会话「甲」的说明，同意吗？', 'Wants to change the description of session "甲". Allow it?'],
  ['app_action', 'action_limits', '想修改会话「甲」的设置，同意吗？', 'Wants to change the settings of session "甲". Allow it?'],
  ['app_action', 'file_put', '想写入会话「甲」的文件，同意吗？', 'Wants to write files in session "甲". Allow it?'],
  ['app_action', 'file_restore', '想恢复会话「甲」的文件，同意吗？', 'Wants to restore files in session "甲". Allow it?'],
  ['dossier_change', 'doc', '想更新会话「甲」里已定稿的文件，同意吗？', 'Wants to update a finalized file in session "甲". Allow it?'],
  ['dossier_change', 'finalize', '想把会话「甲」里的这些文件定稿，同意吗？', 'Wants to finalize these files in session "甲". Allow it?'],
]

describe('应用宿主：事件、确认层、落地页、开机', () => {
  const approval = (id: string, a: Record<string, unknown>) => ({
    id, kind: 'ask', status: 'pending', question: '服务端写的问题原文', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'], createdAt: '2026-12-30T00:00:00Z',
    asker: { kind: 'session', name: '运维' }, approval: { actionId: '', running: 0, max: 0, facts: [], app: { title: '运维', thirdParty: false }, ...a },
  }) as never
  const text = (id: string) => q(id)?.textContent?.trim() ?? null
  const perm = (...ids: string[]) => ({ permissions: { tools: [], hosts: [], runOptions: [], app: ids.map((id) => ({ id, state: 'allowed' })) } })
  const contexts = (inbox: Rpc[]) => inbox.filter((m) => m.method === 'ui/notifications/host-context-changed').map((m) => m.params!)
  const send = (app: { port: MessagePort }, id: number, target: string, params: Record<string, unknown> = {}) => app.port.postMessage({ jsonrpc: '2.0', id, method: 'kite/host.open', params: { target, ...params } })
  afterEach(() => { locale.value = 'zh'; installPluginHooks([]); for (const it of [...useToasts().items.value]) dismissToast(it.id) })

  it('事件只转给名单里的应用，编号随下发清空、多于 20 个就全部重读；断线重连后五类各加一', async () => {
    const { win } = await open()
    const app = await handshake(win)
    await settle(() => q('app-frame') && !document.querySelector('.ah-loading'))
    const next = async () => {
      const had = contexts(app.inbox).length
      await settle(() => { vi.advanceTimersByTime(60); return contexts(app.inbox).length > had })
      return contexts(app.inbox).pop()!.changes
    }
    announceAppEvent({ topic: 'debug', id: 'other', installs: ['ad_else'] })
    announceAppEvent({ topic: 'debug', id: 't1', installs: ['ad_ops'] })
    announceAppEvent({ topic: 'debug', id: 't2', installs: ['ad_else', 'ad_ops'] })
    expect(await next()).toEqual({ debug: { n: 2, ids: ['t1', 't2'] } })
    for (let i = 0; i < 21; i++) announceAppEvent({ topic: 'action', id: `a${i}`, installs: ['ad_ops'] })
    expect(await next()).toEqual({ debug: { n: 2, ids: [] }, action: { n: 21, ids: [] } })
    announceAppEvent({ topic: 'debug', id: 't3', installs: ['ad_ops'] })
    announceAppEvent(null)
    expect(await next()).toEqual({ debug: { n: 4, ids: [] }, container: { n: 1, ids: [] }, action: { n: 22, ids: [] }, decision: { n: 1, ids: [] }, fleet: { n: 1, ids: [] } })
    announceAppEvent({ topic: 'debug', missed: true })
    expect(await next()).toEqual({ debug: { n: 5, ids: [] }, container: { n: 2, ids: [] }, action: { n: 23, ids: [] }, decision: { n: 2, ids: [] }, fleet: { n: 2, ids: [] } })
  })

  it('应用发起的卡：标题就是问法本身，卡里不再写一遍；来源、事实行、不可撤回照实写；决定没到时没有半句标题', async () => {
    const { win } = await open({}, '/apps/ops', {})
    const app = await handshake(win)
    api.call.mockResolvedValue(needsOf('ap_1'))
    api.getCall.mockResolvedValue({ status: 'needs_confirmation' } as never)
    app.call(10)
    await settle(() => q('app-confirm'))
    const layer = () => document.querySelector('.ac-card')!
    expect([q('app-confirm-title'), layer().getAttribute('aria-label'), text('app-confirm-from')]).toEqual([null, '正在打开…', '来自「运维」应用'])

    const items = useDecisionsStore().items
    items.push(approval('ap_1', { kind: 'app_action', variant: 'container_remove', subject: '写作助手', irreversible: true, app: { title: '运维', thirdParty: true }, facts: [{ code: 'fileListMore', params: { paths: 'a.md、b.md', n: 7 } }] }))
    await settle(() => q('app-confirm-title'))
    expect([text('app-confirm-title'), layer().getAttribute('aria-label')]).toEqual(['想删除云电脑「写作助手」，同意吗？', '想删除云电脑「写作助手」，同意吗？'])
    expect(text('app-confirm-from')).toBe('来自「运维」应用 · 这一步做了就不能撤回')
    expect([...document.querySelectorAll('[data-testid="decision-approval-facts"] li')].map((li) => li.textContent)).toEqual(['第三方应用', '文件：a.md、b.md 等 7 个'])
    expect(q('decision-approval-question')).toBeNull()
    expect(layer().textContent!.split('想删除').length).toBe(2)
    expect(layer().textContent).not.toMatch(/想要|执行/)

    const show = async (a: Record<string, unknown>) => { items.splice(0, items.length, approval('ap_1', a)); await nextTick(); await nextTick(); return text('app-confirm-title') }
    for (const lang of ['zh', 'en'] as const) {
      locale.value = lang
      for (const [kind, variant, zh, en] of TITLES) {
        const title = await show({ kind, variant, subject: '甲' })
        expect(title, `${kind}.${variant} ${lang}`).toBe(lang === 'zh' ? zh : en)
        expect(title).not.toMatch(/[{}]/)
      }
    }
    locale.value = 'zh'
    expect(await show({ kind: 'app_action', variant: 'container_stop' })).toBe('想保存并关闭一台云电脑，同意吗？')
    expect(await show({ kind: 'app_action', variant: 'debug_close' })).toBe('想关闭一个调试页，同意吗？')
    expect(await show({ kind: 'app_action', variant: 'not_known_yet', subject: '甲' })).toBe('服务端写的问题原文')
  })

  it('运维卡的标题与来源不变', async () => {
    const { win } = await open()
    const app = await handshake(win)
    api.call.mockResolvedValue(needs)
    seeCard()
    app.call(10)
    await settle(() => q('app-confirm-title'))
    expect([text('app-confirm-title'), text('app-confirm-from')]).toEqual(['「运维」想要开机', '来自「运维」应用 · 由「阿里云」执行'])
  })

  it('旧版应用打开后来才有的页：先请用户更新，更新好了自己打开；页签与布局照清单', async () => {
    const insights = (version: string, layout?: string) => ({ installId: 'ad_ai', name: 'action-insights', version, app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/action-insights', ...(layout ? { layout } : {}) } })
    await expect(open(insights('1.0.9'), '/apps/action-insights/rules')).rejects.toThrow()
    expect([q('app-notice')!.getAttribute('data-block'), q('app-notice')!.querySelector('p')!.textContent, text('app-notice-go'), api.openView.mock.calls.length]).toEqual(['outdated', '更新后才能打开这一页', '去更新', 0])
    q('app-notice-go')!.click()
    await flushPromises()
    expect(wrapper!.vm.$router.currentRoute.value.query).toEqual({ settings: 'plugins', plugin: 'ad_ai', open: 'upgrade' })
    useAppsStore().setPlugins([plugin(insights('1.1.0', 'workspace'))])
    await settle(() => q('app-frame'))
    expect(document.querySelector('.ah-stage')!.getAttribute('data-layout')).toBe('workspace')
    wrapper!.unmount()

    const { win } = await open(insights('1.0.9'), '/apps/action-insights')
    expect(document.querySelector('.ah-stage')!.hasAttribute('data-layout')).toBe(false)
    const app = await handshake(win)
    expect((app.inbox.find((m) => m.id === 1)!.result as { hostContext: { pages: string[] } }).hostContext.pages).toEqual(['dispatch', 'rules'])
  })

  it('没有这个应用：读不到目录时给「重试」，真的重读一次；读到了说没有；站点没开应用就不给按钮', async () => {
    const catalog = vi.mocked(pluginsApi.catalog)
    catalog.mockReset()
    catalog.mockRejectedValue(new Error('plugin_unavailable'))
    await expect(open({}, '/apps/gone')).rejects.toThrow()
    const notice = () => [q('app-notice')?.getAttribute('data-block'), q('app-notice')?.querySelector('p')?.textContent, text('app-notice-go')]
    expect(notice()).toEqual(['catalogDown', '现在读不到应用目录，稍后再试', '重试'])
    expect(catalog.mock.calls).toEqual([[{ kind: 'app', q: 'gone' }]])
    const before = document.querySelector('.ah')!.innerHTML
    q('app-notice-go')!.click()
    await flushPromises()
    expect(catalog.mock.calls.slice(1)).toEqual([[{ kind: 'app', q: 'gone', refresh: true }]])
    expect(document.querySelector('.ah')!.innerHTML).toBe(before)
    vi.mocked(pluginsApi.list).mockResolvedValue([])
    catalog.mockResolvedValue({ items: [] })
    q('app-notice-go')!.click()
    await settle(() => q('app-notice')?.getAttribute('data-block') === 'missing')
    q('app-notice-go')!.click()
    await flushPromises()
    expect(wrapper!.vm.$router.currentRoute.value.query).toEqual({ settings: 'apps', add: 'install', plugin: 'gone' })
    const caps = useWebCapsStore()
    caps.answered = true
    caps.ops = false
    await nextTick()
    expect(notice()).toEqual(['appsOff', '这个站点没有开启应用，打不开这一页', null])
  })

  it('提示浮层出现与消失，应用区一处不变', async () => {
    await open()
    const before = document.querySelector('.ah')!.innerHTML
    useAppsStore().setPlugins([plugin({ version: '1.2.0' })])
    await settle(() => useToasts().items.value.some((it) => it.message === '「运维」已更新'))
    expect(document.querySelector('.ah')!.innerHTML).toBe(before)
    dismissToast(useToasts().items.value[0]!.id)
    await nextTick()
    expect(document.querySelector('.ah')!.innerHTML).toBe(before)
  })

  it('给云电脑开机：费用先由用户确认，另一台开着时先问；应用只知道有没有改', async () => {
    const { ContainerError } = await import('../api/containers')
    const [start, stop] = [vi.mocked(startContainer), vi.mocked(stopContainer)]
    start.mockReset()
    stop.mockReset()
    const pay = vi.fn(async () => {})
    const Fee = defineComponent({ props: ['price', 'busy'], emits: ['confirm'], template: '<button :disabled="busy" @click="$emit(\'confirm\')">{{ price }}</button>' })
    installPluginHooks([{ id: 'cloud', containerApproval: { card: Fee, preview: async () => null, hint: () => '', messageKey: () => undefined, fromError: (code) => (code === 'fee_first' ? { props: { price: '每小时 1 元' }, confirm: pay } : null) } }])
    const box = (containerId: string, name: string, state: string) => ({ containerId, name, state, agent: 'claude', channel: 'platform', purpose: 'interactive', blocksCharged: 0 })
    const { win } = await open(perm('container_manage'))
    useContainersStore().reset([box('c1', '写作助手', 'stopped'), box('c2', '数据整理', 'running')])
    const app = await handshake(win)

    start.mockRejectedValueOnce(new ContainerError('fee_first', 402, { quote: 'secret-ticket' })).mockResolvedValueOnce(box('c1', '写作助手', 'starting'))
    send(app, 20, 'container.start', { id: 'c1' })
    await settle(() => q('app-power-quote'))
    expect([q('app-power-quote')!.textContent, document.querySelector('.gm-title')!.textContent, start.mock.calls.length, pay.mock.calls.length]).toEqual(['每小时 1 元', '给“写作助手”开机', 1, 0])
    q('app-power-quote')!.click()
    expect((await app.reply(20)).result).toEqual({ changed: true })
    expect([start.mock.calls, pay.mock.calls.length, q('app-power-quote')]).toEqual([[['c1'], ['c1']], 1, null])

    start.mockReset()
    start.mockRejectedValueOnce(new ContainerError('container_busy', 409, { containerId: 'c2' })).mockResolvedValueOnce(box('c1', '写作助手', 'starting'))
    stop.mockResolvedValue(box('c2', '数据整理', 'stopped'))
    send(app, 21, 'container.start', { id: 'c1' })
    await settle(() => q('app-power-takeover'))
    expect([document.querySelector('.gm-title')!.textContent, text('app-power-busy'), text('app-power-takeover'), stop.mock.calls.length]).toEqual(['“数据整理”正开着，同时只能开一台', '关掉后，它上面正在进行的对话会停下', '关掉它并开这台', 0])
    q('app-power-takeover')!.click()
    expect((await app.reply(21)).result).toEqual({ changed: true })
    expect([stop.mock.calls, start.mock.calls]).toEqual([[['c2']], [['c1'], ['c1']]])

    start.mockReset()
    start.mockRejectedValueOnce(new ContainerError('fee_first', 402))
    send(app, 22, 'container.start', { id: 'c1' })
    await settle(() => q('app-power-cancel'))
    q('app-power-cancel')!.click()
    expect((await app.reply(22)).result).toEqual({ changed: false })
    start.mockRejectedValueOnce(new ContainerError('nope', 500))
    send(app, 23, 'container.start', { id: 'c1' })
    expect((await app.reply(23)).result).toEqual({ changed: false })
    expect(useToasts().items.value.filter((it) => it.kind === 'error').length).toBe(1)
    send(app, 24, 'container.start', { id: 'not-mine' })
    expect((await app.reply(24)).result).toEqual({ changed: false })
    expect(start).toHaveBeenCalledTimes(2)
  })

  it('新的宿主目标：没声明、没允许、参数不对各回各的；设备页有一项允许就能去', async () => {
    const { win, router } = await open({ permissions: { tools: [], hosts: [], runOptions: [], app: [{ id: 'container_manage', state: 'allowed' }, { id: 'action_manage', state: 'allowed' }, { id: 'action_files_manage', state: 'allowed' }, { id: 'debug_manage', state: 'denied' }] } })
    const app = await handshake(win)
    const code = async (id: number, target: string, params = {}) => { send(app, id, target, params); return (await app.reply(id)).error?.data?.code }
    expect(await code(30, 'debug.new')).toBe('app_permission_required')
    expect(await code(31, 'plugin.add')).toBe('app_not_allowed')
    expect(await code(32, 'session', { sessionId: 's', place: 'left' })).toBe('invalid_params')
    expect(await code(33, 'session', { sessionId: 's', place: 'side' })).toBeUndefined()
    expect(await code(34, 'action.upload', { dir: 'a' })).toBe('invalid_params')
    expect(await code(35, 'action.upload', { actionId: 'tk_1', dir: '../a' })).toBe('invalid_params')
    expect(await code(36, 'action.upload', { actionId: 'tk_1', dir: '报告/F0' })).toBe('app_unavailable')
    const push = vi.spyOn(router, 'push').mockResolvedValue(undefined)
    expect(await code(37, 'device')).toBeUndefined()
    expect(push.mock.calls).toEqual([['/devices']])
    push.mockRestore()
    for (const [id, target] of [[38, 'action.new'], [39, 'container.new']] as const) {
      send(app, id, target)
      await settle(() => q('start'))
      expect(q('app-start-by')).toBeNull()
      q('start')!.click()
      expect((await app.reply(id)).result).toEqual({ changed: true })
    }
  })
})

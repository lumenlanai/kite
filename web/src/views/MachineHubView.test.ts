// @vitest-environment jsdom
// 设备卡片「打开终端」三态：在线有权可点并以 kind=shell 发出；离线 / 权限范围不含终端（机主与被分享者说法不同）/ 电脑本机没开，
// 各出对应的贴附气泡，气泡出现前后卡片的位置与高度不变；进入后标题是设备名；团队主机目标发出 kind=shell + serverId + 空 machineId。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { locale, t } from '../i18n'
import { kite } from '../api/ws'
import { config } from '../api/config'
import { useFleetStore } from '../stores/fleet'
import { lineOfSession } from '../util/sessionLine'
import type { Machine, Session } from '../wire/view'
import type { SessionStarted } from '../wire/events'
import OpenShellButton from '../components/devices/OpenShellButton.vue'
import { getOpPwStatus } from '../api/opPassword'
import { useTerminalDockStore } from '../stores/terminalDock'
import { useSessionStore } from '../stores/session'
import TerminalDock from '../components/TerminalDock.vue'

vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
vi.mock('../api/opPassword', async (orig) => ({ ...(await orig<typeof import('../api/opPassword')>()), getOpPwStatus: vi.fn(async () => ({ hasPin: false, required: false })) }))
vi.mock('../api/machinePurposes', async (orig) => ({ ...(await orig<typeof import('../api/machinePurposes')>()), listPurposes: async () => [] }))
vi.mock('../api/sshServers', async (orig) => ({ ...(await orig<typeof import('../api/sshServers')>()), listSSHServers: async () => { throw new Error('404') } }))

import MachineHubView from './MachineHubView.vue'
import ActionDevicesTab from '../components/agentloop/ActionDevicesTab.vue'

const pc = (id: string, over: Partial<Machine> = {}) =>
  ({ id, hostname: id, displayName: id, os: 'linux', online: true, owned: true, shellAllowed: true, shellEnabled: true, pending: 0, agents: [], ...over }) as Machine

const sent: { type: string; payload: Record<string, unknown> }[] = []
const listeners: ((o: SessionStarted) => void)[] = []
const starts = () => sent.filter((f) => f.type === 'session.start').map((f) => f.payload)

beforeEach(() => {
  locale.value = 'zh'
  sent.length = 0
  listeners.length = 0
  config.mock = false
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  // 没有排版引擎：用「文档顺序 + 子孙个数」当版面——有东西插进卡片里或卡片之间，位置或高度就会变。
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const top = [...document.querySelectorAll('*')].indexOf(this) * 10
    const height = this.querySelectorAll('*').length * 10
    return { top, height, bottom: top + height, left: 0, right: 0, width: 0, x: 0, y: top, toJSON: () => ({}) } as DOMRect
  })
  vi.spyOn(kite, 'onSessionStartOutcome').mockImplementation((listener) => {
    listeners.push(listener as (o: SessionStarted) => void)
    return () => {}
  })
})
afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.mocked(getOpPwStatus).mockResolvedValue({ hasPin: false, required: false })
  document.body.innerHTML = ''
})

it('设备卡片打开终端三态', async () => {
  const pinia = createPinia()
  Object.assign(kite, { pinia }) // 不调 init：它会真连 relay
  ;(kite as unknown as { ws: unknown }).ws = { readyState: WebSocket.OPEN, send: (raw: string) => sent.push(JSON.parse(raw)) }
  const fleet = useFleetStore(pinia)
  fleet.machines = [pc('ok', { daemonVersion: 'v0.53.0-rc2', agents: [{ name: 'codex', vendor: 'codex', installed: true }] as Machine['agents'] }), pc('off', { online: false }), pc('mine-no', { shellAllowed: false }), pc('shared-no', { shellAllowed: false, owned: false }), pc('local-off', { shellEnabled: false, shellOffReason: 'local_off' }), pc('needs-update', { shellEnabled: false, shellOffReason: 'update_required' })]
  fleet.synced = true
  const router = createRouter({ history: createMemoryHistory(), routes: ['/devices', '/actions'].map((path) => ({ path, component: { render: () => null } })) })
  await router.push('/devices')
  const w = mount(MachineHubView, {
    global: { plugins: [pinia, router], directives: { rail: {} }, stubs: { AgentToolsSummary: true, MachineRestartLine: true, OnboardModal: true, DeviceMachineMenu: true } },
    attachTo: document.body,
  })
  await flushPromises()
  const cards = () => w.findAll('[data-testid="dev-pc"]')
  const card = (id: string) => cards().find((c) => c.find('.dv-id b').text() === id)!
  const shellBtn = (id: string) => card(id).get('[data-testid="open-shell"]')
  expect(cards()).toHaveLength(6)
  // 候选版的后缀也写出来，不裁成正式版的样子。
  expect(card('ok').get('.dv-foot > span').text()).toBe('v0.53.0-rc2')
  // 更新没成功：写明原因和什么时候再试，不再停在「升级中」。
  Object.assign(fleet.machines[0]!, { upgradeStatus: 'failed', upgradeFailure: 'download', upgradeRetryAt: '2026-12-25T06:00:00Z' })
  await card('ok').trigger('click')
  await flushPromises()
  expect(w.get('[data-testid="dev-aside-update-note"]').text()).toMatch(/更新失败：新版本没下载下来。.+自动重试/)
  Object.assign(fleet.machines[0]!, { upgradeStatus: '', upgradeFailure: undefined, upgradeRetryAt: undefined })
  await flushPromises()
  // 不可点的标签不带 tabindex（先断言有这样的标签，防止断言落空）
  const dead = w.findAll('.otg-tag[aria-hidden="true"]')
  expect(dead.length).toBeGreaterThan(0)
  for (const tag of dead) expect(tag.attributes('tabindex')).toBeUndefined()

  // 机主不看智能体授权：shellAllowed=false 的机主电脑照样可点。
  expect(shellBtn('mine-no').attributes('aria-disabled')).toBeUndefined()

  // 不可用的四种：按钮灰显但仍可点按，气泡是浮层（在卡片之外），出现前后每张卡的位置与高度不变，没有任何会话请求发出。
  const before = cards().map((c) => JSON.stringify(c.element.getBoundingClientRect()))
  const blocked: [string, string][] = [
    ['off', t('shellEntry.offline')],
    ['shared-no', t('shellEntry.sharedNotAllowed')],
    ['local-off', t('shellEntry.localOff')],
    ['needs-update', t('shellEntry.needsUpdate')],
  ]
  for (const [id, text] of blocked) {
    expect(shellBtn(id).attributes('aria-disabled')).toBe('true')
    await shellBtn(id).trigger('click')
    await flushPromises()
    expect(document.querySelector('[data-testid="open-shell-reason"]')?.textContent).toBe(text)
    expect(card(id).text()).not.toContain(text)
    expect(cards().map((c) => JSON.stringify(c.element.getBoundingClientRect()))).toEqual(before)
    await shellBtn(id).trigger('click')
    await flushPromises()
  }
  expect(starts()).toEqual([])

  // 在线有权：可点，以 kind=shell 发出；转圈期间再点不会重复发。
  expect(shellBtn('ok').attributes('aria-disabled')).toBeUndefined()
  await shellBtn('ok').trigger('click')
  await flushPromises()
  await shellBtn('ok').trigger('click')
  expect(starts()).toHaveLength(1)
  expect(starts()[0]).toMatchObject({ kind: 'shell', machineId: 'ok', requestId: expect.any(String) })
  expect(useTerminalDockStore(pinia).activeTab?.phase).toBe('connecting')

  // 回执到达后设备页保持原位，弹框选中这个会话。
  fleet.sessions = [{ id: 's1', machineId: 'ok', agent: 'shell', kind: 'shell', running: true, startedAt: new Date().toISOString(), target: { kind: 'device', name: 'ok' }, action: { id: 'a1' } } as unknown as Session]
  listeners.forEach((l) => l({ requestId: starts()[0]!.requestId, sessionId: 's1', machineId: 'ok' } as SessionStarted))
  await vi.waitFor(() => expect(useTerminalDockStore(pinia).activeTab?.sid).toBe('s1'))
  expect(router.currentRoute.value.path).toBe('/devices')
  expect(shellBtn('ok').text()).toContain('1')
  expect(lineOfSession(fleet.sessions[0]!).name).toBe('ok')

  // 团队主机目标：不带机器编号，带资产编号；不可用的原因由调用方传入，组件只呈现。
  const host = mount(OpenShellButton, { props: { target: { kind: 'host', serverId: 'asset_1' }, blocked: 'hostAdminOnly' }, global: { plugins: [pinia, router] }, attachTo: document.body })
  await host.get('button').trigger('click')
  await flushPromises()
  expect(document.querySelector('[data-testid="open-shell-reason"]')?.textContent).toBe(t('shellEntry.hostAdminOnly'))
  expect(starts()).toHaveLength(1)
  await host.setProps({ blocked: '' })
  await host.get('button').trigger('click')
  await flushPromises()
  expect(starts()[1]).toMatchObject({ kind: 'shell', serverId: 'asset_1', machineId: '' })
  host.unmount()
  w.unmount()
})

it('操作密码状态读不到时，失败留在各自的终端标签中', async () => {
  const pinia = createPinia()
  Object.assign(kite, { pinia })
  const fleet = useFleetStore(pinia)
  fleet.machines = [pc('a'), pc('b')]
  const router = createRouter({ history: createMemoryHistory(), routes: ['/devices', '/actions'].map((path) => ({ path, component: { render: () => null } })) })
  await router.push('/devices')
  // 两次打开的失败各留在原位，设备卡片上的按钮仍可用。
  vi.mocked(getOpPwStatus).mockRejectedValue(new Error(t('err.opPassword.status')))
  for (const id of ['a', 'b']) {
    const w = mount(OpenShellButton, { props: { target: { kind: 'device', machineId: id } }, global: { plugins: [pinia, router] }, attachTo: document.body })
    await w.get('button').trigger('click')
    await flushPromises()
    w.unmount()
  }
  const tabs = useTerminalDockStore(pinia).tabs
  expect(tabs.map((tab) => tab.phase)).toEqual(['local', 'local'])
  expect(tabs.map((tab) => tab.error)).toEqual([t('err.opPassword.status'), t('err.opPassword.status')])
})

it('收起再打开保留同一标签和画面，结束一个或一批以回执收尾', async () => {
  const pinia = createPinia()
  const fleet = useFleetStore(pinia)
  const sessions = useSessionStore(pinia)
  const dock = useTerminalDockStore(pinia)
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/devices', component: { render: () => null } }] })
  await router.push('/devices')
  const w = mount(TerminalDock, {
    global: {
      plugins: [pinia, router],
      stubs: { TerminalView: { template: '<pre data-terminal-screen>saved screen</pre>' } },
    },
    attachTo: document.body,
  })
  const live = (id: string, serverId: string): Session => ({
    id, machineId: '', serverId, kind: 'ssh', agent: '', vendor: '', workspace: '',
    target: { kind: 'server', name: serverId }, running: true,
    startedAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z',
  })
  fleet.sessions = [live('first-session', 'first-server'), live('second-session', 'second-server')]
  await flushPromises()
  const target = { kind: 'ssh' as const, serverId: 'first-server' }
  dock.openFor(target)
  await flushPromises()
  const tab = dock.activeTab!
  const pane = () => document.querySelector(`#terminal-panel-${tab.id} [data-terminal-screen]`)
  const screen = pane()
  expect(screen?.textContent).toBe('saved screen')
  dock.collapse()
  expect(dock.open).toBe(false)
  dock.openFor(target)
  await flushPromises()
  expect(dock.activeTab).toBe(tab)
  expect(dock.tabs).toHaveLength(2)
  expect(pane()).toBe(screen)

  vi.spyOn(kite, 'killSession').mockImplementation((id) => {
    const request = `kill-${id}`
    sessions.beginKill(id, request)
    return request
  })
  const one = dock.endTab(tab)
  expect(dock.tabs).toHaveLength(2)
  sessions.completeKill('first-session')
  await one
  expect(dock.tabs.map((tab) => tab.sid)).toEqual(['second-session'])

  const rest = dock.endAll(dock.tabs.map((tab) => tab.id))
  sessions.applyKillResult({ requestId: 'kill-second-session', sessionId: 'second-session', status: 'failed' })
  await rest
  expect(dock.tabs.map((tab) => tab.sid)).toEqual(['second-session'])
  expect(dock.endFailures).toBe(1)
  const retry = dock.endAll()
  sessions.completeKill('second-session')
  await retry
  expect(dock.tabs).toHaveLength(0)
  expect(dock.open).toBe(false)
  dock.reset()
  w.unmount()
})

it('会话的「设备」页签写出完整版本号，候选版后缀不裁掉', async () => {
  const device = { id: 'ok', displayName: 'ok', online: true, daemonVersion: 'v0.53.0-rc2', agents: [], sessions: [{ id: 's1', title: '写代码', agent: 'codex', role: 'member' }] }
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ actionId: 't1', devices: [device] }), { status: 200 })))
  const pinia = createPinia()
  const fleet = useFleetStore(pinia)
  fleet.machines = [pc('ok', { daemonVersion: 'v0.53.0-rc2' })]
  fleet.sessions = [{ id: 's1', machineId: 'ok', title: '写代码', agent: 'codex', running: true, state: 'idle' }] as unknown as Session[]
  const w = mount(ActionDevicesTab, { props: { taskId: 't1' }, global: { plugins: [pinia] } })
  await vi.waitFor(() => expect(w.get('[data-testid="adt-state"]').text()).toContain('云鸢 0.53.0-rc2'))
  w.unmount()
})

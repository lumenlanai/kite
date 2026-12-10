// @vitest-environment jsdom
// C5 OpenCode 1.x 的提示（新建对话）：账号是对话模式、1.x 用不了对话模式、且设备页「编码工具」里真能换成云鸢维护的版本时才出现；
// 极客模式本来就用终端、安装表里没有这台电脑的系统、电脑离线、2.x 都不出现。
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { routerKey } from 'vue-router'
import { locale } from '../i18n'
import { installAuthProvider } from '@lumenlanai/kite-web/auth'
import { sdkAuthProvider } from '../lib/sdkAuth'
import { config } from '../api/config'
import { installPluginSurfaces } from '@lumenlanai/kite-web/surface'
import { soloPlugin } from '../editions/solo/plugin'
import { useWebCapsStore } from '../stores/webCaps'
import { useFleetStore } from '../stores/fleet'
import { useUiModeStore } from '../stores/uiMode'
import type { AgentCatalogItem } from '../api/agentCatalog'
import type { EffortOption, ModelOption } from '../api/modelOptions'
import type { Machine } from '../wire/view'
import { fixtureDaemonRow, fixtureMachine } from '../test/fleetFixture'
import { resetAgentDisplays, setAgentDisplays } from '../util/agentDisplay'
import { useContainersStore } from '../stores/containers'
import { dismissToast, useToasts } from '../composables/useToast'

const ALL = ['linux-x64', 'linux-arm64', 'darwin-x64', 'darwin-arm64', 'win-x64']
const catalog = vi.hoisted(() => ({ rows: [] as AgentCatalogItem[] }))
const runOpts = vi.hoisted(() => ({ models: [] as ModelOption[], efforts: [] as EffortOption[] }))
vi.mock('../api/agentCatalog', async (orig) => ({ ...(await orig<typeof import('../api/agentCatalog')>()), fetchAgentCatalog: async () => catalog.rows }))
vi.mock('../api/modelOptions', async (orig) => ({ ...(await orig<typeof import('../api/modelOptions')>()), fetchRunOptions: async () => ({ models: runOpts.models, efforts: runOpts.efforts }) }))
// 检查一直在进行中：面板停在「正在检查」。
const readinessCheck = vi.hoisted(() => vi.fn((_machineId: string, _agent: string) => new Promise<null>(() => {})))
vi.mock('../api/agentReadiness', async (orig) => ({ ...(await orig<typeof import('../api/agentReadiness')>()), checkAgentReadiness: readinessCheck }))
vi.mock('../api/memory', async (orig) => ({ ...(await orig<typeof import('../api/memory')>()), fetchMemoryFacts: async () => [] }))

import NewWorkComposer from './NewWorkComposer.vue'

// 电脑上报的真实形态：OpenCode 是自己装的 1.19.4，锁定版本 2.2.6，对话能力原因码 version_unsupported。
const opencode1 = { name: 'opencode', vendor: 'opencode', display: 'OpenCode', installed: true, version: '1.19.4', installVersion: '2.2.6', installSource: 'self', installState: 'ready' }
const machine = (over: Partial<Machine> = {}): Machine => ({
  id: 'm1', online: true, owned: true, pending: 0, os: 'windows',
  agents: [
    { name: 'claude', vendor: 'claude-code', installed: true, state: 'idle' },
    { name: 'opencode', vendor: 'opencode', installed: true, state: 'idle', conversation: { vendor: 'opencode', version: '1.19.4', supported: false, reason: 'version_unsupported' } },
  ],
  supportedAgents: [{ name: 'claude', vendor: 'claude-code', display: 'Claude Code', installed: true }, opencode1],
  ...over,
} as unknown as Machine)

const wasMock = config.mock
const push = vi.fn()
async function mountComposer(m: Machine, mode: 'easy' | 'geek', pinia = createPinia(), initialAgent = 'opencode') {
  useFleetStore(pinia).machines = [m]
  useUiModeStore(pinia).mode = mode
  const w = mount(NewWorkComposer, {
    props: { initialMachineId: 'm1', initialAgent },
    global: { plugins: [pinia], provide: { [routerKey as symbol]: { push } } },
    attachTo: document.body,
  })
  await flushPromises()
  return w
}

beforeEach(() => {
  locale.value = 'zh'
  localStorage.clear()
  push.mockClear()
  runOpts.models = []
  runOpts.efforts = []
  catalog.rows = [{ vendor: 'opencode', display: 'OpenCode', platforms: ALL, lockedVersion: '2.2.6', kind: 'archive', source: 'mirror' }]
})
afterEach(() => {
  resetAgentDisplays()
  config.mock = wasMock
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
  locale.value = 'zh'
})

describe('新建对话里的 OpenCode 1.x 提示', () => {
  it('对话模式 + 1.x + 设备页能换时显示并能点去设备页；极客模式、安装表没有这台电脑的系统、离线、2.x 都不显示；英文界面不混中文', async () => {
    const w = await mountComposer(machine(), 'easy')
    expect(w.get('[data-testid="nwc-managed-hint"]').text()).toContain('这台电脑上的 OpenCode 版本较旧，用不了对话模式，开出来的对话要在极客模式里用。在设备页的「编码工具」里升级后，就能用对话模式。')
    expect(w.findAll('.nwc-keep').map((e) => e.text())).toEqual(['对话模式', '极客模式', '设备页', '编码工具', '对话模式'])
    expect(w.get('[data-testid="nwc-managed-go"]').text()).toBe('去设备页 ↗')
    await w.get('[data-testid="nwc-managed-go"]').trigger('click')
    expect(push).toHaveBeenCalledWith({ path: '/devices', query: { machine: 'm1', section: 'tools' } })

    locale.value = 'en'
    await flushPromises()
    const en = w.get('[data-testid="nwc-managed-hint"]').text()
    expect(en).toContain("OpenCode on this computer is too old for Chat mode, so this chat will open in Terminal mode. Update it in Coding tools on the Devices page to use Chat mode.")
    expect(en).toContain('Go to Devices ↗')
    expect(en).not.toMatch(/[一-鿿]/)
    locale.value = 'zh'
    w.unmount()

    // 极客模式本来就用终端，没有缺什么。
    expect((await mountComposer(machine(), 'geek')).find('[data-testid="nwc-managed-hint"]').exists()).toBe(false)

    // 安装表里没有这台电脑的系统（Windows）：不提一个做不到的办法。
    catalog.rows = [{ ...catalog.rows[0]!, platforms: ALL.filter((p) => !p.startsWith('win-')) }]
    expect((await mountComposer(machine(), 'easy')).find('[data-testid="nwc-managed-hint"]').exists()).toBe(false)
    catalog.rows = [{ ...catalog.rows[0]!, platforms: ALL }]

    // 电脑离线：只剩现有的离线提示，不提这个办法。
    installPluginSurfaces([soloPlugin])
    const pinia = createPinia()
    const caps = useWebCapsStore(pinia)
    config.mock = false
    installAuthProvider({ ...sdkAuthProvider, accessToken: async () => 'test' })
    let sendFeatures!: (response: Response) => void
    const features = new Promise<Response>(resolve => { sendFeatures = resolve })
    const fetch = vi.fn(async (url: string) => url.endsWith('/features') ? features : new Response('{}'))
    vi.stubGlobal('fetch', fetch)
    const loading = caps.load()
    expect(caps.dshContainers).toBe(true)
    const off = await mountComposer(machine({ online: false }), 'easy', pinia)
    expect(off.find('[data-testid="nwc-managed-hint"]').exists()).toBe(false)

    expect(fetch).toHaveBeenCalledWith(`${config.apiBase}/features`, expect.anything())
    const hint = off.get('[data-testid="nwc-no-machine"]')
    for (const [lang, label] of [['zh', '接入一台电脑'], ['en', 'Connect a computer']] as const) {
      locale.value = lang
      await flushPromises()
      expect(hint.get('ul').text()).toBe(label)
      expect(hint.text()).not.toContain('cold.')
    }
    await hint.get('button').trigger('click')
    expect(off.get('.ovl.open h3').text()).toBe('Add machine')
    sendFeatures(new Response('{"dshContainers":false}'))
    await loading
    off.unmount()

    // 2.x：对话模式能用，什么都不提。
    const two = machine()
    two.agents = two.agents.map((a) => (a.name === 'opencode' ? { ...a, conversation: { vendor: 'opencode', version: '2.2.6', supported: true } } : a))
    expect((await mountComposer(two, 'easy')).find('[data-testid="nwc-managed-hint"]').exists()).toBe(false)

    locale.value = 'zh' // 上面最后一段停在英文界面
    // 其它电脑 × 智能体的新开对话：审批小标签与思考深度都按这台电脑上报的能力来，不按智能体名写死。
    const agentOf = (name: string, caps: object) => ({ name, vendor: name, installed: true, state: 'idle', caps })
    const mountAgent = async (name: string, caps: object) => {
      document.body.innerHTML = ''
      const m = machine({ agents: [agentOf(name, caps)] as never, supportedAgents: [{ name, vendor: name, display: name, installed: true }] as never })
      return mountComposer(m, 'easy', createPinia(), name)
    }

    // 没有可选审批档的智能体，如实显示不可点的小标签；「默认」项写清楚默认到底是什么；没报就什么都不显示。
    const ask = await mountAgent('auggie', { permissionModes: ['default'], autoApproval: 'ask' })
    expect(ask.get('[data-testid="nwc-chip-approval-static"]').text()).toBe('需要你确认')
    expect(ask.get('[data-testid="nwc-chip-approval-static"]').attributes('title')).toBe('这个智能体遇到要批准的操作会先问你，没有可以不问的方式。')
    expect(ask.find('[data-testid="nwc-chip-approval"]').exists()).toBe(false)
    expect((await mountAgent('pi', { permissionModes: null, autoApproval: 'native' })).get('[data-testid="nwc-chip-approval-static"]').text()).toBe('不逐条询问')
    const unknown = await mountAgent('jcode', { permissionModes: null })
    expect(unknown.find('[data-testid="nwc-chip-approval-static"]').exists()).toBe(false)
    expect(unknown.find('[data-testid="nwc-chip-approval"]').exists()).toBe(false)
    const allowAll = await mountAgent('agy', { permissionModes: ['default', 'auto', 'bypassPermissions'], autoApproval: 'allow_all', permissionModeInfo: [{ mode: 'auto', kind: 'auto' }, { mode: 'bypassPermissions', kind: 'allow_all' }] })
    expect(allowAll.find('[data-testid="nwc-chip-approval-static"]').exists()).toBe(false)
    await allowAll.get('[data-testid="nwc-chip-approval"]').trigger('click')
    expect(Array.from(document.body.querySelectorAll('.nwc-opt')).map((el) => el.textContent?.trim())).toEqual(['默认（全部放行）', '自动判断', '全部放行'])

    // 按模型取深度的家（caps.perModelEfforts）新开对话也能选，可选值随所选模型变；原选的档新模型没有就落到不高于它的最高一档。
    const perModel = { neon: ['low', 'medium', 'high', 'xhigh'], carbon: ['low', 'medium', 'high'] }
    runOpts.models = [{ machineId: 'm1', agent: 'agy', online: true, models: ['gemini-4-neon', 'gemini-4-carbon'], upgradeRequired: false, supported: true, readState: 'ok', modelEfforts: { 'gemini-4-neon': perModel.neon, 'gemini-4-carbon': perModel.carbon } }]
    const stops = () => Array.from(document.body.querySelectorAll<HTMLElement>('[data-testid="effort-dot"]')).map((el) => el.dataset.stop).filter(Boolean)
    const slider = () => document.body.querySelector<HTMLElement>('[data-testid="effort-slider-track"]')!
    const pickModel = async (name: string) => {
      document.body.querySelector<HTMLElement>('[data-testid="model-effort-head"]')!.click()
      await flushPromises()
      document.body.querySelector<HTMLElement>(`[data-model="${name}"]`)!.click()
      await flushPromises()
    }
    const per = await mountAgent('agy', { permissionModes: ['default'], perModelEfforts: true })
    await per.get('[data-testid="nwc-chip-model"]').trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[data-testid="effort-slider-none"]')).toBeNull() // 还没选模型：按模型取档位的家不画滑块、也不说「不能选」
    await pickModel('gemini-4-neon')
    expect(stops()).toEqual(perModel.neon)
    slider().dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true })) // 选到最高档 xhigh
    await flushPromises()
    expect(slider().getAttribute('aria-valuenow')).toBe('4')
    await pickModel('gemini-4-carbon')
    expect(stops()).toEqual(perModel.carbon)
    expect(slider().getAttribute('aria-valuenow')).toBe('3') // 落到 high（默认那一格在最左，序号 0）
    expect(per.find('[data-testid="nwc-drop-note"]').exists()).toBe(false)

    // 旧版本的电脑不报 perModelEfforts：仍如实说这个智能体在这台电脑上不能选思考深度。
    const old = await mountAgent('agy', { permissionModes: ['default'] })
    await old.get('[data-testid="nwc-chip-model"]').trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[data-testid="effort-slider-none"]')?.textContent).toBe('这个智能体在这台电脑上不能选思考深度')
  })
})

// 新建对话里的就绪检查和密钥入口只看后台对这一家声明的能力（readiness / keySupport），名字叫什么都一样。
describe('新建对话的就绪检查与密钥入口', () => {
  const keySupport = {
    account: { state: 'ready' }, binding: { active: false }, actions: { canSetup: true, canReplace: false, canStop: false }, machines: [],
    agentKey: {
      account: { state: 'A0', checkedAt: '2026-12-10T00:00:00Z' }, machines: [{ machineId: 'm1', state: 'M3', local: 'missing' }],
      actions: { canSetup: true, canReplace: false, canStop: false, canManage: false, canRetry: false },
    },
  }
  // 电脑的智能体行来自 daemon 投影夹具；叫什么、带不带 readiness / keySupport 由变体决定。
  const variant = (name: string, withCaps: boolean) => {
    setAgentDisplays([{ name, vendor: name, display: 'Zz Harness' }])
    const m = fixtureMachine({ os: 'linux' })
    // 声明了 readiness 的那一行取自 daemon 夹具里的 deepseek-harness；没声明的取 codex 行。
    m.agents = [{ ...fixtureDaemonRow(withCaps ? 'deepseek-harness' : 'codex'), name, vendor: name }]
    m.supportedAgents = [{ name, vendor: name, display: 'Zz Harness', installed: true, ...(withCaps ? { keySupport } : {}) }] as never
    return m
  }

  it('声明了 readiness 与 keySupport 的任意名字：发起就绪检查，缺密钥提示里用后台给的名字；没声明的（哪怕叫 deepseek）两样都没有', async () => {
    readinessCheck.mockClear()
    const on = await mountComposer(variant('zz-agent', true), 'easy', createPinia(), 'zz-agent')
    expect(readinessCheck.mock.calls).toEqual([['m1', 'zz-agent']])
    expect(on.get('[data-testid="nwc-readiness"]').attributes('data-state')).toBe('checking')
    expect(on.get('[data-testid="nwc-agent-key"]').text()).toContain('还没有保存 Zz 密钥') // 显示名取后台给的「Zz Harness」，密钥文案去掉 Harness 后缀
    on.unmount()

    readinessCheck.mockClear()
    const off = await mountComposer(variant('deepseek', false), 'easy', createPinia(), 'deepseek')
    expect(readinessCheck).not.toHaveBeenCalled()
    expect(off.find('[data-testid="nwc-readiness"]').exists()).toBe(false)
    expect(off.find('[data-testid="nwc-agent-key"]').exists()).toBe(false)
  })
})

// 关着的云电脑里开会话用哪一家，只看后台能力表里这类云电脑的 sessionAgent；表里没有就不开，只弹一句浮层，输入区不变。
describe('关着的云电脑新建对话', () => {
  const cloud = async (caps: { agent: string; sessionAgent?: string }[]) => {
    const pinia = createPinia()
    useWebCapsStore(pinia).apply({ containerPower: true, containerAgents: caps.map((c) => ({ ...c, channels: [], hostedRun: true })) })
    useContainersStore(pinia).apply({ containerId: 'c1', name: '云电脑', agent: 'zz-cloud', channel: 'x', purpose: 'interactive', state: 'stopped', blocksCharged: 0 })
    const m = fixtureMachine({ online: false, containerId: 'c1' })
    m.agents = []
    m.supportedAgents = []
    return mountComposer(m, 'easy', pinia, '')
  }
  afterEach(() => useToasts().items.value.slice().forEach((x) => dismissToast(x.id)))

  it('能力表给了 sessionAgent 就用它开；没有这一行就不开会话、弹浮层，页面内容不因提示变化', async () => {
    const ok = await cloud([{ agent: 'zz-cloud', sessionAgent: 'zz-session' }])
    expect(ok.get('[data-testid="nwc-chip-agent"]').text()).toBe('zz-session')
    expect(useToasts().items.value).toHaveLength(0)
    ok.unmount()

    const missing = await cloud([{ agent: 'other' }])
    expect(missing.get('[data-testid="nwc-chip-agent"]').text()).not.toBe('zz-session')
    expect(useToasts().items.value.map((x) => x.message)).toEqual(['这台云电脑暂时开不了对话，请稍后再试。'])
    expect(missing.text()).not.toContain('暂时开不了对话')
    expect(missing.get('[data-testid="nwc-send"]').attributes('disabled')).toBeDefined()
  })
})

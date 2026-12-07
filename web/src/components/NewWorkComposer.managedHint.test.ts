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
import type { Machine } from '../wire/view'

const ALL = ['linux-x64', 'linux-arm64', 'darwin-x64', 'darwin-arm64', 'win-x64']
const catalog = vi.hoisted(() => ({ rows: [] as AgentCatalogItem[] }))
vi.mock('../api/agentCatalog', async (orig) => ({ ...(await orig<typeof import('../api/agentCatalog')>()), fetchAgentCatalog: async () => catalog.rows }))
vi.mock('../api/modelOptions', async (orig) => ({ ...(await orig<typeof import('../api/modelOptions')>()), fetchRunOptions: async () => ({ models: [], efforts: [] }) }))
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
async function mountComposer(m: Machine, mode: 'easy' | 'geek', pinia = createPinia()) {
  useFleetStore(pinia).machines = [m]
  useUiModeStore(pinia).mode = mode
  const w = mount(NewWorkComposer, {
    props: { initialMachineId: 'm1', initialAgent: 'opencode' },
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
  catalog.rows = [{ vendor: 'opencode', display: 'OpenCode', platforms: ALL, lockedVersion: '2.2.6', kind: 'archive', source: 'mirror' }]
})
afterEach(() => {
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
  })
})

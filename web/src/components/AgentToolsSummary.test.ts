// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import type { AgentCatalogItem } from '../api/agentCatalog'
import type { Machine, SupportedAgent } from '../wire/view'

// 夹具与 AgentInstallList.test.ts 同一份形态：七家 × 各处一种状态。
const ALL = ['linux-x64', 'linux-arm64', 'darwin-x64', 'darwin-arm64', 'win-x64']
const catalog: AgentCatalogItem[] = [
  { vendor: 'claude-code', display: 'Claude Code', platforms: ALL, lockedVersion: '2.1.320', kind: 'archive', source: 'upstream' },
  { vendor: 'codex', display: 'Codex', platforms: ALL, lockedVersion: '0.170.0', kind: 'archive', source: 'mirror' },
  { vendor: 'opencode', display: 'OpenCode', platforms: ALL, lockedVersion: '2.0.32', kind: 'archive', source: 'mirror' },
  { vendor: 'deepseek-harness', display: 'DeepSeek', platforms: ALL, lockedVersion: '0.1.0', kind: 'archive', source: 'mirror' },
  { vendor: 'kimi', display: 'Kimi Code', platforms: ALL, lockedVersion: '1.4.0', kind: 'archive', source: 'mirror' },
  { vendor: 'qoder', display: 'Qoder', platforms: ALL, lockedVersion: '1.1.85', kind: 'npm_tree', source: 'upstream' },
  { vendor: 'copilot', display: 'GitHub Copilot CLI', platforms: ['linux-x64'], lockedVersion: '1.0.69', kind: 'npm_tree', source: 'upstream' },
]
vi.mock('../api/machine', () => ({ requestAgentInstall: async () => {} }))
vi.mock('../api/agentCatalog', async (orig) => ({ ...(await orig<typeof import('../api/agentCatalog')>()), fetchAgentCatalog: async () => catalog }))

import AgentInstallList from './AgentInstallList.vue'
import AgentToolsSummary from './AgentToolsSummary.vue'

const row = (name: string, vendor: string, over: Partial<SupportedAgent> = {}): SupportedAgent => ({ name, vendor, display: name, installed: false, selfInstall: true, ...over })
const ready = (name: string, vendor: string, version: string, locked: string, over: Partial<SupportedAgent> = {}) =>
  row(name, vendor, { installed: true, version, installVersion: locked, installSource: 'managed', installState: 'ready', ...over })
const agents: SupportedAgent[] = [
  ready('claude', 'claude-code', '2.1.320', '2.1.320'),
  ready('codex', 'codex', '0.160.0', '0.170.0'),
  ready('opencode', 'opencode', '2.0.20', '2.0.32'),
  ready('qoder', 'qoder', '1.1.85', '1.1.85'),
  ready('copilot', 'copilot', '1.0.69', '1.0.69'),
  row('kimi', 'kimi'),
  row('deepseek', 'deepseek-harness', { installState: 'preparing' }),
  // 用户自己装的、云鸢管不了：只读行算「已装」，没装的 grok 不列。
  row('agy', 'antigravity', { installed: true, version: '1.5.23', selfInstall: false }),
  row('grok', 'grok', { selfInstall: false }),
  row('codebuddy', 'codebuddy', { installed: true, selfInstall: false }),
]
const machine = (over: Partial<Machine> = {}): Machine => ({ id: 'm1', displayName: 'ubuntu', online: true, os: 'linux', owned: true, pending: 0, agents: [], supportedAgents: agents, ...over })
const mountSummary = async (m: Machine) => {
  const w = mount(AgentToolsSummary, { props: { machine: m }, attachTo: document.body })
  await flushPromises()
  return w
}
const rowsOf = (root: ParentNode) => [...root.querySelectorAll<HTMLElement>('[data-vendor]')].map((el) => ({
  vendor: el.dataset.vendor, state: el.dataset.state, testids: [...el.querySelectorAll('[data-testid]')].map((x) => x.getAttribute('data-testid')).sort(),
}))

describe('设备页右栏的「编码工具」概括', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('概括只占两行，说已装 / 可升级 / 未装，有安装中或没装上的才多一行；英文界面不混中文', async () => {
    const w = await mountSummary(machine())
    expect(w.get('[data-testid="ats-line1"]').text()).toBe('已装 7 个，2 个可升级，1 个未装')
    expect(w.get('[data-testid="ats-line2"]').text()).toBe('正在安装 DeepSeek…')
    expect(w.findAll('[data-testid^="ail-"]')).toHaveLength(0)

    const failed = await mountSummary(machine({ supportedAgents: [...agents.slice(0, 5), row('kimi', 'kimi', { installState: 'failed', installReason: 'download_failed' }), row('deepseek', 'deepseek-harness')] }))
    expect(failed.get('[data-testid="ats-line2"]').text()).toBe('1 个没装上')

    locale.value = 'en'
    await flushPromises()
    expect(w.get('[data-testid="ats-line1"]').text()).toBe('7 installed, 2 can be updated, 1 not installed')
    expect(w.get('[data-testid="agent-tools-more"]').text()).toBe('More')
    expect(failed.get('[data-testid="ats-line2"]').text()).toBe("1 couldn't be installed")
    expect(w.text()).not.toMatch(/[一-鿿]/)
  })

  it('点「更多」打开弹框，每一行的状态与按钮和直接挂列表时逐项相同；深链走 openDialog 同一个入口', async () => {
    const m = machine()
    const direct = mount(AgentInstallList, { props: { machine: m }, attachTo: document.body })
    await flushPromises()
    const expected = rowsOf(direct.element)
    direct.unmount()
    document.body.innerHTML = ''

    const w = await mountSummary(m)
    expect(document.body.querySelector('[data-testid="agent-tools-dialog"]')).toBeNull()
    await w.get('[data-testid="agent-tools-more"]').trigger('click')
    await flushPromises()
    const dialog = document.body.querySelector<HTMLElement>('[data-testid="agent-tools-dialog"]')!
    expect(dialog.querySelector('[data-testid="agent-tools-title"]')!.textContent).toBe('编码工具 · ubuntu')
    expect(rowsOf(dialog)).toEqual(expected)
    expect(expected).toHaveLength(9)
    w.unmount()
    document.body.innerHTML = ''

    const deep = await mountSummary(m)
    ;(deep.vm as unknown as { openDialog: () => void }).openDialog()
    await flushPromises()
    expect(rowsOf(document.body.querySelector('[data-testid="agent-tools-dialog"]')!)).toEqual(expected)
  })

  it('电脑离线：只说一句，没有「更多」', async () => {
    const w = await mountSummary(machine({ online: false }))
    expect(w.get('[data-testid="ats-offline"]').text()).toBe('电脑在线时可以安装编码工具')
    expect(w.find('[data-testid="agent-tools-more"]').exists()).toBe(false)
  })
})

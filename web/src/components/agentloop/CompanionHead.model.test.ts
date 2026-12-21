// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../../api/ws'
import { locale } from '../../i18n'
import { useFleetStore } from '../../stores/fleet'
import { useAgentWorkStore } from '../../stores/agentWork'
import { fixtureMachine } from '../../test/fleetFixture'
import type { Session } from '../../wire/view'
import CompanionHead from './CompanionHead.vue'

afterEach(() => vi.restoreAllMocks())

// 页头的「模型 · 深度」：模型的显示名只来自后台——会话自己带的名字，其次是这台电脑上报的名字表；都没有就原样显示取值。
async function headMount(runtime: object, labels?: Record<string, string>, agent = 'claude') {
  setActivePinia(createPinia())
  locale.value = 'zh'
  vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
  const machine = fixtureMachine()
  machine.supportedAgents = [{ name: agent, vendor: 'claude-code', display: 'Claude Code', installed: true, ...(labels ? { modelLabels: labels } : {}) }] as never
  const s = { id: 's1', machineId: 'm1', agent, vendor: 'claude-code', workspace: '/w', kind: 'agent', tui: true, running: true, startedAt: '2026-12-10T00:00:00Z', updatedAt: '2026-12-10T00:00:00Z', task: { id: 'tk_1', role: 'main', codename: 'KD', lane: 's1' }, runtimeOptions: { source: 'startup', at: '', ...runtime } } as unknown as Session
  const fleet = useFleetStore()
  fleet.machines = [machine]
  fleet.sessions = [s]
  const group = useAgentWorkStore().groups.find((g) => g.taskId === 'tk_1')!
  const w = mount(CompanionHead, { props: { group, session: s, role: 'main' }, global: { stubs: { AgentQuotaChip: true, ActionGrantChip: true, ActionConcurrencyChip: true, AnchoredPopover: { template: '<div><slot /></div>' } } } })
  await flushPromises()
  return w
}
async function headModel(runtime: object, labels?: Record<string, string>) {
  return (await headMount(runtime, labels)).get('[data-testid="companion-head-model"]').text()
}

it('C19 页头模型名：会话自带的名字优先，其次电脑上报的名字表，都没有就原样显示取值', async () => {
  const runtime = { model: 'claude-opus-5-5', effort: 'high' }
  expect(await headModel({ ...runtime, modelLabel: 'Opus 5.5' })).toBe('Opus 5.5 · 高')
  expect(await headModel(runtime, { 'claude-opus-5-5': 'Opus 5.5' })).toBe('Opus 5.5 · 高')
  expect(await headModel(runtime)).toBe('claude-opus-5-5 · 高')
  // 悬停与详情行也只写显示名：DeepSeek 的取值是 ["供应方","模型"] 数组写法，哪里都不露，深度那一项也不附原样取值。
  const pair = '["deepseek-official","deepseek-v4-pro"]'
  const named = await headMount({ model: pair, effort: 'high' }, { [pair]: 'DeepSeek V4 Pro' }, 'deepseek')
  expect(named.get('[data-testid="companion-head-model"]').attributes('title')).toBe('模型：DeepSeek V4 Pro\n思考深度：高')
  expect(named.get('[data-testid="companion-head-pop-model"]').text()).toBe('DeepSeek V4 Pro')
  const bare = await headMount({ model: pair, effort: 'high' }, undefined, 'deepseek')
  expect(bare.get('[data-testid="companion-head-pop-model"]').text()).toBe('deepseek-v4-pro')
  expect(bare.get('[data-testid="companion-head-model"]').attributes('title')).toBe('模型：deepseek-v4-pro\n思考深度：高')
})

it('F-MCP-J9 云鸢工具没接上时页头出胶囊，接上后消失；英文界面没有中文', async () => {
  for (const lang of ['zh', 'en'] as const) {
    setActivePinia(createPinia())
    locale.value = lang
    vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
    const s = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', workspace: '/w', kind: 'agent', tui: true, running: true, startedAt: '2026-12-10T00:00:00Z', updatedAt: '2026-12-10T00:00:00Z', task: { id: 'tk_1', role: 'main', codename: 'KD', lane: 's1' }, toolsAttached: false } as unknown as Session
    Object.assign(useFleetStore(), { machines: [fixtureMachine()], sessions: [s] })
    const group = useAgentWorkStore().groups.find((g) => g.taskId === 'tk_1')!
    const w = mount(CompanionHead, { props: { group, session: s, role: 'main' }, global: { stubs: { AgentQuotaChip: true, ActionGrantChip: true, ActionConcurrencyChip: true, AnchoredPopover: true } } })
    await flushPromises()
    const chip = () => w.find('[data-testid="companion-head-tools-detached"]')
    expect(chip().text()).toBe(lang === 'zh' ? '云鸢工具没有接上' : 'Kite tools are not connected')
    expect(lang === 'zh' || !/[一-鿿]/.test(w.get('[data-testid="companion-head-meta"]').text())).toBe(true)
    await w.setProps({ session: { ...s, toolsAttached: true } })
    expect(chip().exists()).toBe(false)
    w.unmount()
  }
})

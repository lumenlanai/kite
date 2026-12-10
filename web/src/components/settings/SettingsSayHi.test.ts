// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useFleetStore } from '../../stores/fleet'
import { fixtureAgent, fixtureMachine } from '../../test/fleetFixture'
import { fetchAgentSayHi, type AgentSayHiConfig } from '../../api/agentSayHi'
import SettingsSayHi from './SettingsSayHi.vue'

vi.mock('../../api/agentSayHi', async (orig) => ({ ...(await orig<object>()), fetchAgentSayHi: vi.fn() }))
vi.mock('../../api/supportedAgents', async (orig) => ({ ...(await orig<object>()), fetchSupportedAgents: async () => [] }))

// 自动问候的每一行只看这台电脑上报的能力：提供 / 明确不提供（说原因）/ 没说（先不能新开）；已经开着的开关任何时候都能关。
const windowOf = (vendor: string) => ({ vendor, resetAt: '2026-12-11T00:00:00Z', windowMinutes: 300, observedAt: '2026-12-10T00:00:00Z', nextRunAt: '2026-12-10T12:00:00Z' })
async function mountRows(change: (m: ReturnType<typeof fixtureMachine>) => void, enabled: string[] = []) {
  const machine = fixtureMachine()
  machine.supportedAgents = machine.agents.map((a) => ({ name: a.name, vendor: a.vendor, display: a.name, installed: true })) as never
  change(machine)
  useFleetStore().machines = [machine]
  const config: AgentSayHiConfig = { schedule: { time: '09:00', timezone: 'UTC' }, windows: machine.agents.map((a) => windowOf(a.vendor)), policies: enabled.map((agent) => ({ machineId: 'm1', agent, enabled: true })) }
  vi.mocked(fetchAgentSayHi).mockResolvedValue(config)
  const w = mount(SettingsSayHi)
  await flushPromises()
  return w
}
const toggle = (w: Awaited<ReturnType<typeof mountRows>>, agent: string) => w.get(`[data-testid="say-hi-policy-m1-${agent}"] input`)
const note = (w: Awaited<ReturnType<typeof mountRows>>, agent: string) => w.find(`[data-testid="say-hi-not-offered-m1-${agent}"]`)

beforeEach(() => setActivePinia(createPinia()))
afterEach(() => vi.restoreAllMocks())

it('C19 自动问候三态：提供的可开；不提供的说原因、不能新开；没说的先不能新开；已开的任何时候都能关；没有电脑说「还没有接入的电脑」', async () => {
  const w = await mountRows((m) => { delete fixtureAgent(m, 'opencode').caps!.sayHi }, ['opencode'])
  expect(toggle(w, 'codex').attributes('disabled')).toBeUndefined()
  expect(note(w, 'codex').exists()).toBe(false)
  expect(toggle(w, 'claude').attributes('disabled')).toBeDefined()
  expect(note(w, 'claude').text()).toBe('自动问候可能产生订阅外费用或影响账号安全。')
  expect(note(w, 'qwen-code').text()).toBe('这台电脑上的这款智能体不提供自动问候。')
  expect(note(w, 'opencode').text()).toBe('暂时还不能确认这台电脑是否提供自动问候，先不能新开。')
  expect(toggle(w, 'opencode').attributes('disabled')).toBeUndefined() // 已开着：没说也关得掉
  expect(w.get('[data-testid="say-hi-quota-opencode"]').text()).toContain('额度因服务或密钥而异')
  w.unmount()

  useFleetStore().machines = []
  vi.mocked(fetchAgentSayHi).mockResolvedValue({ schedule: { time: '09:00', timezone: 'UTC' }, windows: [], policies: [] })
  const empty = mount(SettingsSayHi)
  await flushPromises()
  expect(empty.get('[data-testid="say-hi-empty"]').text()).toBe('还没有接入的电脑')
})

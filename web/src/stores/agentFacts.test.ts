import { readFileSync } from 'node:fs'
import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, expect, it } from 'vitest'
import { resetAgentDisplays, setAgentDisplays } from '../util/agentDisplay'
import type { FleetSnapshot } from '../wire/view'
import { useAgentFactsStore } from './agentFacts'
import { useFleetStore } from './fleet'

function fixture(): { owner: FleetSnapshot; shared: FleetSnapshot } {
  return JSON.parse(readFileSync('src/test/fixtures/fleetSnapshot.relay.json', 'utf8'))
}

beforeEach(() => {
  setActivePinia(createPinia())
  resetAgentDisplays()
})

it('reads only the current snapshot for the machine and its visible catalog', () => {
  const { owner, shared } = fixture()
  const fleet = useFleetStore()
  const facts = useAgentFactsStore()
  const machine = owner.machines.find((m) => m.id === 'fixture-current')!
  const agent = machine.agents.find((a) => a.name === 'claude')!
  agent.readiness = false
  fleet.applySnapshot(owner)

  expect(facts.of(machine.id, agent.name)).toMatchObject({ presence: 'available', online: true, info: { readiness: false } })
  expect(facts.bySession({ machineId: machine.id, agent: agent.name }).info).toEqual(agent)
  expect(facts.of(machine.id, 'deepseek')).toMatchObject({ presence: 'catalog_only', info: null })
  expect(facts.of(machine.id, 'unknown-sample')).toMatchObject({ presence: 'unknown', info: null, row: null })
  fleet.applySnapshot(shared)
  expect(facts.of(machine.id, agent.name)).toMatchObject({ presence: 'available', row: null })

  const updated = structuredClone(owner)
  const row = updated.machines.find((m) => m.id === machine.id)!
  delete row.agents.find((a) => a.name === agent.name)!.readiness
  row.online = false
  row.agents = row.agents.filter((a) => a.name !== 'qwen-code')
  fleet.applySnapshot(updated)
  expect(facts.of(machine.id, agent.name)).toMatchObject({ presence: 'available', online: false })
  expect(facts.of(machine.id, agent.name).info?.readiness).toBeUndefined()
  expect(facts.of(machine.id, 'qwen-code')).toMatchObject({ presence: 'catalog_only', info: null })
})

it('prefers snapshot display names and replaces registered names as a table', () => {
  const { owner } = fixture()
  const fleet = useFleetStore()
  const facts = useAgentFactsStore()
  setAgentDisplays([{ name: 'claude', vendor: 'claude-code', display: 'Registered name' }])
  fleet.applySnapshot(owner)
  expect(facts.displayOf('claude')).toBe('Claude Code')
  expect(facts.displayOf('claude-code')).toBe('Claude Code')
  fleet.applySnapshot({ ...owner, machines: [] })
  expect(facts.displayOf('claude')).toBe('Registered name')
  expect(facts.displayOf('claude-code')).toBe('Registered name')
  setAgentDisplays([])
  expect(facts.displayOf('claude')).toBe('claude')
  expect(facts.displayOf('claude-code')).toBe('claude-code')
})

it('reads sendNowMode unchanged even when the reported agent identity changes', () => {
  const { owner } = fixture()
  const machine = owner.machines.find((m) => m.id === 'fixture-current')!
  const fleet = useFleetStore()
  const facts = useAgentFactsStore()
  const dsh = machine.supportedAgents!.find((agent) => agent.name === 'deepseek')!
  machine.agents.push({ ...dsh, state: 'idle' })
  fleet.applySnapshot(owner)
  const cases = { codex: 'join', deepseek: 'turn_end', claude: 'terminal_queue', 'qwen-code': 'none' } as const
  Object.entries(cases).forEach(([agent, mode]) => expect(facts.cap(facts.of(machine.id, agent), 'sendNowMode')).toBe(mode))
  const renamed = structuredClone(owner)
  const agents = renamed.machines.find((m) => m.id === machine.id)!.agents
  agents.forEach((agent, index) => { agent.name = agent.vendor = `fixture-agent-${index}` })
  fleet.applySnapshot(renamed)
  agents.forEach((agent) => expect(facts.cap(facts.of(machine.id, agent.name), 'sendNowMode')).toBe(agent.caps?.sendNowMode))
  const unknown = agents.find((agent) => agent.caps)!
  Reflect.set(unknown.caps!, 'sendNowMode', 'future_mode')
  fleet.applySnapshot(renamed)
  expect(facts.cap(facts.of(machine.id, unknown.name), 'sendNowMode')).toBe('future_mode')
})

// 单测用的电脑：来自 relay 真实产出的机群快照夹具（fixtures/fleetSnapshot.relay.json，relay 的 TestFleetCapabilityFixture 生成）。
// 第一台是 daemon 自己报了对话页能力的电脑，第二台是旧版 daemon（没报，relay 入库时补）。不手写能力对象；
// 用例要的变体（改名、删字段、改在线状态）在返回的副本上改，不改夹具本身。
import fleet from './fixtures/fleetSnapshot.relay.json'
import type { AgentInfo, Machine } from '../wire/view'

const machines = fleet.owner.machines as unknown as Machine[]

function copyOf(index: number, over: Partial<Machine>): Machine {
  return { ...structuredClone(machines[index]!), id: 'm1', os: 'linux', ...over }
}

/** daemon 自己报了能力的电脑（id 固定 m1）。 */
export function fixtureMachine(over: Partial<Machine> = {}): Machine {
  return copyOf(0, over)
}

/** 旧版 daemon 的电脑：能力里对话页那一位是 relay 补的（id 固定 m1）。 */
export function fixtureLegacyMachine(over: Partial<Machine> = {}): Machine {
  return copyOf(1, over)
}

export function fixtureAgent(machine: Machine, name: string): AgentInfo {
  const row = machine.agents.find((a) => a.name === name)
  if (!row) throw new Error(`fixture has no agent ${name}`)
  return row
}

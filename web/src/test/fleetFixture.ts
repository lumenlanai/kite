// 单测用的电脑：智能体行来自 daemon 真实投影产出的夹具（fixtures/agentInfos.daemon.json），不手写能力对象。
// 用例要的变体（改名、删字段、改在线状态）在返回的副本上改，不改夹具本身。
import daemonAgents from './fixtures/agentInfos.daemon.json'
import type { AgentInfo, Machine } from '../wire/view'

export function fixtureMachine(over: Partial<Machine> = {}): Machine {
  const agents = structuredClone(daemonAgents) as unknown as AgentInfo[]
  return { id: 'm1', online: true, owned: true, pending: 0, os: 'linux', agents, supportedAgents: [], ...over } as unknown as Machine
}

export function fixtureAgent(machine: Machine, name: string): AgentInfo {
  const row = machine.agents.find((a) => a.name === name)
  if (!row) throw new Error(`fixture has no agent ${name}`)
  return row
}

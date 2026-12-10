import { defineStore } from 'pinia'
import type { AgentCaps } from '../wire/events'
import type { AgentInfo, Session, SupportedAgent } from '../wire/view'
import { agentDisplayOf } from '../util/agentDisplay'
import { useFleetStore } from './fleet'

export type AgentPresence = 'available' | 'catalog_only' | 'unknown'

export interface AgentFacts {
  machineId: string
  name: string
  vendor: string
  display: string
  online: boolean
  presence: AgentPresence
  info: AgentInfo | null
  row: SupportedAgent | null
}

export const useAgentFactsStore = defineStore('agentFacts', () => {
  const fleet = useFleetStore()

  function of(machineId: string, agent: string): AgentFacts {
    const machine = fleet.machines.find((entry) => entry.id === machineId)
    const info = machine?.agents.find((entry) => entry.name === agent) ?? null
    const row = machine?.supportedAgents?.find((entry) => entry.name === agent) ?? null
    return {
      machineId,
      name: agent,
      vendor: info?.vendor ?? row?.vendor ?? '',
      display: agentDisplayOf(agent, row?.display) ?? agent,
      online: machine?.online ?? false,
      presence: info ? 'available' : row ? 'catalog_only' : 'unknown',
      info,
      row,
    }
  }

  function bySession(session: Pick<Session, 'machineId' | 'agent'>): AgentFacts {
    return of(session.machineId, session.agent ?? '')
  }

  function displayOf(agentOrVendor: string): string {
    return agentDisplayOf(agentOrVendor) ?? agentOrVendor
  }

  function cap<K extends keyof AgentCaps>(facts: AgentFacts, key: K): AgentCaps[K] | undefined {
    return facts.info?.caps?.[key]
  }

  function hasConvFeature(facts: AgentFacts, feature: string): boolean | undefined {
    return facts.info?.conversation?.features?.includes(feature)
  }

  return { of, bySession, displayOf, cap, hasConvFeature }
})

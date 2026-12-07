// 行动内「不逐个问」的 mock（只在 dev 的 mock 分支被调用）：内存里每条行动一张票；不带 ?mockGrant=1 时示例行动没有票。
import type { ActionGrantRequest, ActionGrantView } from './actionGrant'
import { useFleetStore } from '../stores/fleet'

const grants = new Map<string, ActionGrantView>()

function onlineMachines(): ActionGrantView['machines'] {
  return useFleetStore()
    .activeMachines.filter((m) => m.online)
    .map((m) => ({ id: m.id, name: m.displayName || m.hostname || m.id, online: true }))
}

export const mockActionGrant = {
  async request(taskId: string, method: 'GET' | 'PUT' | 'DELETE', body?: ActionGrantRequest): Promise<ActionGrantView | null> {
    if (method === 'PUT' && body) {
      const machines = onlineMachines()
      if (!machines.length) {
        const { TaskApiError } = await import('./tasks')
        throw new TaskApiError('no_online_machine', 409)
      }
      grants.set(taskId, { id: `ag_${taskId}`, machines, agents: [], tiers: [], createdAt: new Date().toISOString() })
    } else if (method === 'DELETE') {
      grants.delete(taskId)
    } else if (method === 'GET' && !grants.has(taskId) && typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockGrant') === '1') {
      const machines = onlineMachines()
      grants.set(taskId, { id: `ag_${taskId}`, machines, agents: [], tiers: [], createdAt: new Date().toISOString() })
    }
    return grants.get(taskId) ?? null
  },
  /** 新建行动随带授权（mock 的新建行动用）。 */
  seed(taskId: string): void {
    const machines = onlineMachines()
    grants.set(taskId, { id: `ag_${taskId}`, machines, agents: [], tiers: [], createdAt: new Date().toISOString() })
  },
}

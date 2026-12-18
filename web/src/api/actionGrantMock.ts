// 行动内「不逐个问」的 mock（只在 dev 的 mock 分支被调用）：内存里每条行动一张票；不带 ?mockGrant=1 时示例行动没有票。
import type { ActionGrantRequest, ActionGrantView } from './actionGrant'
import { useFleetStore } from '../stores/fleet'

const grants = new Map<string, ActionGrantView>()

// 机器留空签的票按「本账号自有的机器」判断，视图里列出此刻自有的机器（带在线状态）。
function ownedMachines(): ActionGrantView['machines'] {
  return useFleetStore()
    .activeMachines.map((m) => ({ id: m.id, name: m.displayName || m.hostname || m.id, online: !!m.online }))
}

export const mockActionGrant = {
  async request(taskId: string, method: 'GET' | 'PUT' | 'DELETE', body?: ActionGrantRequest): Promise<ActionGrantView | null> {
    if (method === 'PUT' && body) {
      grants.set(taskId, { id: `ag_${taskId}`, machinesAll: true, machines: ownedMachines(), agents: [], tiers: [], createdAt: new Date().toISOString() })
    } else if (method === 'DELETE') {
      grants.delete(taskId)
    } else if (method === 'GET' && !grants.has(taskId) && typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockGrant') === '1') {
      grants.set(taskId, { id: `ag_${taskId}`, machinesAll: true, machines: ownedMachines(), agents: [], tiers: [], createdAt: new Date().toISOString() })
    }
    return grants.get(taskId) ?? null
  },
  /** 新建行动随带授权（mock 的新建行动用）。 */
  seed(taskId: string): void {
    grants.set(taskId, { id: `ag_${taskId}`, machinesAll: true, machines: ownedMachines(), agents: [], tiers: [], createdAt: new Date().toISOString() })
  },
}

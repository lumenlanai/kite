// 移除旧电脑 / 合并到新电脑的演示服务（仅 dev + mock；?mockIdentity= 的取值见 config.ts）。
// 行为对齐真实接口：预览给出条数与指纹；执行成功后机群里那台电脑真的消失；各类失败走同一套错误码。
import { config } from './config'
import { MachineIdentityError } from './machineIdentity'
import { useFleetStore } from '../stores/fleet'
import type { DecisionView } from '../wire/events'
import type { MachineBrief, MergePreview, RemovalPreview } from '../wire/machineIdentity'

const flags = () => new Set(config.mockIdentity.split(',').map((x) => x.trim()).filter(Boolean))
const wait = <T>(v: T, ms = 120) => new Promise<T>((r) => setTimeout(() => r(v), ms))

function brief(id: string): MachineBrief {
  const m = useFleetStore().machines.find((x) => x.id === id)
  if (!m) throw new MachineIdentityError('target_not_found', 404)
  return { id, name: m.displayName || m.hostname || id, online: m.online, lastSeen: m.offlineSince || m.lastSeen }
}

function removalOf(id: string): RemovalPreview {
  const machine = brief(id)
  const fleet = useFleetStore()
  const self = fleet.machines.find((x) => x.id === id)
  const successor = self?.hostname ? fleet.machines.find((x) => x.id !== id && x.online && x.hostname === self.hostname) : undefined
  return {
    machine: { ...machine, possiblyReplacedBy: successor ? brief(successor.id) : null },
    sessions: 3,
    grants: 2,
    attachGrants: flags().has('noAttach') ? 0 : 1,
    credentials: { affected: 1, willExhaust: flags().has('exhaust') ? 1 : 0 },
    delegations: 1,
    previewHash: `ph_${id}`,
  }
}

function mergeOf(from: string, into: string): MergePreview {
  if (flags().has('invalidInto')) throw new MachineIdentityError('merge_invalid_into', 409)
  if (flags().has('foreign')) throw new MachineIdentityError('merge_foreign_token', 409)
  const a = brief(from)
  const b = brief(into)
  if (flags().has('online') || a.online) throw new MachineIdentityError('machine_online', 409)
  return {
    from: a,
    into: b,
    carry: { sessions: 3, grants: 2, delegations: 1, commandRules: 4 },
    conflicts: flags().has('noConflict') ? [] : [{ kind: 'delegation' }, { kind: 'command_rule' }],
    previewHash: `ph_${from}_${into}`,
  }
}

function dropMachine(id: string) {
  const fleet = useFleetStore()
  fleet.machines = fleet.machines.filter((x) => x.id !== id)
}

function guard() {
  const f = flags()
  if (f.has('stale')) throw new MachineIdentityError('preview_stale', 409)
  if (f.has('fail')) throw new MachineIdentityError('request_unavailable', 503)
  if (f.has('online')) throw new MachineIdentityError('machine_online', 409)
}

// 演示的两张卡：离线的旧电脑 PC-OLD-1 移除、PC-OLD-2 合并到在线的 PC-A。
export const MOCK_REMOVAL_CARD_ID = 'mr_mock_1'
export const MOCK_MERGE_CARD_ID = 'mg_mock_1'
const cardStatus: Record<string, DecisionView['status']> = {}

export const mockIdentityApi = {
  async removalPreview(id: string): Promise<RemovalPreview> {
    if (flags().has('online')) throw new MachineIdentityError('machine_online', 409)
    return wait(removalOf(id))
  },
  async remove(id: string): Promise<{ already: boolean }> {
    await wait(null, 300)
    if (flags().has('gone')) return { already: true }
    guard()
    dropMachine(id)
    return { already: false }
  },
  async mergePreview(from: string, into: string): Promise<MergePreview> {
    return wait(mergeOf(from, into))
  },
  async merge(from: string, _into: string): Promise<{ already: boolean }> {
    await wait(null, 300)
    if (flags().has('merged')) return { already: true }
    guard()
    dropMachine(from)
    return { already: false }
  },
  cards(): DecisionView[] {
    if (!flags().has('cards')) return []
    const fleet = useFleetStore()
    const out: DecisionView[] = []
    const has = (id: string) => fleet.machines.some((m) => m.id === id)
    const asker: DecisionView['asker'] = { kind: 'agent', name: 'Claude Code' }
    if (has('PC-OLD-1')) {
      out.push({
        id: MOCK_REMOVAL_CARD_ID, kind: 'machine_removal', status: cardStatus[MOCK_REMOVAL_CARD_ID] ?? 'pending', question: '', asker,
        createdAt: new Date(Date.now() - 4 * 60_000).toISOString(), machineRemoval: removalOf('PC-OLD-1'),
      })
    }
    if (has('PC-OLD-2') && has('PC-A')) {
      out.push({
        id: MOCK_MERGE_CARD_ID, kind: 'machine_merge', status: cardStatus[MOCK_MERGE_CARD_ID] ?? 'pending', question: '', asker,
        createdAt: new Date(Date.now() - 9 * 60_000).toISOString(), machineMerge: mergeOf('PC-OLD-2', 'PC-A'),
      })
    }
    return out
  },
  async answer(id: string, action: 'confirm' | 'reject'): Promise<DecisionView | null> {
    await wait(null, 300)
    if (action === 'confirm') {
      if (id === MOCK_REMOVAL_CARD_ID) {
        if (flags().has('gone')) cardStatus[id] = 'answered'
        else { guard(); dropMachine('PC-OLD-1') }
      } else {
        if (!flags().has('merged')) { guard(); dropMachine('PC-OLD-2') }
      }
    }
    cardStatus[id] = 'answered'
    const card = mockIdentityApi.cards().find((d) => d.id === id)
    const base = card ?? ({ id, kind: id.startsWith('mr_') ? 'machine_removal' : 'machine_merge', question: '', createdAt: new Date().toISOString() } as DecisionView)
    return { ...base, status: 'answered', answeredBy: 'user', answeredAt: new Date().toISOString(), answer: action }
  },
}

// 仅本地调试页（pnpm dev + mock）：电脑用途与「没结束的会话」的示例服务端。
// 语义对齐服务端（DEV-D 接口定稿）：预置三条不可删 / 不可改名、只能开关「不派活」；同账号名字唯一；
// 删除先预览再凭票确认、确认幂等；任一用途「不派活」即不派；改完把结果写回机群里的电脑（真服务端是广播机群帧）。
// 刷新即回到示例原样。prod 构建里 config.mock 是死常量 false，整份会被摇掉。
import { useFleetStore } from '../stores/fleet'
import { locale } from '../i18n'
import type { Machine, MachinePurpose } from '../wire/view'
import type { DeletePreview, PurposeRow, UnfinishedList, UnfinishedSession } from './machinePurposes'
import { PurposeApiError } from './machinePurposes'

// i18n-allow-block: dev-only sample purposes; the three presets are labelled per language by the UI from `preset`.
const en = locale.value === 'en'
export const MOCK_PRESETS: MachinePurpose[] = [
  { id: 'p-dev', name: en ? 'Dev machine' : '开发机', preset: 'dev', noDispatch: false },
  { id: 'p-env', name: en ? 'Environment' : '环境机', preset: 'env', noDispatch: true },
  { id: 'p-prod', name: en ? 'Production' : '生产机', preset: 'prod', noDispatch: true },
]
export const MOCK_CI: MachinePurpose = { id: 'u-ci', name: en ? 'CI' : 'CI 机', preset: '', noDispatch: false }
const MOCK_DEMO: MachinePurpose = { id: 'u-demo', name: en ? 'Demo' : '演示机', preset: '', noDispatch: false }
// i18n-allow-block-end

const purposes: MachinePurpose[] = [...MOCK_PRESETS, MOCK_CI, MOCK_DEMO].map((p) => ({ ...p }))
let seq = 0

const byId = (id: string) => purposes.find((p) => p.id === id)
const nameOf = (m: Machine) => m.displayName || m.hostname || m.id
const norm = (s: string) => s.trim().toLowerCase()

/** 把当前用途表写回机群里每台电脑身上带的那份（名字、开关都可能变了），并重算可不可派活。 */
function refresh() {
  const fleet = useFleetStore()
  for (const m of fleet.machines) {
    if (m.purposesUnknown) continue
    const ids = (m.purposes ?? []).map((p) => p.id)
    assign(m, ids)
  }
}
function assign(m: Machine, ids: string[]) {
  m.purposes = ids.map(byId).filter((p): p is MachinePurpose => !!p).map((p) => ({ ...p }))
  m.dispatchable = !m.purposes.some((p) => p.noDispatch)
}
function machinesOf(id: string): Machine[] {
  return useFleetStore().machines.filter((m) => (m.purposes ?? []).some((p) => p.id === id))
}

export async function listPurposes(): Promise<PurposeRow[]> {
  return purposes.map((p) => ({ ...p, machineIds: machinesOf(p.id).map((m) => m.id) }))
}

export async function createPurpose(name: string, noDispatch: boolean): Promise<MachinePurpose> {
  const n = name.trim()
  if (!n) throw new PurposeApiError('invalid_name', 400)
  if (purposes.some((p) => norm(p.name) === norm(n))) throw new PurposeApiError('purpose_name_taken', 409)
  const p: MachinePurpose = { id: `u-new-${++seq}`, name: n, preset: '', noDispatch }
  purposes.push(p)
  return { ...p }
}

export async function patchPurpose(id: string, patch: { name?: string; noDispatch?: boolean }): Promise<MachinePurpose> {
  const p = byId(id)
  if (!p) throw new PurposeApiError('purpose_not_found', 404)
  if (patch.name !== undefined) {
    if (p.preset) throw new PurposeApiError('purpose_preset_locked', 409)
    const n = patch.name.trim()
    if (!n) throw new PurposeApiError('invalid_name', 400)
    if (purposes.some((x) => x.id !== id && norm(x.name) === norm(n))) throw new PurposeApiError('purpose_name_taken', 409)
    p.name = n
  }
  if (patch.noDispatch !== undefined) p.noDispatch = patch.noDispatch
  refresh()
  return { ...p }
}

function affectedOf(id: string) {
  const machines = machinesOf(id)
  const becomes = machines.filter((m) => (m.purposes ?? []).every((p) => p.id === id || !p.noDispatch) && byId(id)?.noDispatch)
  return {
    affectedMachines: machines.map((m) => ({ id: m.id, name: nameOf(m) })),
    becomesDispatchable: becomes.map((m) => ({ id: m.id, name: nameOf(m) })),
  }
}
const ticketOf = (id: string) => `${id}:${affectedOf(id).affectedMachines.map((m) => m.id).sort().join(',')}`

export async function previewDeletePurpose(id: string): Promise<DeletePreview> {
  const p = byId(id)
  if (!p) throw new PurposeApiError('purpose_not_found', 404)
  if (p.preset) throw new PurposeApiError('purpose_preset_locked', 409)
  return { purpose: { ...p }, ...affectedOf(id), ticket: ticketOf(id) }
}

export async function deletePurpose(id: string, ticket: string): Promise<void> {
  const p = byId(id)
  if (!p) return // 已经删掉了：再确认一次同样成功
  if (p.preset) throw new PurposeApiError('purpose_preset_locked', 409)
  if (ticket !== ticketOf(id)) throw new PurposeApiError('preview_stale', 409)
  for (const m of machinesOf(id)) assign(m, (m.purposes ?? []).map((x) => x.id).filter((x) => x !== id))
  purposes.splice(purposes.indexOf(p), 1)
}

export async function setMachinePurposes(machineId: string, ids: string[]): Promise<void> {
  const m = useFleetStore().machines.find((x) => x.id === machineId)
  if (!m) throw new PurposeApiError('machine_not_found', 404)
  if (ids.some((id) => !byId(id))) throw new PurposeApiError('purpose_not_found', 404)
  m.purposesUnknown = undefined
  assign(m, [...new Set(ids)])
}

export async function listUnfinished(machineId: string): Promise<UnfinishedList> {
  const fleet = useFleetStore()
  const m = fleet.machines.find((x) => x.id === machineId)
  if (!m) throw new PurposeApiError('machine_not_found', 404)
  const running = fleet.sessionsOf(machineId, null).filter((s) => s.running)
  const blockers = m.upgradeBlockers ?? []
  const rows: UnfinishedSession[] = running
    .map((s) => ({
      sessionId: s.id,
      title: s.title,
      agent: s.agent,
      model: s.model,
      effort: s.effort,
      startedAt: s.startedAt,
      running: true,
      action: s.action ? { id: s.action.id } : undefined,
      navigable: true,
      blocksUpdate: blockers.some((b) => b.sessionId === s.id),
      blockReason: blockers.find((b) => b.sessionId === s.id)?.reason,
      ...(m.updateState ? { activity: blockers.some((b) => b.sessionId === s.id) ? 'working' as const : 'idle' as const, afterUpdate: s.kind === 'shell' ? 'not_resumed' as const : 'auto_resume' as const, ...(s.kind === 'shell' ? { notResumedReason: 'shell' as const } : {}) } : {}),
    }))
    .sort((a, b) => (a.startedAt < b.startedAt ? 1 : -1))
  return {
    machineId,
    online: m.online,
    blockersKnown: !!m.upgradeBlockersKnown,
    updateBlockers: blockers.map((b) => ({ ...b, session: rows.find((r) => r.sessionId === b.sessionId) })),
    sessions: rows,
  }
}

/** 示例里结束了一个会话：把它从各台电脑的「拦住更新」清单里去掉（真服务端由接入程序的下一次心跳带回新清单）。 */
export function dropMockBlocker(sessionId: string) {
  for (const m of useFleetStore().machines) {
    if (!m.upgradeBlockers?.some((b) => b.sessionId === sessionId)) continue
    m.upgradeBlockers = m.upgradeBlockers.filter((b) => b.sessionId !== sessionId)
    if (m.upgradeWaitingSessions !== undefined) m.upgradeWaitingSessions = m.upgradeBlockers.length
  }
}

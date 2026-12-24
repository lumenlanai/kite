// 本地调试（mock）用的「对话中换权限」服务：照 relay 的 permission_request.go 演示同一套规矩。
// 只在 dev + mock 下动态 import 进来，生产构建里整块摇树掉。
// 预览场景 preview/scenes/permission.ts 定初始样子；页面上 window.__KITE_MOCK_PERMISSION__(场景) 可以现场切换（几何门用，量切换前后布局不变）。
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import type { AgentCaps, RuntimeOptions } from '../wire/events'
import type { SessionPermissionControl, SessionPermissionRequest } from '../wire/permission'
import type { Session } from '../wire/view'
import type { PermissionSwitchResult, PermissionWrite } from './permissionSwitch'

const SID = 's_lead'
const MODES = { permissionModes: ['default', 'manual', 'acceptEdits', 'plan', 'auto', 'dontAsk', 'bypassPermissions'], autoApproval: 'auto' as const }
const INFO: AgentCaps['permissionModeInfo'] = [
  { mode: 'manual', kind: 'ask', native: 'manual' },
  { mode: 'acceptEdits', kind: 'accept_edits', native: 'acceptEdits' },
  { mode: 'plan', kind: 'plan', native: 'plan' },
  { mode: 'auto', kind: 'auto', native: 'auto' },
  { mode: 'dontAsk', kind: 'no_prompt', native: 'dontAsk' },
  { mode: 'bypassPermissions', kind: 'allow_all', native: 'bypassPermissions' },
]
let seq = 0
let busy = false

const find = (sid: string) => useFleetStore().sessions.find((x) => x.id === sid)
const put = (s: Session, control: SessionPermissionControl | undefined, permission: string, tracked = true) => {
  const runtimeOptions: RuntimeOptions = { source: 'startup', at: s.startedAt, ...s.runtimeOptions, permission, permissionLive: permission, permissionTracked: tracked }
  useFleetStore().upsertSession({ ...s, startedBy: useAuthStore().user?.id, permissionControl: control, runtimeOptions })
}
const request = (over: Partial<SessionPermissionRequest>): SessionPermissionRequest => ({ requestId: `pr_mock_${++seq}`, mode: 'manual', from: 'auto', when: 'after_turn', state: 'queued', at: new Date().toISOString(), ...over })

function scene(name: string) {
  const s = find(SID)
  const machine = useFleetStore().machines.find((m) => m.id === s?.machineId)
  const agent = machine?.agents.find((a) => a.name === s?.agent)
  if (!s || !machine || !agent) return
  agent.caps = { ...agent.caps, ...MODES, permissionModeInfo: INFO } as AgentCaps
  machine.supportedAgents ??= [{ name: agent.name, vendor: agent.vendor, display: 'Claude Code', installed: true }]
  machine.owned = name !== 'shared'
  busy = name === 'busy'
  const ready: SessionPermissionControl = { approved: 'auto', available: true }
  const pending = s.permissionControl?.pending
  switch (name) {
    case 'none': return put(s, undefined, '')
    case 'old': return put(s, undefined, 'auto')
    case 'default': return put(s, { ...ready, approved: 'default' }, 'auto')
    case 'start': return put(s, { ...ready, approved: 'plan' }, 'plan', false)
    case 'custom': return useFleetStore().upsertSession({ ...s, permissionControl: ready, runtimeOptions: { ...s.runtimeOptions!, permission: 'auto', permissionLive: 'custom', permissionTracked: true } })
    case 'queued': return put(s, { ...ready, pending: request({}) }, 'auto')
    case 'applying': return put(s, { ...ready, pending: request({ state: 'applying' }) }, 'auto')
    case 'offline': return put(s, { ...ready, blocked: 'machine_offline' }, 'auto')
    case 'applied': return put(s, { ...ready, approved: 'manual', last: { ...(pending ?? request({})), state: 'applied' } }, 'manual')
    case 'failed': return put(s, { ...ready, last: { ...(pending ?? request({})), state: 'failed', reason: 'permission_mode_unavailable' } }, 'auto')
    default: return put(s, ready, 'auto')
  }
}

export function seedPermission(name: string) {
  scene(name)
  ;(window as unknown as { __KITE_MOCK_PERMISSION__?: typeof scene }).__KITE_MOCK_PERMISSION__ = scene
}

export async function mockRequestPermission(sid: string, body: PermissionWrite): Promise<PermissionSwitchResult> {
  const s = find(sid)
  const control = s?.permissionControl
  if (!s || !control?.available) return { ok: false, reason: 'resume_unsupported' }
  if (control.pending?.state === 'applying') return { ok: false, reason: 'switch_in_progress' }
  const needs = busy ? [{ kind: 'interrupt' }, { kind: 'background', count: 2 }, { kind: 'queued', count: 1 }] : []
  if (body.when === 'now' && needs.some((n) => !body.acknowledge?.includes(n.kind))) return { ok: false, reason: 'acknowledgement_required', needs }
  const from = control.pending?.from ?? control.approved
  const next = request({ ...body, from, state: body.when === 'now' ? 'applying' : 'queued', ...(control.pending ? { requestId: control.pending.requestId } : {}) })
  put(s, { ...control, pending: next }, from)
  if (next.state === 'applying') {
    setTimeout(() => {
      const cur = find(sid)
      if (cur?.permissionControl?.pending?.requestId === next.requestId) put(cur, { approved: next.mode, available: true, last: { ...next, state: 'applied' } }, next.mode)
    }, 1400)
  }
  return { ok: true, request: next }
}

export async function mockCancelPermission(sid: string, requestId: string): Promise<PermissionSwitchResult> {
  const s = find(sid)
  const pending = s?.permissionControl?.pending
  if (!s || pending?.requestId !== requestId || pending.state !== 'queued') return { ok: false, reason: 'switch_in_progress' }
  const done: SessionPermissionRequest = { ...pending, state: 'cancelled' }
  put(s, { ...s.permissionControl!, pending: undefined, last: done }, pending.from)
  return { ok: true, request: done }
}

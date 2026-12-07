// 本地调试（mock）用的「对话中途换模型」服务：照 relay 的切换槽（session_switch.go）演示同一套规矩——
// 提请 → 忙时排队 / 不忙开始生效 → 生效结果；排队中再提请会合并；只有排队中的能撤。
// 只在 dev + mock 下通过动态 import 进来，生产构建里整块摇树掉。
// ?switchDemo=<fail|partial|unconfirmed|late|hold|reject>：
//   fail 换不成（没有这个模型）；partial 模型换上了、深度没生效；unconfirmed 没能确认，几秒后迟到回显把它改成已换；
//   hold 一直停在「这一轮结束后换」；reject 提请就被拒（电脑离线）。缺省：正常换成功。
import { useFleetStore } from '../stores/fleet'
import type { SwitchRequest, SwitchValues, Session } from '../wire/view'
import type { SwitchResult, SwitchWrite } from './sessionSwitch'

const DEMO = new URLSearchParams(location.search).get('switchDemo') ?? ''
const APPLYING_MS = 1400
const timers = new Map<string, ReturnType<typeof setTimeout>>()
let seq = 0

function find(sessionId: string): Session | undefined {
  return useFleetStore().sessions.find((x) => x.id === sessionId)
}

function put(s: Session, patch: Partial<Session>) {
  useFleetStore().upsertSession({ ...s, ...patch })
}

function current(s: Session): SwitchValues {
  return { model: s.runtimeOptions?.model ?? s.model, effort: s.runtimeOptions?.effort ?? s.effort }
}

function settle(sessionId: string, requestId: string, state: SwitchRequest['state'], extra: Partial<SwitchRequest> = {}) {
  const s = find(sessionId)
  const p = s?.pendingSwitch
  if (!s || !p || p.requestId !== requestId) return
  const last: SwitchRequest = { ...p, ...extra, state, at: new Date().toISOString() }
  const patch: Partial<Session> = { pendingSwitch: undefined, lastSwitch: last }
  if (state === 'applied' || state === 'partial') {
    const model = p.target.model ?? current(s).model ?? ''
    // 核实过没有深度可调的模型（mock 里是 Haiku）：换上之后没有深度，与真服务端回来的快照同形。
    const effort = state === 'partial' || /haiku/i.test(model) ? undefined : (p.target.effort ?? current(s).effort)
    patch.runtimeOptions = { model, ...(effort ? { effort } : {}), source: 'user_switch', at: last.at }
    patch.model = model
    patch.effort = effort
  }
  put(s, patch)
}

function start(sessionId: string, requestId: string) {
  const s = find(sessionId)
  const p = s?.pendingSwitch
  if (!s || !p) return
  put(s, { pendingSwitch: { ...p, state: 'applying', at: new Date().toISOString() } })
  clearTimeout(timers.get(sessionId))
  timers.set(sessionId, setTimeout(() => {
    if (DEMO === 'fail') settle(sessionId, requestId, 'failed', { reason: 'model_not_listed' })
    else if (DEMO === 'partial') settle(sessionId, requestId, 'partial', { notes: { effortSkipped: true } })
    else if (DEMO === 'unconfirmed' || DEMO === 'late') {
      settle(sessionId, requestId, 'unconfirmed')
      if (DEMO === 'late') {
        timers.set(sessionId, setTimeout(() => {
          const cur = find(sessionId)
          const l = cur?.lastSwitch
          if (!cur || !l || l.requestId !== requestId) return
          const model = l.target.model ?? current(cur).model ?? ''
          const effort = /haiku/i.test(model) ? undefined : (l.target.effort ?? current(cur).effort)
          put(cur, { lastSwitch: { ...l, state: 'applied' }, model, effort, runtimeOptions: { model, ...(effort ? { effort } : {}), source: 'user_switch', at: new Date().toISOString() } })
        }, 3500))
      }
    } else settle(sessionId, requestId, 'applied', { notes: undefined })
  }, APPLYING_MS))
}

export async function mockRequestSwitch(sessionId: string, body: SwitchWrite): Promise<SwitchResult> {
  const s = find(sessionId)
  if (!s || !s.switchModel?.available) return { ok: false, reason: 'switch_unsupported' }
  if (s.endedAt) return { ok: false, reason: 'session_ended' }
  if (s.switchModel.blocked === 'machine_offline' || DEMO === 'reject') return { ok: false, reason: 'machine.offline' }
  if (s.pendingSwitch?.state === 'applying') return { ok: false, reason: 'switch_in_progress', request: s.pendingSwitch }
  const cur = current(s)
  if (body.model && body.model !== cur.model && !body.acknowledgeQualityImpact) return { ok: false, reason: 'acknowledgement_required' }
  const merged = s.pendingSwitch?.state === 'queued'
  const base = s.pendingSwitch
  const target: SwitchValues = { ...(base?.target ?? {}), ...(body.model ? { model: body.model } : {}), ...(body.effort ? { effort: body.effort } : {}) }
  const busy = s.running
  const request: SwitchRequest = {
    requestId: base?.requestId ?? `sw_mock_${++seq}`,
    state: busy ? 'queued' : 'applying',
    target,
    before: base?.before ?? cur,
    at: new Date().toISOString(),
  }
  put(s, { pendingSwitch: request })
  if (DEMO === 'hold') return { ok: true, request: { ...request, state: 'queued' }, merged }
  if (busy) {
    // 演示：这一轮 2.5 秒后结束，随后开始生效。
    clearTimeout(timers.get(sessionId))
    timers.set(sessionId, setTimeout(() => start(sessionId, request.requestId), 2500))
  } else start(sessionId, request.requestId)
  return { ok: true, request, merged }
}

export async function mockCancelSwitch(sessionId: string, requestId: string): Promise<SwitchResult> {
  const s = find(sessionId)
  const p = s?.pendingSwitch
  if (!s || !p || p.requestId !== requestId) return { ok: false, reason: 'not_cancelable' }
  if (p.state !== 'queued') return { ok: false, reason: 'not_cancelable', request: p }
  clearTimeout(timers.get(sessionId))
  const request: SwitchRequest = { ...p, state: 'canceled', at: new Date().toISOString() }
  put(s, { pendingSwitch: undefined, lastSwitch: request })
  return { ok: true, request, merged: false }
}

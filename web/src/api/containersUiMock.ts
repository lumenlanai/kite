// 容器界面的开发演示数据，响应形状与正式接口相同（列表是 {containers}，
// 新建是 201 {container}，报价是 {confirmationToken, expiresAt, ask}……），网页客户端走和真 relay 同一套应答处理。
// 契约部分（状态示例、能力位场景）见 containersMock.ts。
import { mockContainerStates } from './containersMock'
import { useContainersStore } from '../stores/containers'
import { useWebCapsStore } from '../stores/webCaps'
import { containerApprovalHook } from '@lumenlanai/kite-web/hooks'
import type { ContainerState } from '../wire/events'

export interface MockReply {
  status: number
  data: Record<string, unknown>
}
const ok = (data: Record<string, unknown>, status = 200): MockReply => ({ status, data })
const fail = (status: number, error: string, extra: Record<string, unknown> = {}): MockReply => ({ status, data: { error, ...extra } })

/** 夹具或前一次操作已经往仓里放了数据就按它们答，免得演示数据把它们盖住。托管运行（purpose=run）与已释放的不列。 */
function listed(): ContainerState[] {
  const cur = useContainersStore().list
  // ?containerSeed=none：一台容器都没有（新建流程要从空仓开始时用）。
  if (new URLSearchParams(location.search).get('containerSeed') === 'none') return cur
  return cur.length ? cur : mockContainerStates.filter((x) => x.state !== 'released' && x.purpose === 'interactive')
}

const removeTokens = new Set<string>()
// 同一个幂等键重发回原记录。
const created = new Map<string, ContainerState>()

const IN_USE = ['starting', 'running', 'idle', 'saving']
/** 演示里的「过一会儿到下一个状态」：只在这一台还停在预期状态时才推进，中途被别的操作改过就不动。 */
function later(id: string, from: string, to: Partial<ContainerState> & { state: string }, ms = 2500) {
  setTimeout(() => {
    const store = useContainersStore()
    const cur = store.get(id)
    if (cur?.state === from) store.apply({ ...cur, ...to })
  }, ms)
}

export function mockContainerRequest(method: string, path: string, body: Record<string, unknown> = {}): MockReply {
  const store = useContainersStore()
  if (method === 'GET' && path === '/containers') return ok({ containers: listed() })

  if (method === 'POST' && path === '/containers') {
    const key = String(body.idempotencyKey ?? '')
    // 名字由 relay 取默认名：智能体显示名 + 这个账号同一家里没被用过的最小正整数（两种语言相同）。
    const agent = String(body.agent ?? '')
    const channel = String(body.channel ?? '')
    const caps = useWebCapsStore()
    const cap = caps.containerAgents.find((a) => a.agent === agent)
    if (!key || !cap || !['platform', 'byok'].includes(channel)) return fail(400, 'invalid_arguments')
    const again = created.get(key)
    if (again) return ok({ container: again })
    if (!cap.channels.includes(channel)) return fail(409, 'container_channel_unsupported')
    if (channel === 'platform' && !caps.containerPlatform) return fail(409, 'container_channel_unavailable')
    const base = agent === 'opencode' ? 'OpenCode' : 'DSH'
    const used = new Set(store.list.filter((x) => x.agent === agent).map((x) => x.name))
    let n = 1
    while (used.has(`${base} ${n}`)) n++
    const c: ContainerState = {
      containerId: `dc_mock_new_${Math.random().toString(36).slice(2, 6)}`, name: `${base} ${n}`, agent, channel: channel as 'platform' | 'byok',
      purpose: 'interactive', state: 'stopped', blocksCharged: 0,
    }
    created.set(key, c)
    store.apply(c)
    return ok({ container: c }, 201)
  }

  const discard = /^\/containers\/([^/]+)\/discard-empty$/.exec(path)
  if (method === 'POST' && discard) {
    const cur = store.get(decodeURIComponent(discard[1]))
    if (!cur) return fail(404, 'not_found')
    if (cur.state === 'released') return ok({ container: cur })
    if (cur.state !== 'stopped' || created.get(String(body.createIdempotencyKey ?? ''))?.containerId !== cur.containerId) return fail(409, 'container_not_stopped', { containerId: cur.containerId })
    const next: ContainerState = { ...cur, state: 'released' }
    store.apply(next)
    return ok({ container: next })
  }

  // 云电脑开机 / 重启 / 改名（containerPower）。
  const power = /^\/containers\/([^/]+)\/(start|restart)$/.exec(path)
  if (method === 'POST' && power) {
    const cur = store.get(decodeURIComponent(power[1]))
    if (!cur || cur.purpose !== 'interactive' || cur.state === 'released') return fail(404, 'not_found')
    if (power[2] === 'restart') {
      if (!['running', 'idle', 'lost'].includes(cur.state)) return fail(409, 'container_busy', { containerId: cur.containerId })
      const next: ContainerState = { ...cur, state: 'saving', restarting: true, idleDeadline: undefined }
      store.apply(next)
      later(cur.containerId, 'saving', { state: 'starting', restarting: false })
      later(cur.containerId, 'starting', { state: 'running' }, 5500)
      return ok({ container: next }, 202)
    }
    if (!['stopped', 'start_failed'].includes(cur.state)) return fail(409, 'container_not_stopped', { containerId: cur.containerId })
    const busy = store.list.find((c) => c.containerId !== cur.containerId && IN_USE.includes(c.state))
    if (busy) return fail(409, 'container_busy', { containerId: busy.containerId })
    const denied = containerApprovalHook()?.mockBeforeStart?.(cur.channel)
    if (denied) return denied
    const next: ContainerState = { ...cur, state: 'starting', code: undefined }
    store.apply(next)
    later(cur.containerId, 'starting', { state: 'running' })
    return ok({ container: next }, 202)
  }
  const rename = /^\/containers\/([^/]+)$/.exec(path)
  if (method === 'PATCH' && rename) {
    const cur = store.get(decodeURIComponent(rename[1]))
    if (!cur || cur.purpose !== 'interactive' || cur.state === 'released') return fail(404, 'not_found')
    const name = String(body.name ?? '').trim()
    if (!name || [...name].length > 40) return fail(400, 'invalid_arguments')
    if (store.list.some((c) => c.containerId !== cur.containerId && c.name === name)) return fail(409, 'container_name_taken')
    const next: ContainerState = { ...cur, name, nameCustom: true }
    store.apply(next)
    return ok({ container: next })
  }

  const act = /^\/containers\/([^/]+)\/(stop|remove\/preview)$/.exec(path)
  if (method === 'POST' && act) {
    const cur = store.get(decodeURIComponent(act[1]))
    if (!cur || cur.purpose !== 'interactive' || cur.state === 'released') return fail(404, 'not_found')
    if (act[2] === 'stop') {
      if (!['running', 'idle', 'starting'].includes(cur.state)) return ok({ container: cur })
      const next: ContainerState = { ...cur, state: 'saving', idleDeadline: undefined }
      store.apply(next)
      later(cur.containerId, 'saving', { state: 'stopped', savedAt: Date.now(), savedBytes: 4096 })
      return ok({ container: next }, 202)
    }
    if (['starting', 'running', 'idle', 'saving'].includes(cur.state)) return fail(409, 'container_not_stopped', { containerId: cur.containerId })
    const confirmationToken = `mock-rm-${cur.containerId}`
    removeTokens.add(confirmationToken)
    return ok({ confirmationToken, expiresAt: Date.now() + 10 * 60_000, savedBytes: cur.savedBytes ?? 0 })
  }
  const del = /^\/containers\/([^/]+)$/.exec(path)
  if (method === 'DELETE' && del) {
    const cur = store.get(decodeURIComponent(del[1]))
    if (!cur || cur.purpose !== 'interactive' || cur.state === 'released') return fail(404, 'not_found')
    if (!removeTokens.has(String(body.confirmationToken ?? '')) || body.confirmationToken !== `mock-rm-${cur.containerId}`) return fail(400, 'invalid_confirmation')
    if (['starting', 'running', 'idle', 'saving'].includes(cur.state)) return fail(409, 'container_not_stopped', { containerId: cur.containerId })
    const next: ContainerState = { ...cur, state: 'released' }
    store.apply(next)
    return ok({ container: next })
  }

  const m = /^\/containers\/([^/]+)\/(export|restore)$/.exec(path)
  if (method === 'POST' && m) {
    const cur = store.get(decodeURIComponent(m[1]))
    if (!cur || cur.purpose !== 'interactive' || cur.state === 'released') return fail(404, 'not_found')
    if (m[2] === 'export') {
      if (!['stopped', 'archived'].includes(cur.state)) return fail(409, 'container_not_stopped', { containerId: cur.containerId })
      if (!cur.savedAt && cur.state !== 'archived') return fail(404, 'not_found')
      return ok({ url: `${location.origin}/e2e/container.html?exported=${cur.containerId}`, expiresAt: Date.now() + 15 * 60_000 })
    }
    if (cur.state === 'stopped') return ok({ container: cur })
    if (cur.state !== 'archived') return fail(409, 'container_not_stopped', { containerId: cur.containerId })
    const next: ContainerState = { ...cur, state: 'stopped', code: undefined, archiveDeadline: undefined }
    store.apply(next)
    return ok({ container: next })
  }

  return fail(404, 'not_found')
}

/** 演示里的「开对话」：已有另一台没停的就回 container_busy（带那一台的名字由界面查仓），否则这一台进入准备中。返回空串表示受理。 */
export function mockStartContainer(id: string): { code: string; containerId?: string } {
  const store = useContainersStore()
  const cur = store.get(id)
  if (!cur || cur.state === 'released') return { code: 'not_found' }
  if (cur.state === 'archived') return { code: 'container_archived' }
  if (cur.state === 'saving') return { code: 'container_not_stopped', containerId: id }
  const busy = store.list.find((c) => c.containerId !== id && ['starting', 'running', 'idle', 'saving'].includes(c.state))
  if (busy) return { code: 'container_busy', containerId: busy.containerId }
  if (cur.channel === 'platform' && !useWebCapsStore().containerPlatform) return { code: 'container_channel_unavailable' }
  if (cur.state !== 'running' && cur.state !== 'idle') store.apply({ ...cur, state: 'starting', code: undefined })
  return { code: '' }
}

// 连接账号的示例数据（仅 dev 的 mock 模式）：改的是 pluginsMock 里的那一项，状态怎么变与真接口一致。
// 填的内容里带 bad 演示「对方不认」，带 offline 演示「暂时连不上」（规则在 vaultMock）；客户端 ID 填 busy 演示「有人正用着原来的应用」。
import { PluginApiError, type ConnectAppInput, type ConnectSecretUse, type PluginDisconnected, type PluginKeyRef } from './plugins'
import { mockPluginById } from './pluginsMock'
import { mockVault } from './vaultMock'
import type { PluginConnection, PluginView } from '../wire/plugins'

type Outcome = NonNullable<PluginConnection['lastOutcome']>
const wait = (ms = 160) => new Promise((r) => setTimeout(r, ms))
/** 重新连接没做成时，原来的连接照旧。 */
const before = new Map<string, PluginConnection>()
let seq = 0
let revoked: PluginDisconnected['remoteRevoked'] = 'done'
/** 预览场景定下「断开时对方网站那边有没有一并取消」。 */
export function setMockRevoke(next: typeof revoked): void { revoked = next }
let key: PluginKeyRef | undefined
let keyMs = 0
/** 预览场景定下保管应用里的那一把，以及多久才答；不给就是连不上。 */
export function setMockKey(next?: PluginKeyRef, ms = 0): void { key = next; keyMs = ms }
function find(id: string): PluginView {
  const p = mockPluginById(id)
  if (!p) throw new PluginApiError('not_found', 404)
  return p
}
function connected(p: PluginView, c: Partial<PluginConnection>): void {
  p.credentialState = 'ready'
  p.connection = { status: 'connected', connectedAt: new Date().toISOString(), account: 'lin-demo', ...c }
}

export const mockConnect = {
  async start(id: string, methodId: string) {
    await wait(260)
    const p = find(id)
    if (p.connection?.status !== 'authorizing') {
      before.set(id, { ...(p.connection ?? { status: 'not_connected' }) })
      p.connection = { ...p.connection, status: 'authorizing', methodId, flowId: `fl_${++seq}`, lastOutcome: undefined }
    }
    return { authorizeUrl: 'https://auth.example.test/authorize?demo=1', plugin: { ...p } }
  },
  /** 授权有了结果。done = 连上了。 */
  async finish(id: string, outcome: Outcome | 'done'): Promise<PluginView> {
    await wait()
    const p = find(id)
    if (p.connection?.status !== 'authorizing') return { ...p }
    if (outcome === 'done') connected(p, { methodId: p.connection.methodId })
    else p.connection = { ...before.get(id)!, lastOutcome: outcome }
    return { ...p }
  },
  async secret(p: PluginView, methodId: string, use: ConnectSecretUse): Promise<PluginView> {
    await mockVault.use(use).catch((e: { code: string; status: number }) => { throw new PluginApiError(e.code, e.status) })
    const own = mockPluginById(p.installId) ?? { ...p }
    connected(own, { methodId, ...('name' in use ? { vaultItem: { id: 'v_new', name: use.name } } : {}) })
    return { ...own }
  },
  async key(id: string): Promise<PluginKeyRef> {
    find(id)
    await wait(keyMs)
    if (!key) throw new PluginApiError('mcp_endpoint_unreachable', 503)
    return { ...key }
  },
  async disconnect(id: string): Promise<PluginDisconnected> {
    // 保险箱页的示例里有几个插件不在插件列表里，断开时只回结果。
    const p = mockPluginById(id)
    if (!p) return { remoteRevoked: revoked }
    p.connection = { status: 'not_connected' }
    p.credentialState = 'needs_binding'
    return { plugin: { ...p }, remoteRevoked: revoked }
  },
  async saveApp(id: string, input: ConnectAppInput): Promise<PluginView> {
    await wait(300)
    const p = find(id)
    if (input.clientId === 'busy' && !input.confirm) throw new PluginApiError('connect_app_in_use', 409, '', '', undefined, 0, 3)
    p.permissions = { ...p.permissions, connect: p.permissions.connect?.map((m) => (m.id === input.methodId && m.app ? { ...m, app: { ...m.app, ready: true, clientId: input.clientId } } : m)) }
    return { ...p }
  },
}

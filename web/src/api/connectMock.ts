// 连接账号的示例数据（仅 dev 的 mock 模式）：改的是 pluginsMock 里的那一项，状态怎么变与真接口一致。
// 填的内容里带 bad 演示「对方不认」，带 offline 演示「暂时连不上」（规则在 vaultMock）；客户端 ID 填 busy 演示「有人正用着原来的应用」。
import { PluginApiError, type ConnectAppInput, type ConnectSecretUse, type PluginDisconnected, type PluginKeyRef } from './plugins'
import { locale } from '../i18n'
import type { MCPOAuthInput, MCPOAuthResult } from './mcpServices'
import { mockPluginById, mockPluginList, setMockPlugins } from './pluginsMock'
import { mockVault, mockVaultRows } from './vaultMock'
import type { LocalText } from '../wire/events'
import type { PluginConnection, PluginView } from '../wire/plugins'

type Outcome = NonNullable<PluginConnection['lastOutcome']>
const wait = (ms = 160) => new Promise((r) => setTimeout(r, ms))
/** 重新连接没做成时，原来的连接照旧。 */
const before = new Map<string, PluginConnection>()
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
const ACCOUNT = 'lin-demo'
function connected(p: PluginView, c: Partial<PluginConnection>): void {
  p.credentialState = 'ready'
  // 密钥由插件自己拿去用的（云厂商的访问密钥），对方不给账号名。
  const named = p.permissions.connect?.find((m) => m.id === c.methodId)?.recipients[0]?.kind !== 'plugin_per_call'
  p.connection = { status: 'connected', connectedAt: new Date().toISOString(), ...(named ? { account: ACCOUNT } : {}), ...c }
}

// ── 示例授权页（web/sample-authorize.html，只在开发服务器里有）──
// 点完按钮走真实的回调页。回调页开在另一个窗口，那边的示例数据是全新的一份：把结果交回发起授权的窗口，由它改状态，再把它的示例数据带回来接着看。
// 只在窗口之间传，不落盘；发起的窗口已经关了、取消了或换了一次，都没有人应答，回调页照「授权已过期」说。
type Message = { kind: 'result'; state: string; outcome: Outcome | 'done' } | { kind: 'answer'; state: string; installId: string; plugins: PluginView[]; vault: ReturnType<typeof mockVaultRows> }
const open = new Map<string, string>()
let line: BroadcastChannel | undefined
const dial = () => new BroadcastChannel('kite-sample-connect')
function authorizePage(p: PluginView, state: string, scopes: LocalText[] = []): string {
  open.set(state, p.installId)
  if (!line) {
    line = dial()
    line.onmessage = async ({ data }: MessageEvent<Message>) => {
      const installId = data.kind === 'result' ? open.get(data.state) : undefined
      if (data.kind !== 'result' || !installId) return
      open.delete(data.state)
      await mockConnect.finish(installId, data.outcome)
      // 列表里的对象可能带着界面的响应式包装，先变成普通数据再传。
      line!.postMessage(JSON.parse(JSON.stringify({ kind: 'answer', state: data.state, installId, plugins: mockPluginList(), vault: mockVaultRows() } satisfies Message)))
    }
  }
  const say = (x?: LocalText) => (x && (locale.value === 'en' ? x.en : x.zh)) ?? ''
  const url = new URL('/sample-authorize.html', location.origin)
  url.search = new URLSearchParams([['state', state], ['site', say(p.permissions.connectSite ?? p.displayName)], ['name', say(p.displayName)], ...scopes.map((x) => ['scope', say(x)])]).toString()
  return url.href
}
/** 自建服务的登录也走同一张示例授权页。 */
export const startSignIn = (p: PluginView): string => authorizePage(p, `flow_${crypto.randomUUID()}`)

export const mockConnect = {
  async start(id: string, methodId: string) {
    await wait(260)
    const p = find(id)
    if (p.connection?.status !== 'authorizing') {
      before.set(id, { ...(p.connection ?? { status: 'not_connected' }) })
      p.connection = { ...p.connection, status: 'authorizing', methodId, flowId: `flow_${crypto.randomUUID()}`, lastOutcome: undefined }
    }
    const scopes = p.permissions.connect?.find((m) => m.id === methodId)?.scopes?.map((x) => x.label)
    return { authorizeUrl: authorizePage(p, p.connection.flowId!, scopes), plugin: { ...p } }
  },
  /** 授权有了结果。done = 连上了。 */
  async finish(id: string, outcome: Outcome | 'done'): Promise<PluginView> {
    await wait()
    const p = find(id)
    if (p.kind === 'custom_tools') { if (outcome === 'done') p.credentialState = 'ready'; return { ...p } }
    if (p.connection?.status !== 'authorizing') return { ...p }
    open.delete(p.connection.flowId ?? '')
    if (outcome === 'done') {
      connected(p, { methodId: p.connection.methodId })
      mockVault.signedIn(p, ACCOUNT)
    } else p.connection = { ...before.get(id)!, lastOutcome: outcome }
    return { ...p }
  },
  /** 回调页交回来的结果；没有人在等就回空。 */
  async complete(input: MCPOAuthInput): Promise<MCPOAuthResult | null> {
    const outcome = input.error ? (input.error === 'access_denied' ? 'canceled' : 'failed') : input.code === 'sample-short' ? 'scope_short' : 'done'
    const mine = dial()
    try {
      const got = await new Promise<Extract<Message, { kind: 'answer' }> | null>((done) => {
        mine.onmessage = ({ data }: MessageEvent<Message>) => { if (data.kind === 'answer' && data.state === input.state) done(data) }
        mine.postMessage({ kind: 'result', state: input.state, outcome } satisfies Message)
        setTimeout(() => done(null), 2000)
      })
      if (!got) return null
      setMockPlugins(got.plugins)
      mockVaultRows(got.vault)
      const custom = mockPluginById(got.installId)?.kind === 'custom_tools'
      return { serviceId: got.installId, ...(custom ? {} : { installId: got.installId }), outcome }
    } finally { mine.close() }
  },
  async secret(p: PluginView, methodId: string, use: ConnectSecretUse): Promise<PluginView> {
    const own = mockPluginById(p.installId) ?? { ...p }
    const item = await mockVault.use(own, methodId, use).catch((e: { code: string; status: number }) => { throw new PluginApiError(e.code, e.status) })
    connected(own, { methodId, ...(item ? { vaultItem: { id: item.id, name: item.name }, expiresAt: item.expiresAt } : {}) })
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

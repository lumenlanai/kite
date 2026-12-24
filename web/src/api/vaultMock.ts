// 保险箱的示例数据（仅 dev 的 mock 模式）：字段与 wire/vault.ts 一致，同样不带任何值。
// 填的内容里带 bad 演示「对方不认」，带 offline 演示「暂时连不上」；更换时带 moved 演示「插件更新后密钥要送去新的地方」。
// i18n-allow-block: 示例数据，只在开发服务器里存在，生产构建不含
import { fetchKeySupport } from './agentKey'
import { mockPluginById, mockPluginList } from './pluginsMock'
import { sampleVaultType } from './pluginsMockCatalog'
import { VaultError, type VaultCreateInput, type VaultReplaceInput } from './vault'
import { locale } from '../i18n'
import type { LocalText, OpsCredField } from '../wire/events'
import type { ConnectSecretUse } from './plugins'
import type { PluginConnection, PluginView } from '../wire/plugins'
import type { VaultItem, VaultPage, VaultType, VaultUse } from '../wire/vault'

const PAGE = 20
const wait = (ms: number) => new Promise((r) => setTimeout(r, ms))
const L = (zh: string, en = zh): LocalText => ({ zh, en })
const now = (x: LocalText) => (locale.value === 'en' ? x.en : x.zh) ?? ''
const inDays = (n: number) => new Date(Date.now() + n * 86400_000).toISOString()

const token: OpsCredField[] = [{ key: 'token', label: L('访问令牌', 'Access token'), secret: true }]
const pair: OpsCredField[] = [{ key: 'access_key_id', label: L('AccessKey ID'), secret: false }, { key: 'access_key_secret', label: L('AccessKey Secret'), secret: true }]
const types: VaultType[] = [
  { key: 'github/api_token', site: L('GitHub'), type: L('访问令牌', 'Access token'), fields: token },
  { key: 'aliyun/access_key', site: L('阿里云', 'Alibaba Cloud'), type: L('访问密钥', 'Access key'), fields: pair },
]
type Row = Omit<VaultItem, 'name' | 'usedBy'> & { name: LocalText; uses: { installId?: string; name: LocalText }[]; typeKey?: string }
const both: VaultItem['actions'] = ['replace', 'delete']
const secret = (id: string, name: LocalText, ty: VaultType, uses: Row['uses'], more: Partial<Row> = {}): Row => ({ id, name, kind: 'secret', site: ty.site, type: ty.type, fields: ty.fields, typeKey: ty.key, status: 'ok', uses, actions: both, checked: uses.length > 0, generation: 1, ...more })
const login = (id: string, name: string, site: LocalText, use: Row['uses'][number], more: Partial<Row> = {}): Row => ({ id, name: L(name), kind: 'login', site, type: L(''), status: 'ok', uses: [use], actions: ['reconnect', 'disconnect'], generation: 1, ...more })
const seed = (): Row[] => [
  secret('v_gh_old', L('GitHub 旧令牌', 'Old GitHub token'), types[0]!, [{ installId: 'ad_triage', name: L('议题分拣助手', 'Issue triage helper') }], { status: 'rejected' }),
  login('l_forms', 'lin-dev', L('GitHub'), { installId: 'ad_forms', name: L('代码仓库助手', 'Repo helper') }, { status: 'rejected' }),
  secret('v_ali', L('阿里云访问密钥', 'Alibaba Cloud access key'), types[1]!, [{ installId: 'ad_aliyun', name: L('阿里云', 'Alibaba Cloud') }], { status: 'expiring', expiresAt: inDays(6) }),
  login('l_calendar', 'lin@example.com', L('Google'), { installId: 'ad_calendar', name: L('日程助手', 'Calendar helper') }, { status: 'expiring', expiresAt: inDays(5) }),
  secret('v_gh', L('GitHub 个人令牌', 'GitHub personal token'), types[0]!, [
    { installId: 'ad_release', name: L('发布说明助手', 'Release notes helper') }, { installId: 'ad_weekly', name: L('议题周报', 'Issue digest') }, { installId: 'ad_review', name: L('评审助手', 'Review helper') },
  ], { expiresAt: inDays(160) }),
  secret('v_spare', L('GitHub 备用令牌', 'Spare GitHub token'), types[0]!, []),
  secret('v_postmark', L('Postmark 账号令牌', 'Postmark account token'), sampleVaultType('postmark'), [{ installId: 'ad_postmark', name: L('Postmark') }]),
  secret('v_volc', L('火山引擎访问密钥', 'Volcengine access key'), sampleVaultType('volcengine'), [{ installId: 'ad_volc', name: L('火山引擎', 'Volcengine') }]),
  secret('v_aws', L('AWS 只读密钥', 'AWS read-only key'), sampleVaultType('aws'), [{ installId: 'ad_aws_view', name: L('AWS 只读查看', 'AWS read-only') }]),
  login('l_ad_robin', 'lin-demo', L('知更', 'Robin'), { installId: 'ad_robin', name: L('知更', 'Robin') }),
  { ...secret('ps_sentry', L('Sentry'), sampleVaultType('sentry'), [{ installId: 'ad_sentry', name: L('Sentry') }], { status: 'rejected' }), kind: 'plugin_secret', checked: undefined, typeKey: undefined },
  { id: 'a_model', name: L('DeepSeek'), kind: 'agent_key', site: L('DeepSeek'), type: L('模型密钥', 'Model key'), status: 'ok', uses: [{ name: L('DeepSeek 智能体', 'DeepSeek agents') }], actions: ['replace', 'stop'], generation: 1 },
]

let rows = seed()
let mode: 'normal' | 'empty' | 'many' | 'error' = 'normal'
/** 预览场景里那个插件正在用的一份：排在同类的最后，份数多时不在第一页。 */
type Mine = Pick<Row, 'id' | 'name' | 'kind' | 'site' | 'status' | 'uses'>
/** 预览场景切换：空、很多份、读不到。 */
export function setMockVault(next: typeof mode, mine?: Mine): void {
  mode = next
  rows = next === 'empty' ? [] : seed()
  if (next === 'many') rows.push(...Array.from({ length: 48 }, (_, i) => secret(`v_m${i}`, L(`GitHub 项目令牌 ${i + 1}`, `GitHub project token ${i + 1}`), types[0]!, [], { expiresAt: i % 3 ? inDays(40 + i) : undefined })))
  if (mine) rows.push({ ...mine, type: types[0]!.type, fields: token, actions: both, checked: true, generation: 1 })
}
/** 授权完成后，把另一个窗口里的示例搬过来接着看。 */
export function mockVaultRows(next?: Row[]): Row[] { if (next) { mode = 'normal'; rows = next } return rows }
/** 可以存的种类：装着的插件要用的那几种，加上示例里一直有的两种。 */
function allTypes(): VaultType[] {
  const used = mockPluginList().flatMap((p) => (p.permissions.connect ?? []).filter((m) => m.vaultType && m.fields).map((m): VaultType => ({ key: m.vaultType!, site: p.permissions.connectSite!, type: m.label, fields: m.fields! })))
  return [...types, ...used].filter((x, i, all) => all.findIndex((y) => y.key === x.key) === i)
}
/** 保险箱里的变化照着落到用它的插件上，两边说的是同一份。 */
function follow(installId: string | undefined, c: PluginConnection, state: PluginView['credentialState']): void {
  const p = installId ? mockPluginById(installId) : undefined
  if (p) { p.connection = c; p.credentialState = state }
}
/** 这个插件不再用任何一份；只为它存的旧密钥与授权随之去掉，另存的留着。 */
function release(installId: string): void {
  rows = rows.map((r) => ({ ...r, uses: r.uses.filter((u) => u.installId !== installId) })).filter((r) => r.uses.length || r.kind === 'secret')
}
const view = ({ uses, typeKey: _, ...r }: Row): VaultItem => ({ ...r, name: now(r.name), usedBy: uses.map((u): VaultUse => ({ ...u, name: now(u.name) })) })
const find = (id: string) => { const r = rows.find((x) => x.id === id); if (!r) throw new VaultError('vault_item_not_found', 404); return r }
function probe(fields: Record<string, string>) {
  const all = Object.values(fields).join(' ')
  if (/bad/i.test(all)) throw new VaultError('connect_credential_rejected', 422)
  if (/offline/i.test(all)) throw new VaultError('mcp_endpoint_unreachable', 502)
}
const rank = { rejected: 0, expired: 0, expiring: 1, ok: 2 }
const until = (day?: string) => (day ? `${day}T23:59:59.999Z` : undefined)

export const mockVault = {
  async list(cursor: string): Promise<VaultPage> {
    await wait(260)
    if (mode === 'error') throw new VaultError('request_unavailable', 503)
    const keyOn = (await fetchKeySupport()).binding.active
    const all = rows.filter((r) => r.kind !== 'agent_key' || keyOn).sort((a, b) => rank[a.status] - rank[b.status])
    const at = Number(cursor) || 0
    return { items: all.slice(at, at + PAGE).map(view), total: all.length, needCount: all.filter((r) => r.status !== 'ok').length, next: at + PAGE < all.length ? String(at + PAGE) : undefined, types: mode === 'empty' ? [] : allTypes() }
  },
  async forPlugin(installId: string, methodId: string): Promise<VaultItem[]> {
    await wait(120)
    const key = mockPluginById(installId)?.permissions.connect?.find((m) => m.id === methodId)?.vaultType ?? types[0]!.key
    return rows.filter((r) => r.typeKey === key).map(view)
  },
  async create(input: VaultCreateInput): Promise<VaultItem> {
    await wait(400)
    const ty = allTypes().find((x) => x.key === input.typeKey)
    if (!ty) throw new VaultError('connect_method_unavailable', 422)
    const r = secret(`v_${Date.now().toString(36)}`, L(input.name), ty, [], { expiresAt: until(input.expiresOn) })
    rows = [r, ...rows]
    return view(r)
  },
  async replace(id: string, input: VaultReplaceInput): Promise<VaultItem> {
    await wait(500)
    const r = find(id)
    if (r.generation !== input.generation) throw new VaultError('conflict', 409)
    if (Object.values(input.fields).some((x) => /moved/i.test(x))) throw new VaultError('mcp_binding_expired', 409)
    if (r.checked) probe(input.fields)
    // 以前连好的插件密钥换过一次后，就成了别的插件也能选用的一份，编号也换成新的。
    Object.assign(r, { id: r.kind === 'plugin_secret' ? `vi_${r.uses[0]?.installId}` : r.id, kind: 'secret', status: 'ok', expiresAt: until(input.expiresOn), generation: r.generation + 1 } satisfies Partial<Row>)
    for (const u of r.uses) {
      const c = u.installId ? mockPluginById(u.installId)?.connection : undefined
      if (c) follow(u.installId, { ...c, status: 'connected', expiresAt: r.expiresAt, vaultItem: { id: r.id, name: now(r.name) } }, 'ready')
    }
    return view(r)
  },
  async remove(id: string, uses: number): Promise<void> {
    await wait(300)
    const r = find(id)
    if (r.uses.length !== uses) throw new VaultError('vault_item_in_use', 409, view(r).usedBy)
    rows = rows.filter((x) => x.id !== id)
    for (const u of r.uses) follow(u.installId, { status: 'not_connected' }, 'needs_binding')
  },
  /** 连接时用的那一份：规则与真接口一致（先验再存）。选已存的就记上这个插件，新填的先存一份；保管应用里的不归这里。 */
  async use(p: PluginView, methodId: string, input: ConnectSecretUse): Promise<{ id: string; name: string; expiresAt?: string } | undefined> {
    await wait(700)
    if ('itemId' in input && find(input.itemId).status === 'rejected') throw new VaultError('connect_credential_rejected', 422)
    if ('fields' in input) probe(input.fields)
    release(p.installId)
    if ('credentialRef' in input) return undefined
    const use = { installId: p.installId, name: p.displayName }
    let r: Row
    if ('itemId' in input) { r = find(input.itemId); r.uses.push(use) } else {
      const m = p.permissions.connect!.find((x) => x.id === methodId)!
      r = secret(`v_${Date.now().toString(36)}`, L(input.name), { key: m.vaultType ?? '', site: p.permissions.connectSite ?? p.displayName, type: m.label, fields: m.fields ?? [] }, [use], { expiresAt: until(input.expiresOn) })
      rows = [r, ...rows]
    }
    return { id: r.id, name: now(r.name), expiresAt: r.expiresAt }
  },
  /** 授权登录连上后，保险箱里也有这一行。 */
  signedIn(p: PluginView, account: string): void {
    release(p.installId)
    rows = [...rows, login(`l_${p.installId}`, account, p.permissions.connectSite ?? p.displayName, { installId: p.installId, name: p.displayName })]
  },
  async disconnect(installId: string): Promise<void> {
    await wait(300)
    release(installId)
  },
}
// i18n-allow-block-end

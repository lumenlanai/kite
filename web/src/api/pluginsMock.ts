// 插件页的开发示例数据（只在 dev 的 ?mock=1 下被动态引入，生产构建摇掉；形状与 wire/plugins.ts 一致）。
// 一屏覆盖全部状态：填密钥已连（带卡片、有新版本）、密钥快到期、密钥被拒、授权登录已连、已撤回、第三方已停用、自建服务正常 / 需要登录 / 读不到工具、自建说明。
// 图标示例经 ?url 导入，只在这里出现，不进生产包。
import type { LocalText, OpsPolicy } from '../wire/events'
import type { PluginCardData, PluginInstallResult, PluginPermissionChoices, PluginStep, PluginTool } from '../wire/plugins'
import sampleA from '../dev/plugin-icons/sample-a.svg?url'
import sampleB from '../dev/plugin-icons/sample-b.png?url'
import { catalogSeed, samplePermissions, thirdListing } from './pluginsMockCatalog'
import {
  PluginApiError,
  type PluginAbilityRef, type PluginCatalogPage, type PluginCatalogQuery, type PluginGuideInput, type PluginInspectInput, type PluginInstallInput,
  type PluginInstallPreview, type PluginListQuery, type PluginMachine, type PluginRunOn, type PluginServiceCheck, type PluginServiceInput, type PluginView,
} from './plugins'
import type { OpsCallResult } from './ops'
import { locale } from '../i18n'

const wait = (ms = 160) => new Promise((r) => setTimeout(r, ms))
const policy = (p: Partial<OpsPolicy> = {}): OpsPolicy => ({ read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask', ...p })
const tool = (name: string, zh: string, en: string, risk: PluginTool['risk']): PluginTool => ({ name, label: { zh, en }, risk })
const L = (zh: string, en = zh): LocalText => ({ zh, en })

// i18n-allow-block: 开发示例数据，只在 dev 的 mock 分支存在，生产构建会摇掉
/** 示例图标：sample-a 是 SVG、sample-b 是 PNG；'sample-missing' 映射不到文件（取图回 404，显示首字）。 */
const ICONS: Record<string, string> = { 'sample-a': sampleA, 'sample-b': sampleB }

const pkg = (o: Partial<PluginView> & Pick<PluginView, 'installId' | 'name' | 'displayName' | 'description' | 'category' | 'source' | 'version'>): PluginView => ({
  kind: 'package', scope: 'user', state: 'active', credentialState: 'ready', runOn: { kind: 'remote' }, editable: true,
  permissions: { tools: [], hosts: [], runOptions: ['remote', 'cloud', 'machine'] }, cards: [], ...o,
})
// 示例里的两个应用只在地址带 apps=1 时出现（如 /apps/ops?mock=1&apps=1），免得别的页面的示例列表变长。
const withApps = () => typeof location !== 'undefined' && /[?&]apps=1(&|$)/.test(location.search)
const appSeed = (): PluginView[] => [
  // 运维是自带应用（界面调用核心的运维工具与各家运维插件的工具）；发版日历是第三方应用。
  pkg({
    installId: 'ad_ops', name: 'ops', displayName: L('运维', 'Ops'), description: L('各家云与服务的费用、资源与操作记录，在一页里看', 'Costs, resources and activity across your cloud services, on one page'),
    category: 'ops', source: 'builtin', publisher: 'lumenlan', version: '1.1.0', runOn: { kind: 'remote' }, credentialState: 'none', policy: policy(),
    app: { views: [{ name: 'main', title: L('主界面', 'Main') }], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/ops' },
    permissions: {
      tools: [
        tool('kite_get_ops_overview', '查看各家服务的概况与费用', 'View service overview and costs', 'read'), tool('kite_list_ops_resources', '查看资源', 'View resources', 'read'),
        tool('kite_list_ops_calls', '查看操作记录', 'View activity', 'read'),
      ], hosts: [], runOptions: ['remote'],
      app: [
        { id: 'ops_view', name: L('查看运维服务', 'View connected services'), detail: L('能看到服务器、域名、账单和操作记录，看不到密钥', 'Sees servers, domains, billing and activity, never keys'), state: 'allowed' },
        { id: 'ops_act', name: L('操作运维服务', 'Make changes in connected services'), detail: L('按你给每个服务设的权限执行；花钱和删除每次都会先问你', 'Follows the permissions you set for each service. Always asks before spending or deleting'), state: 'allowed' },
      ],
    },
  }),
  pkg({
    installId: 'ad_relcal', name: 'release-calendar', displayName: L('发版日历', 'Release calendar'), description: L('把各条发布线的发版安排排在一张日历上', 'Release plans across release lines, on one calendar'),
    category: 'other', source: 'third_party', publisher: 'github.com/acme-tools', version: '0.2.0', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' }, credentialState: 'none', policy: policy(),
    app: { views: [{ name: 'main', title: L('主界面', 'Main') }], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/release-calendar' },
    permissions: { tools: [tool('list_entries', '查看发版安排', 'View release plans', 'read'), tool('add_entry', '添加发版安排', 'Add a release plan', 'write'), tool('delete_entry', '删除发版安排', 'Delete a release plan', 'delete')], hosts: [], runOptions: ['machine'] },
  }),
]
const inDays = (n: number) => new Date(Date.now() + n * 86400_000).toISOString()
/** 正在用的那一份密钥：编号与名称和保险箱示例（vaultMock.ts）里的是同一份。 */
const key = (id: string, zh: string, en: string) => ({ id, get name() { return locale.value === 'en' ? en : zh } })
const seed = (): PluginView[] => [
  ...(withApps() ? appSeed() : []),
  pkg({
    installId: 'ad_postmark', serviceId: 'svc_cloud_b', name: 'postmark', displayName: L('Postmark'), description: L('发信域名与发信账号', 'Sending domains and account'),
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.0', availableVersion: '1.1.0', runOn: { kind: 'cloud' }, iconSha256: 'sample-a',
    connection: { status: 'connected', methodId: 'token', account: 'lin-demo', connectedAt: inDays(-40), vaultItem: key('v_postmark', 'Postmark 账号令牌', 'Postmark account token') }, policy: policy(),
    availableDiff: {
      added: [tool('list_bounces', '查看退信', 'View bounces', 'read')], removed: [], changed: [{ tool: 'delete_domain', field: 'risk', from: 'write', to: 'delete' }],
      credentialsChanged: false, hostsChanged: [], serversChanged: false, widens: true,
    },
    permissions: samplePermissions('postmark'),
    cards: [
      { id: 'domains', position: 'plugin_detail', kind: 'metric', title: L('发信域名', 'Domains') },
      { id: 'sending', position: 'plugin_detail', kind: 'status', title: L('发信', 'Sending') },
      { id: 'pending', position: 'plugin_detail', kind: 'list', title: L('待验证', 'Awaiting verification') },
      { id: 'quick', position: 'plugin_detail', kind: 'actions', title: L('快捷操作', 'Quick actions') },
      { id: 'o-sending', position: 'ops_connection', kind: 'status', title: L('发信', 'Sending') },
      { id: 'o-quick', position: 'ops_connection', kind: 'actions', title: L('快捷操作', 'Quick actions') },
    ],
    lastUse: { at: new Date().toISOString(), tool: L('验证 DKIM', 'Verify DKIM'), countToday: 1 },
  }),
  pkg({
    installId: 'ad_aliyun', serviceId: 'svc_cloud_a', name: 'aliyun', displayName: L('阿里云', 'Alibaba Cloud'), description: L('云服务器、网络与账单', 'Servers, network and billing'),
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.1.0', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' }, iconSha256: 'sample-b',
    connection: { status: 'expiring', methodId: 'access_key', connectedAt: inDays(-84), expiresAt: inDays(6), vaultItem: key('v_ali', '阿里云访问密钥', 'Alibaba Cloud access key') }, policy: policy(),
    permissions: samplePermissions('aliyun'),
    cards: [{ id: 'o-servers', position: 'ops_connection', kind: 'metric', title: L('云服务器', 'Servers') }],
    lastUse: { at: new Date().toISOString(), tool: L('查看账单', 'View billing'), countToday: 3 },
  }),
  pkg({
    installId: 'ad_robin', name: 'robin', displayName: L('知更', 'Robin'), description: L('项目、里程碑与达成条件', 'Projects, milestones and criteria'),
    category: 'product', source: 'builtin', publisher: 'lumenlan', version: '1.4.0', runOn: { kind: 'remote' }, iconSha256: 'sample-missing', policy: policy(),
    connection: { status: 'connected', methodId: 'oauth', account: 'lin-demo', connectedAt: inDays(-12) },
    permissions: samplePermissions('robin', ['remote']),
  }),
  // 早先连好的密钥：没有记下是保险箱里的哪一份，按插件去找；对方已经不认它了。
  pkg({
    installId: 'ad_sentry', name: 'sentry', displayName: L('Sentry'), description: L('线上报错与告警', 'Production errors and alerts'),
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.0', runOn: { kind: 'cloud' }, credentialState: 'expired', policy: policy(),
    connection: { status: 'expired', methodId: 'api_token', account: 'lin-demo', connectedAt: inDays(-200) }, permissions: samplePermissions('sentry'),
  }),
  pkg({
    installId: 'ad_volc', name: 'volcengine', displayName: L('火山引擎', 'Volcengine'), description: L('云服务器、网络与账单', 'Servers, network and billing'),
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.0', state: 'revoked', runOn: { kind: 'cloud' }, policy: policy(),
    connection: { status: 'connected', methodId: 'access_key', connectedAt: inDays(-60), vaultItem: key('v_volc', '火山引擎访问密钥', 'Volcengine access key') },
    permissions: samplePermissions('volcengine'),
  }),
  pkg({
    installId: 'ad_aws_view', name: 'aws-view', displayName: L('AWS 只读查看', 'AWS read-only'), description: L('云服务器与费用', 'Servers and costs'),
    category: 'ops', source: 'third_party', publisher: 'github.com/someone', version: '0.3.0', state: 'disabled', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' },
    connection: { status: 'connected', methodId: 'access_key', connectedAt: inDays(-30), vaultItem: key('v_aws', 'AWS 只读密钥', 'AWS read-only key') }, policy: policy(),
    permissions: samplePermissions('aws-view', ['machine']),
  }),
  {
    installId: 'svc_pending', serviceId: 'svc_pending', kind: 'custom_tools', name: 'wiki', displayName: L('团队知识库', 'Team wiki'), description: L('团队文档与页面', 'Team docs and pages'),
    category: 'custom', source: 'custom', scope: 'team', state: 'active', credentialState: 'needs_binding', runOn: { kind: 'remote' }, editable: true, cards: [],
    permissions: {
      tools: [
        tool('search', '搜索文档', 'Search docs', 'read'), tool('get_page', '读取页面', 'Read a page', 'read'), tool('list_spaces', '列出空间', 'List spaces', 'read'), tool('recent', '查看最近更新', 'View recent changes', 'read'),
        tool('create_page', '新建页面', 'Create a page', 'unrated'), tool('archive_page', '归档页面', 'Archive a page', 'unrated'),
      ],
      hosts: [], runOptions: ['remote'],
    },
    custom: { endpointHost: 'wiki.example.test', authKind: 'oauth', audience: { scope: 'team', name: '平台组', members: 12 } },
  },
  {
    installId: 'svc_authorized', serviceId: 'svc_authorized', kind: 'custom_tools', name: 'docs', displayName: L('文档中心', 'Docs center'), description: L('公司文档与报表', 'Company docs and reports'),
    category: 'custom', source: 'custom', scope: 'user', state: 'active', credentialState: 'ready', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' }, editable: true, cards: [],
    permissions: {
      tools: [tool('report.read', '查看报表', 'View reports', 'read'), tool('doc.search', '搜索文档', 'Search docs', 'read'), tool('report.write', '更新报表', 'Update reports', 'unrated')],
      hosts: [], runOptions: ['remote'],
    },
    custom: { endpointHost: 'docs.example.test', authKind: 'token', audience: { scope: 'user' } },
    lastUse: { at: new Date().toISOString(), tool: L('搜索文档', 'Search docs'), countToday: 6 },
  },
  {
    installId: 'svc_cat_mine', serviceId: 'svc_cat_mine', kind: 'custom_tools', name: 'survey', displayName: L('问卷收集', 'Survey desk'), description: L('问卷与回收结果', 'Surveys and responses'),
    category: 'custom', source: 'custom', scope: 'user', state: 'active', credentialState: 'ready', code: 'catalog_unread', runOn: { kind: 'remote' }, editable: true, cards: [],
    permissions: { tools: [], hosts: [], runOptions: ['remote'] },
    custom: { endpointHost: 'survey.example.test', authKind: 'token', audience: { scope: 'user' } },
  },
  {
    installId: 'sk_review', skillId: 'sk_review', kind: 'custom_guide', name: 'review', displayName: L('代码评审守则', 'Code review guide'), description: L('评审合并请求时先读它', 'Read before reviewing a pull request'),
    category: 'custom', source: 'custom', scope: 'user', state: 'active', credentialState: 'none', runOn: { kind: 'remote' }, editable: true, cards: [],
    permissions: { tools: [], hosts: [], runOptions: [] },
    custom: {
      audience: { scope: 'user' }, when: '评审合并请求时先读它',
      body: '## 评审顺序\n\n1. 先看改动范围是否超出需求\n2. 新增测试要写明判据编号\n3. 发现问题只报缺口，不直接改代码\n\n## 不放行的情况\n\n- 旧方案的代码没有删干净\n- 测试的预期取自被测代码本身',
      toolRefs: [
        { plugin: L('文档中心', 'Docs center'), tool: L('查看报表', 'View reports'), name: 'docs__report_read', ref: 'docs__report_read' },
        { plugin: L('团队知识库', 'Team wiki'), tool: L('搜索文档', 'Search docs'), name: 'kb__search', ref: 'kb__search' },
      ],
    },
  },
  {
    installId: 'skill_release', skillId: 'skill_release', kind: 'custom_guide', name: 'release', displayName: L('发版检查清单', 'Release checklist'), description: L('准备发版时读', 'Read before a release'),
    category: 'custom', source: 'custom', scope: 'team', state: 'disabled', credentialState: 'none', runOn: { kind: 'remote' }, editable: true, cards: [],
    permissions: { tools: [], hosts: [], runOptions: [] },
    custom: { audience: { scope: 'team', name: '平台组', members: 12 }, when: '准备发版时读', body: '1. 发布线上的修复先回合\n2. 迁移与回滚都要演练过', toolRefs: [] },
  },
]

const machinesSeed: PluginMachine[] = [{ id: 'mc_ws', name: '工作站', online: true }, { id: 'mc_mac', name: 'MacBook', online: true }, { id: 'mc_home', name: '家里的台式机', online: false }]
const checkedTools = () => [
  { name: 'search', access: 'open' as const, readOnly: true }, { name: 'get', access: 'open' as const, readOnly: true },
  { name: 'comment', access: 'grant' as const, readOnly: false }, { name: 'close', access: 'grant' as const, readOnly: false },
]
const checkedLabels: Record<string, LocalText> = { search: L('搜索工单', 'Search tickets'), get: L('查看工单详情', 'View a ticket'), comment: L('回复工单', 'Reply to a ticket'), close: L('关闭工单', 'Close a ticket') }
const refsSeed: PluginAbilityRef[] = [
  { ref: 'docs__report_read', plugin: L('文档中心', 'Docs center'), tool: L('查看报表', 'View reports') },
  { ref: 'docs__doc_search', plugin: L('文档中心', 'Docs center'), tool: L('搜索文档', 'Search docs') },
  { ref: 'docs__report_write', plugin: L('文档中心', 'Docs center'), tool: L('更新报表', 'Update reports') },
  { ref: 'kb__search', plugin: L('团队知识库', 'Team wiki'), tool: L('搜索文档', 'Search docs') },
  { ref: 'kb__get_page', plugin: L('团队知识库', 'Team wiki'), tool: L('读取页面', 'Read a page') },
  { ref: 'postmark__list_domains', plugin: L('Postmark'), tool: L('查看发信域名', 'View sending domains') },
]
const cardData: Record<string, unknown> = {
  domains: { value: 2, unit: L('个', ''), delta: L('1 个待验证', '1 awaiting verification') },
  sending: { tone: 'ok', label: L('正常', 'Normal'), line: L('最近检查 3 分钟前', 'Checked 3 min ago') },
  pending: { items: [{ label: L('mail.example.org'), value: L('DKIM') }], total: 1 },
  quick: { buttons: [
    { id: 'dkim', label: L('验证 DKIM', 'Verify DKIM'), tool: 'verify_dkim', args: { domain: 'mail.example.org' } },
    { id: 'rp', label: L('验证退信地址', 'Verify return path'), tool: 'verify_return_path', args: { domain: 'mail.example.org' } },
  ] },
  'o-sending': { tone: 'ok', label: L('正常', 'Normal') },
  'o-quick': { buttons: [
    { id: 'dkim', label: L('验证', 'Verify'), tool: 'verify_dkim', args: { domain: 'mail.example.org' } },
    { id: 'dkim2', label: L('验证', 'Verify'), tool: 'verify_dkim', args: { domain: 'mail.example.net' } },
  ] },
  'o-servers': { value: 4, unit: L('台', ''), delta: L('1 台已停止', '1 stopped') },
}
// i18n-allow-block-end
// i18n-allow-block: 开发示例数据（安装预览、团队名、新建时的范围显示），只在 dev 的 mock 分支存在，生产构建会摇掉

let items: PluginView[] | null = null
export function mockPluginList(): PluginView[] {
  if (!items) items = seed()
  return items
}
/** 预览场景换上自己的一批插件；目录里也出现还没装的那几个。 */
let extra: PluginInstallPreview[] = []
/** 装到它就失败一次的那个插件：看「继续安装」用。 */
let flaky = ''
export function setMockPlugins(list: PluginView[], offered: PluginInstallPreview[] = [], failOnce = ''): void { items = list; extra = offered; flaky = failOnce }
/** 应用用到的插件现在怎样，跟着列表里那一项走；说好固定的几种状态不动。 */
function live(p: PluginView): PluginView {
  if (!p.dependencies) return { ...p }
  const dependencies = p.dependencies.map((d) => {
    if (!['missing', 'disabled', 'not_connected', 'ready'].includes(d.state)) return d
    const x = mockPluginList().find((y) => y.name === d.plugin)
    return { ...d, installId: x?.installId, state: !x ? 'missing' as const : x.state === 'disabled' ? 'disabled' as const : x.connection?.status === 'not_connected' ? 'not_connected' as const : 'ready' as const }
  })
  const short = dependencies.filter((d) => d.state !== 'ready')
  return { ...p, dependencies, appState: short.some((d) => !d.optional) ? 'blocked' : short.length ? 'limited' : 'ready' }
}
/** 连接账号的示例（connectMock.ts）改的就是列表里的那一项。 */
export const mockPluginById = (id: string): PluginView | undefined => mockPluginList().find((x) => x.installId === id)
function find(id: string): PluginView {
  const p = mockPluginList().find((x) => x.installId === id)
  if (!p) throw new PluginApiError('not_found', 404)
  return p
}
const previews = new Map<string, PluginInstallPreview>()
/** 有依赖的才有：还要装哪几个。停在半路后已装的那几个会让它变。 */
const planHashOf = (pv: PluginInstallPreview) => pv.dependencies && `plan:${pv.dependencies.filter((d) => !mockPluginList().some((x) => x.name === d.plugin)).map((d) => d.plugin).join()}`

export const mockPlugins = {
  async list(q: PluginListQuery = {}) {
    await wait()
    const all = mockPluginList().map(live)
    if (!q.kind) return all
    if (q.kind === 'app') return all.filter((x) => x.kind === 'package' && !!x.app)
    if (q.kind === 'plugin') return all.filter((x) => x.kind !== 'package' || !x.app)
    if (q.kind === 'package') return all.filter((x) => x.kind === 'package')
    return all.filter((x) => x.kind === q.kind)
  },
  /** 和真实接口一样，安装编号、服务编号都认。 */
  async get(id: string) {
    await wait(120)
    return live(mockPluginList().find((x) => x.serviceId === id) ?? find(id))
  },
  /** 示例图标：300 ms 后给出文件地址；映射不到文件的摘要回 404。 */
  async iconURL(sha: string) {
    await wait(300)
    const url = ICONS[sha]
    if (!url) throw new PluginApiError('http_404', 404)
    return url
  },
  /** 目录分页：示例每页 6 条（正式接口每页 20 条），好在示例数据里看到「到底取下一页」。 */
  async catalog(q: PluginCatalogQuery = {}): Promise<PluginCatalogPage> {
    await wait(q.cursor ? 700 : 260)
    const text = (q.q ?? '').trim().toLowerCase()
    const installed = new Map(mockPluginList().map((x) => [x.name, x.installId]))
    const hit = [...extra.map((x) => x.listing), ...catalogSeed(withApps())]
      .map((x) => ({ ...x, installId: installed.get(x.name) }))
      .filter((x) => (!q.kind || (q.kind === 'app' ? !!x.app : !x.app)) && (!q.ext || !!x.fileExtensions?.includes(q.ext)) &&
        (!q.category || q.category === 'all' || x.category === q.category) && (!text || `${x.name} ${x.displayName.zh} ${x.displayName.en} ${x.description.zh} ${x.description.en}`.toLowerCase().includes(text)))
    const at = Number(q.cursor ?? 0) || 0
    return { items: hit.slice(at, at + 6), nextCursor: at + 6 < hit.length ? String(at + 6) : undefined }
  },
  async inspect(input: PluginInspectInput): Promise<PluginInstallPreview> {
    await wait(260)
    const url = 'url' in input ? input.url : ''
    // 示例：地址里带 private / plain 的，按「内网没放行」「公网用了 http」被挡（方便在调试页看这两句提示）
    if (/private/.test(url)) throw new PluginApiError('mcp_upstream_denied', 422, 'url', 'private')
    if (/plain/.test(url)) throw new PluginApiError('mcp_upstream_denied', 422, 'url', 'plaintext')
    const own = extra.find((x) => 'name' in input && x.listing.name === input.name)
    if (own) { previews.set(own.inspectId, own); return { ...own, planHash: planHashOf(own) } }
    const third = !!url
    const found = third ? undefined : catalogSeed(withApps()).find((x) => x.name === ('name' in input ? input.name : ''))
    if (!third && !found) throw new PluginApiError('not_found', 404)
    const picked = found ?? thirdListing()
    const pv: PluginInstallPreview = {
      inspectId: `ins_${Date.now().toString(36)}`,
      listing: { ...picked, ...('version' in input && input.version ? { version: input.version } : {}) },
      permissions: samplePermissions(picked.name, third ? ['machine'] : undefined),
      signed: !third, sha256: 'a1b2c3d4e5f6'.repeat(5), previewHash: `ph_${Date.now().toString(36)}`,
    }
    previews.set(pv.inspectId, pv)
    return pv
  },
  async install(input: PluginInstallInput): Promise<PluginInstallResult> {
    await wait(300)
    const pv = previews.get(input.inspectId)
    if (!pv || input.planHash !== planHashOf(pv)) throw new PluginApiError('plugin_preview_stale', 409)
    const steps: PluginStep[] = []
    for (const d of pv.dependencies ?? []) {
      if (steps.some((s) => s.status === 'failed')) { steps.push({ plugin: d.plugin, status: 'pending' }); continue }
      if (mockPluginList().some((x) => x.name === d.plugin)) { steps.push({ plugin: d.plugin, status: 'skipped' }); continue }
      await wait(1800)
      if (d.plugin === flaky) { flaky = ''; steps.push({ plugin: d.plugin, status: 'failed', code: 'plugin_unavailable' }); continue }
      items = [...mockPluginList(), pkg({ installId: `ad_${d.plugin}`, name: d.plugin, displayName: d.name, description: d.purpose, category: 'other', source: 'official', version: d.minVersion, credentialState: 'none' })]
      steps.push({ plugin: d.plugin, status: 'done' })
    }
    if (steps.some((s) => s.status === 'failed')) return { status: 'incomplete', steps: [...steps, { plugin: pv.listing.name, status: 'pending' }] }
    const third = pv.listing.source === 'third_party'
    const p = pkg({
      installId: `ad_${pv.listing.name.replace(/\W+/g, '_')}`, name: pv.listing.name, displayName: pv.listing.displayName, description: pv.listing.description,
      category: pv.listing.category, source: pv.listing.source, publisher: third ? 'github.com/someone' : 'lumenlan', version: pv.listing.version,
      runOn: input.runOn, policy: input.policy, permissions: pv.permissions,
      ...(pv.permissions.connect ? { credentialState: 'needs_binding' as const, connection: { status: 'not_connected' as const } } : { credentialState: 'none' as const }),
      ...(pv.dependencies ? { dependencies: pv.dependencies } : {}),
    })
    items = [p, ...mockPluginList().filter((x) => x.installId !== p.installId)]
    return { status: 'installed', plugin: input.choices ? await mockPlugins.setPermissions(p.installId, input.choices) : live(p), steps }
  },
  async setPermissions(id: string, choices: PluginPermissionChoices['choices']): Promise<PluginView> {
    await wait()
    const p = find(id)
    p.permissions = { ...p.permissions, app: p.permissions.app?.map((x) => {
      const v = x.id === 'ops_act' && choices.ops_view === 'deny' ? 'deny' : choices[x.id]
      return v ? { ...x, state: v === 'allow' ? 'allowed' as const : 'denied' as const, fromUpgrade: undefined } : x
    }) }
    return live(p)
  },
  async setState(id: string, state: 'active' | 'disabled', runOn?: PluginRunOn) { await wait(); const p = find(id); p.state = state; if (runOn) p.runOn = runOn; return { ...p } },
  async upgrade(id: string) { await wait(); const p = find(id); p.version = p.availableVersion; p.availableVersion = undefined; p.availableDiff = undefined; return { ...p } },
  async uninstall(id: string): Promise<LocalText[]> {
    await wait()
    const kept = (find(id).dependencies ?? []).filter((d) => mockPluginList().some((x) => x.name === d.plugin)).map((d) => d.name)
    items = mockPluginList().filter((x) => x.installId !== id)
    return kept
  },
  async setPolicy(id: string, pol: OpsPolicy) { await wait(); const p = find(id); p.policy = pol; return { ...p } },
  async machines() { await wait(80); return machinesSeed },
  async teams() { await wait(80); return [{ id: 'tm_plat', name: '平台组' }, { id: 'tm_ops', name: '运营组' }] },
  async serviceTools(id: string) {
    await wait(80)
    return find(id).permissions.tools.map((x) => ({ name: x.name, access: x.confirmWrite ? ('grant' as const) : ('open' as const), readOnly: x.risk === 'read', label: x.label.zh }))
  },
  async cards(id: string, position: string): Promise<PluginCardData[]> {
    await wait(200)
    const p = find(id)
    const at = new Date().toISOString()
    return p.cards.filter((c) => c.position === position).map((c) => ({ id: c.id, status: 'ok' as const, data: cardData[c.id], at }))
  },
  /** 示例：写入类的按钮回「待确认」，其余当场完成。 */
  async callCard(serviceId: string, tool: string, args: Record<string, unknown>): Promise<OpsCallResult> {
    await wait(300)
    const write = /verify|stop|start/.test(tool)
    return { status: write ? 'needs_confirmation' : 'done', call: { callId: `oc_${Date.now().toString(36)}`, serviceId, tool, arguments: args } } as unknown as OpsCallResult
  },
  async checkService(input: PluginServiceInput): Promise<PluginServiceCheck> {
    await wait(500)
    if (/fail|down/.test(input.endpoint)) throw new PluginApiError('mcp_endpoint_unreachable', 502)
    return { tools: checkedTools(), authKind: input.authKind === 'auto' ? 'oauth' : input.authKind }
  },
  async saveService(input: PluginServiceInput, id?: string): Promise<PluginView> {
    await wait(300)
    let host = input.endpoint
    try { host = new URL(input.endpoint).host } catch { /* 原样显示 */ }
    const authKind = input.authKind === 'auto' ? ('oauth' as const) : input.authKind
    const audience = input.audience === 'team' ? { scope: 'team' as const, name: '平台组', members: 12 } : { scope: 'user' as const }
    const machine = machinesSeed.find((m) => m.id === input.egressMachineId)
    const runOn: PluginRunOn = machine ? { kind: 'machine', machineId: machine.id, machineName: machine.name } : { kind: 'remote' }
    if (id) {
      const p = find(id)
      p.displayName = L(input.displayName)
      p.runOn = runOn
      p.custom = { ...p.custom, audience: p.custom?.audience ?? audience, endpointHost: p.custom?.endpointHost ?? host }
      if (input.tools) p.permissions = { ...p.permissions, tools: p.permissions.tools.map((x) => ({ ...x, confirmWrite: input.tools!.find((y) => y.name === x.name)?.access === 'grant' })) }
      return { ...p }
    }
    const p: PluginView = {
      installId: `svc_${Date.now()}`, serviceId: `svc_${Date.now()}`, kind: 'custom_tools', name: 'mine', displayName: L(input.displayName), description: L(''), category: 'custom', source: 'custom',
      scope: input.audience === 'team' ? 'team' : 'user', state: 'active', credentialState: authKind === 'none' ? 'none' : authKind === 'token' && input.token ? 'ready' : 'needs_binding', runOn, editable: true, cards: [],
      permissions: { tools: checkedTools().map((x) => ({ name: x.name, label: checkedLabels[x.name], risk: x.readOnly ? 'read' : 'unrated' })), hosts: [], runOptions: ['remote'] },
      custom: { endpointHost: host, authKind, audience },
    }
    items = [p, ...mockPluginList()]
    return { ...p }
  },
  async abilityRefs() { await wait(80); return refsSeed },
  async saveGuide(input: PluginGuideInput, id?: string): Promise<PluginView> {
    await wait(300)
    const toolRefs = refsSeed.filter((r) => input.refs.includes(r.ref)).map((r) => ({ plugin: r.plugin, tool: r.tool, name: r.ref, ref: r.ref }))
    const custom = { audience: input.audience === 'team' ? { scope: 'team' as const, name: '平台组', members: 12 } : { scope: 'user' as const }, when: input.when, body: input.body, toolRefs }
    if (id) {
      const p = find(id)
      p.displayName = L(input.title)
      p.description = L(input.when)
      p.custom = custom
      return { ...p }
    }
    const p: PluginView = {
      installId: `sk_${Date.now()}`, skillId: `sk_${Date.now()}`, kind: 'custom_guide', name: 'mine', displayName: L(input.title), description: L(input.when), category: 'custom', source: 'custom',
      scope: input.audience === 'team' ? 'team' : 'user', state: 'active', credentialState: 'none', runOn: { kind: 'remote' }, editable: true, cards: [],
      permissions: { tools: [], hosts: [], runOptions: [] }, custom,
    }
    items = [p, ...mockPluginList()]
    return { ...p }
  },
  async signIn(id: string, token?: string) {
    await wait(300)
    const p = find(id)
    if (p.custom?.authKind === 'oauth') return { authorizeUrl: (await import('./connectMock')).startSignIn(p) }
    if (!token?.trim()) throw new PluginApiError('mcp_binding_invalid', 422)
    p.credentialState = 'ready'
    return { plugin: { ...p } }
  },
}

// i18n-allow-block-end

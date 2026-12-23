// 插件页的开发示例数据（只在 dev 的 ?mock=1 下被动态引入，生产构建摇掉；形状与 wire/plugins.ts 一致）。
// 一屏覆盖全部状态：官方正常（带卡片）、有新版本、已撤回、第三方已停用、自建服务正常 / 需要登录 / 读不到工具、自建说明。
// 图标示例经 ?url 导入，只在这里出现，不进生产包。
import type { LocalText, OpsPolicy } from '../wire/events'
import type { PluginCardData, PluginTool } from '../wire/plugins'
import sampleA from '../dev/plugin-icons/sample-a.svg?url'
import sampleB from '../dev/plugin-icons/sample-b.png?url'
import {
  PluginApiError,
  type PluginAbilityRef, type PluginCatalogPage, type PluginCatalogQuery, type PluginGuideInput, type PluginInspectInput, type PluginInstallInput,
  type PluginInstallPreview, type PluginListing, type PluginMachine, type PluginRunOn, type PluginServiceCheck, type PluginServiceInput, type PluginView,
} from './plugins'
import type { OpsCallResult } from './ops'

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
    category: 'ops', source: 'builtin', publisher: 'lumenlan', version: '1.0.0', runOn: { kind: 'remote' }, credentialState: 'none', policy: policy(),
    app: { views: [{ name: 'main', title: L('主界面', 'Main') }], entry: 'main', navDefault: 'shown', uses: ['kite:*', 'category:ops'], opens: '/apps/ops' },
    permissions: {
      tools: [
        tool('kite_get_ops_overview', '查看各家服务的概况与费用', 'View service overview and costs', 'read'), tool('kite_list_ops_resources', '查看资源', 'View resources', 'read'),
        tool('kite_list_ops_calls', '查看操作记录', 'View activity', 'read'), tool('kite_set_ops_policy', '调整智能体能做什么', 'Change what agents may do', 'write'),
      ], hosts: [], runOptions: ['remote'],
    },
  }),
  pkg({
    installId: 'ad_relcal', name: 'release-calendar', displayName: L('发版日历', 'Release calendar'), description: L('把各条发布线的发版安排排在一张日历上', 'Release plans across release lines, on one calendar'),
    category: 'other', source: 'third_party', publisher: 'github.com/acme-tools', version: '0.2.0', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' }, credentialState: 'none', policy: policy(),
    app: { views: [{ name: 'main', title: L('主界面', 'Main') }], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/release-calendar' },
    permissions: { tools: [tool('list_entries', '查看发版安排', 'View release plans', 'read'), tool('add_entry', '添加发版安排', 'Add a release plan', 'write'), tool('delete_entry', '删除发版安排', 'Delete a release plan', 'delete')], hosts: [], runOptions: ['machine'] },
  }),
]
const seed = (): PluginView[] => [
  ...(withApps() ? appSeed() : []),
  pkg({
    installId: 'ad_postmark', serviceId: 'svc_cloud_b', name: 'postmark', displayName: L('Postmark'), description: L('发信域名与发信账号', 'Sending domains and account'),
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.1.0', runOn: { kind: 'cloud' }, iconSha256: 'sample-a',
    credentialLabel: L('Postmark 账号令牌', 'Postmark account token'), policy: policy(),
    permissions: {
      tools: [
        tool('get_account', '查看发信账号', 'View account', 'read'), tool('list_domains', '查看发信域名', 'View domains', 'read'),
        tool('create_domain', '添加发信域名', 'Add a domain', 'write'), tool('verify_dkim', '验证 DKIM', 'Verify DKIM', 'write'), tool('verify_return_path', '验证退信地址', 'Verify return path', 'write'),
        tool('delete_domain', '删除发信域名', 'Delete a domain', 'delete'),
      ],
      hosts: ['api.postmarkapp.com'], runOptions: ['remote', 'cloud', 'machine'],
    },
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
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.2', availableVersion: '1.1.0', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' }, iconSha256: 'sample-b',
    credentialLabel: L('阿里云运维子账号', 'Alibaba Cloud ops sub-account'), policy: policy(),
    availableDiff: {
      added: [tool('create_snapshot', '创建快照', 'Create a snapshot', 'cost'), tool('list_snapshots', '查看快照', 'View snapshots', 'read')],
      removed: [tool('list_network', '查看网络', 'View network', 'read')],
      changed: [{ tool: 'unbind_eip', field: 'risk', from: 'write', to: 'delete' }],
      credentialsChanged: false, hostsChanged: [], serversChanged: false, widens: true,
    },
    permissions: {
      tools: [
        tool('list_resources', '查看云服务器', 'View servers', 'read'), tool('list_network', '查看网络', 'View network', 'read'), tool('get_billing', '查看账单', 'View billing', 'read'),
        tool('start_server', '启动云服务器', 'Start a server', 'write'), tool('stop_server', '停止云服务器', 'Stop a server', 'write'), tool('unbind_eip', '解绑固定公网地址', 'Unbind a static IP', 'write'),
        tool('quote_server', '新开云服务器', 'Create a server', 'cost'), tool('release_server', '释放云服务器', 'Release a server', 'delete'),
      ],
      hosts: ['ecs.aliyuncs.com', 'business.aliyuncs.com'], runOptions: ['remote', 'cloud', 'machine'],
    },
    cards: [{ id: 'o-servers', position: 'ops_connection', kind: 'metric', title: L('云服务器', 'Servers') }],
    lastUse: { at: new Date().toISOString(), tool: L('查看账单', 'View billing'), countToday: 3 },
  }),
  pkg({
    installId: 'ad_robin', name: 'robin', displayName: L('知更', 'Robin'), description: L('项目、里程碑与达成条件', 'Projects, milestones and criteria'),
    category: 'product', source: 'builtin', publisher: 'lumenlan', version: '1.4.0', runOn: { kind: 'remote' }, credentialState: 'none', iconSha256: 'sample-missing', policy: policy(),
    permissions: {
      tools: [tool('list_projects', '查看项目', 'View projects', 'read'), tool('get_milestone', '查看里程碑', 'View milestones', 'read'), tool('update_criterion', '更新达成条件', 'Update criteria', 'write')],
      hosts: ['robin.lumenlan.com'], runOptions: ['remote'],
    },
  }),
  pkg({
    installId: 'ad_volc', name: 'volcengine', displayName: L('火山引擎', 'Volcengine'), description: L('云服务器、网络与账单', 'Servers, network and billing'),
    category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.0', state: 'revoked', runOn: { kind: 'cloud' }, credentialLabel: L('火山引擎访问密钥', 'Volcengine access key'), policy: policy(),
    permissions: {
      tools: [tool('list_resources', '查看云服务器', 'View servers', 'read'), tool('get_billing', '查看账单', 'View billing', 'read'), tool('stop_server', '停止云服务器', 'Stop a server', 'write')],
      hosts: ['open.volcengineapi.com'], runOptions: ['remote', 'cloud', 'machine'],
    },
  }),
  pkg({
    installId: 'ad_aws_view', name: 'aws-view', displayName: L('AWS 只读查看', 'AWS read-only'), description: L('云服务器与费用', 'Servers and costs'),
    category: 'ops', source: 'third_party', publisher: 'github.com/someone', version: '0.3.0', state: 'disabled', runOn: { kind: 'machine', machineId: 'mc_ws', machineName: '工作站' },
    credentialLabel: L('AWS 访问密钥', 'AWS access key'), policy: policy(),
    permissions: {
      tools: [tool('list_instances', '查看云服务器', 'View servers', 'read'), tool('get_cost', '查看本月费用', 'View this month’s cost', 'read'), tool('list_buckets', '查看存储桶', 'View buckets', 'read'), tool('export_report', '导出报表', 'Export a report', 'unrated')],
      hosts: ['ec2.*.amazonaws.com', 'ce.us-east-1.amazonaws.com'], runOptions: ['machine'],
    },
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

const listing = (name: string, zh: string, en: string, dzh: string, _den: string, category: 'ops' | 'product' | 'other', version: string, extra: Partial<PluginListing> = {}): PluginListing =>
  ({ name, displayName: L(zh, en), description: dzh, category, source: 'official', version, ...extra })
const catalogSeed = (): PluginListing[] => [
  ...(withApps() ? [listing('ops', '运维', 'Ops', '各家云与服务的费用、资源与操作记录，在一页里看', 'Costs, resources and activity across your cloud services', 'ops', '1.0.0', { source: 'builtin', app: true })] : []),
  listing('cloudflare', 'Cloudflare', 'Cloudflare', '网站、域名解析与用量费用', 'Sites, DNS and usage costs', 'ops', '1.0.0'),
  listing('github', 'GitHub', 'GitHub', '仓库、议题与自托管执行器', 'Repos, issues and self-hosted runners', 'other', '1.2.0'),
  listing('postmark', 'Postmark', 'Postmark', '发信域名与发信账号', 'Sending domains and account', 'ops', '1.1.0', { iconSha256: 'sample-a' }),
  listing('aliyun', '阿里云', 'Alibaba Cloud', '云服务器、网络与费用', 'Servers, networking and billing', 'ops', '1.1.0', { iconSha256: 'sample-b' }),
  listing('volcengine', '火山引擎', 'Volcengine', '云服务器与费用', 'Servers and billing', 'ops', '1.0.0'),
  listing('robin', '知更', 'Robin', '计划、里程碑与判据', 'Plans, milestones and criteria', 'product', '1.4.0', { source: 'builtin', iconSha256: 'sample-missing' }),
  listing('xinfeng', '信蜂', 'Xinfeng Mail', '邮件收发与发信域名', 'Mail and sending domains', 'product', '2.0.1', { source: 'builtin' }),
  listing('keytail', '守狸', 'Keytail', '密钥保管', 'Credential vault', 'product', '1.3.0', { source: 'builtin' }),
  listing('tencent', '腾讯云', 'Tencent Cloud', '云服务器、域名与费用', 'Servers, domains and billing', 'ops', '1.0.0'),
  listing('aws', 'AWS', 'AWS', '云服务器、存储与费用', 'Servers, storage and billing', 'ops', '1.0.1'),
  listing('sentry', 'Sentry', 'Sentry', '线上报错与告警', 'Production errors and alerts', 'ops', '1.0.0'),
  listing('feishu', '飞书', 'Feishu', '消息、日程与文档', 'Messages, calendar and docs', 'other', '1.1.0'),
  listing('notion', 'Notion', 'Notion', '页面与数据库', 'Pages and databases', 'other', '1.0.0'),
  listing('linear', 'Linear', 'Linear', '议题、迭代与项目', 'Issues, cycles and projects', 'other', '1.0.0'),
  listing('stripe', 'Stripe', 'Stripe', '收款、订阅与退款', 'Payments, subscriptions and refunds', 'ops', '1.0.0'),
  listing('vercel', 'Vercel', 'Vercel', '部署、域名与用量', 'Deployments, domains and usage', 'ops', '1.0.0'),
]

const previewTools: Record<'official' | 'third_party', PluginTool[]> = {
  official: [
    tool('list_dns', '查看域名与解析记录', 'View domains and DNS records', 'read'), tool('get_billing', '查看用量费用', 'View usage costs', 'read'), tool('list_certs', '查看源站证书', 'View origin certificates', 'read'),
    tool('upsert_dns', '添加、修改解析记录', 'Add or edit DNS records', 'write'), tool('set_ssl', '设置加密模式', 'Set encryption mode', 'write'),
    tool('delete_dns', '删除解析记录', 'Delete DNS records', 'delete'), tool('revoke_cert', '吊销源站证书', 'Revoke an origin certificate', 'delete'),
  ],
  third_party: [tool('list_instances', '查看云服务器', 'View servers', 'read'), tool('get_cost', '查看本月费用', 'View this month’s cost', 'read'), tool('export_report', '导出报表', 'Export a report', 'unrated')],
}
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
function all(): PluginView[] {
  if (!items) items = seed()
  return items
}
/** 预览场景换上自己的一批插件；目录里也出现还没装的那几个。 */
let extra: PluginInstallPreview[] = []
export function setMockPlugins(list: PluginView[], offered: PluginInstallPreview[] = []): void { items = list; extra = offered }
/** 连接账号的示例（connectMock.ts）改的就是列表里的那一项。 */
export const mockPluginById = (id: string): PluginView | undefined => all().find((x) => x.installId === id)
function find(id: string): PluginView {
  const p = all().find((x) => x.installId === id)
  if (!p) throw new PluginApiError('not_found', 404)
  return p
}
const previews = new Map<string, PluginInstallPreview>()

export const mockPlugins = {
  async list() { await wait(); return all().map((x) => ({ ...x })) },
  async get(id: string) { await wait(120); return { ...find(id) } },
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
    const installed = new Map(all().map((x) => [x.name, x.installId]))
    const hit = [...extra.map((x) => x.listing), ...catalogSeed()]
      .map((x) => ({ ...x, installId: installed.get(x.name) }))
      .filter((x) => (!q.category || q.category === 'all' || x.category === q.category) && (!text || `${x.name} ${x.displayName.zh} ${x.displayName.en} ${x.description}`.toLowerCase().includes(text)))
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
    if (own) { previews.set(own.inspectId, own); return own }
    const third = !!url
    const found = third ? undefined : catalogSeed().find((x) => x.name === ('name' in input ? input.name : ''))
    const pv: PluginInstallPreview = {
      inspectId: `ins_${Date.now().toString(36)}`,
      listing: third
        ? listing('aws-view', 'AWS 只读查看', 'AWS read-only', '云服务器与费用', 'Servers and costs', 'ops', '0.3.0', { source: 'third_party' })
        : { ...(found ?? catalogSeed()[0]), ...(('version' in input && input.version) ? { version: input.version } : {}) },
      permissions: {
        tools: previewTools[third ? 'third_party' : 'official'],
        credentials: { fields: [{ key: 'token', label: third ? L('AWS 访问密钥 ID 与访问密钥', 'AWS access key ID and secret') : L('一个 Cloudflare 令牌', 'A Cloudflare token'), secret: true }], help: L('') },
        hosts: third ? ['ec2.*.amazonaws.com', 'ce.us-east-1.amazonaws.com'] : ['api.cloudflare.com'],
        runOptions: third ? ['machine'] : ['remote', 'cloud', 'machine'],
      },
      signed: !third, sha256: 'a1b2c3d4e5f6'.repeat(5), previewHash: `ph_${Date.now().toString(36)}`,
    }
    previews.set(pv.inspectId, pv)
    return pv
  },
  async install(input: PluginInstallInput): Promise<PluginView> {
    await wait(300)
    const pv = previews.get(input.inspectId)
    if (!pv) throw new PluginApiError('plugin_preview_stale', 409)
    const third = pv.listing.source === 'third_party'
    const p = pkg({
      installId: `ad_${pv.listing.name.replace(/\W+/g, '_')}`, name: pv.listing.name, displayName: pv.listing.displayName, description: L(pv.listing.description),
      category: pv.listing.category, source: pv.listing.source, publisher: third ? 'github.com/someone' : 'lumenlan', version: pv.listing.version,
      runOn: input.runOn, credentialLabel: pv.permissions.credentials?.fields[0]?.label, policy: input.policy, permissions: pv.permissions,
      ...(pv.permissions.connect ? { credentialState: 'needs_binding' as const, connection: { status: 'not_connected' as const } } : {}),
    })
    items = [p, ...all().filter((x) => x.installId !== p.installId)]
    return { ...p }
  },
  async setState(id: string, state: 'active' | 'disabled', runOn?: PluginRunOn) { await wait(); const p = find(id); p.state = state; if (runOn) p.runOn = runOn; return { ...p } },
  async upgrade(id: string) { await wait(); const p = find(id); p.version = p.availableVersion; p.availableVersion = undefined; p.availableDiff = undefined; return { ...p } },
  async uninstall(id: string) { await wait(); items = all().filter((x) => x.installId !== id) },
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
    items = [p, ...all()]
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
    items = [p, ...all()]
    return { ...p }
  },
  async signIn(id: string, token?: string) {
    await wait(300)
    const p = find(id)
    if (p.custom?.authKind === 'oauth') {
      // 示例：登录页在新窗口完成；这里直接记成已登录，让界面能走到下一步。
      p.credentialState = 'ready'
      return { authorizeUrl: 'https://auth.example.test/authorize?demo=1', plugin: { ...p } }
    }
    if (!token?.trim()) throw new PluginApiError('mcp_binding_invalid', 422)
    p.credentialState = 'ready'
    return { plugin: { ...p } }
  },
}

// i18n-allow-block-end

// 插件页的开发示例数据（只在 dev 的 ?mock=1 下被动态引入，生产构建摇掉）。
// 一屏覆盖全部状态：官方正常（带卡片）、有新版本、已撤回、第三方已停用、自建服务正常 / 需要登录 / 读不到工具、自建说明。
// ?plugins=empty 看空态。
import type { OpsPolicy, OpsToolView } from '../wire/events'
import type { PluginAbilityRef, PluginCatalogPage, PluginCatalogQuery, PluginDiffLine, PluginGuideInput, PluginInstallPreview, PluginListing, PluginMachine, PluginRunOn, PluginServiceInput, PluginView } from './plugins'

const wait = (ms = 160) => new Promise((r) => setTimeout(r, ms))
const policy = (p: Partial<OpsPolicy> = {}): OpsPolicy => ({ read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask', ...p })
const tool = (name: string, zh: string, en: string, risk: OpsToolView['risk']): OpsToolView => ({ name, label: { zh, en }, risk })

// i18n-allow-block: 开发示例数据，只在 dev 的 mock 分支存在，生产构建会摇掉
const seed = (): PluginView[] => [
  {
    installId: 'ad_postmark', serviceId: 'svc_cloud_b', kind: 'package', category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.1.0',
    name: { zh: 'Postmark', en: 'Postmark' }, description: { zh: '发信域名与发信账号', en: 'Sending domains and account' },
    state: 'active', credentialState: 'ready', runOn: { kind: 'cloud' },
    tools: [
      tool('get_account', '查看发信账号', 'View account', 'read'), tool('list_domains', '查看发信域名', 'View domains', 'read'),
      tool('create_domain', '添加发信域名', 'Add a domain', 'write'), tool('verify_dkim', '验证 DKIM', 'Verify DKIM', 'write'), tool('verify_return_path', '验证退信地址', 'Verify return path', 'write'),
      tool('delete_domain', '删除发信域名', 'Delete a domain', 'delete'),
    ],
    policy: policy(), hosts: ['api.postmarkapp.com'], credentialName: { zh: 'Postmark 账号令牌', en: 'Postmark account token' },
    cards: [
      { kind: 'stat', title: { zh: '发信域名', en: 'Domains' }, value: '2', unit: { zh: '个', en: '' }, note: { zh: '1 个待验证', en: '1 awaiting verification' } },
      { kind: 'status', title: { zh: '发信', en: 'Sending' }, tone: 'ok', label: { zh: '正常', en: 'Normal' }, note: { zh: '最近检查 3 分钟前', en: 'Checked 3 min ago' } },
      { kind: 'list', title: { zh: '待验证', en: 'Awaiting verification' }, rows: [{ label: 'mail.example.org', note: { zh: 'DKIM', en: 'DKIM' } }] },
      { kind: 'actions', title: { zh: '快捷操作', en: 'Quick actions' }, buttons: [{ zh: '验证 DKIM', en: 'Verify DKIM' }, { zh: '验证退信地址', en: 'Verify return path' }] },
    ],
    recent: { zh: '今天 · 验证 DKIM 1 次', en: 'Today · Verify DKIM once' },
  },
  {
    installId: 'ad_aliyun', serviceId: 'svc_cloud_a', kind: 'package', category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.2', availableVersion: '1.1.0',
    name: { zh: '阿里云', en: 'Alibaba Cloud' }, description: { zh: '云服务器、网络与账单', en: 'Servers, network and billing' },
    state: 'active', credentialState: 'ready', runOn: { kind: 'machine', machineName: '工作站' },
    tools: [
      tool('list_resources', '查看云服务器', 'View servers', 'read'), tool('list_network', '查看网络', 'View network', 'read'), tool('get_billing', '查看账单', 'View billing', 'read'),
      tool('start_server', '启动云服务器', 'Start a server', 'write'), tool('stop_server', '停止云服务器', 'Stop a server', 'write'),
      tool('quote_server', '新开云服务器', 'Create a server', 'cost'), tool('release_server', '释放云服务器', 'Release a server', 'delete'),
    ],
    policy: policy(), hosts: ['ecs.aliyuncs.com', 'business.aliyuncs.com'], credentialName: { zh: '阿里云运维子账号', en: 'Alibaba Cloud ops sub-account' },
    recent: { zh: '昨天 · 查看账单 3 次', en: 'Yesterday · View billing 3 times' },
  },
  {
    installId: 'ad_robin', kind: 'package', category: 'product', source: 'builtin', publisher: 'lumenlan', version: '1.4.0',
    name: { zh: '知更', en: 'Robin' }, description: { zh: '项目、里程碑与达成条件', en: 'Projects, milestones and criteria' },
    state: 'active', credentialState: 'none', runOn: { kind: 'cloud' },
    tools: [tool('list_projects', '查看项目', 'View projects', 'read'), tool('get_milestone', '查看里程碑', 'View milestones', 'read'), tool('update_criterion', '更新达成条件', 'Update criteria', 'write')],
    policy: policy(), hosts: ['robin.lumenlan.com'],
  },
  {
    installId: 'ad_volc', kind: 'package', category: 'ops', source: 'official', publisher: 'lumenlan', version: '1.0.0',
    name: { zh: '火山引擎', en: 'Volcengine' }, description: { zh: '云服务器、网络与账单', en: 'Servers, network and billing' },
    state: 'revoked', credentialState: 'ready', runOn: { kind: 'cloud' },
    tools: [tool('list_resources', '查看云服务器', 'View servers', 'read'), tool('get_billing', '查看账单', 'View billing', 'read'), tool('stop_server', '停止云服务器', 'Stop a server', 'write')],
    policy: policy(), hosts: ['open.volcengineapi.com'], credentialName: { zh: '火山引擎访问密钥', en: 'Volcengine access key' },
  },
  {
    installId: 'ad_aws_view', kind: 'package', category: 'ops', source: 'third_party', publisher: 'github.com/someone', version: '0.3.0',
    name: { zh: 'AWS 只读查看', en: 'AWS read-only' }, description: { zh: '云服务器与费用', en: 'Servers and costs' },
    state: 'disabled', credentialState: 'ready', runOn: { kind: 'machine', machineName: '工作站' },
    tools: [tool('list_instances', '查看云服务器', 'View servers', 'read'), tool('get_cost', '查看本月费用', 'View this month’s cost', 'read'), tool('list_buckets', '查看存储桶', 'View buckets', 'read'), tool('export_report', '导出报表', 'Export a report', 'unrated')],
    policy: policy(), hosts: ['ec2.*.amazonaws.com', 'ce.us-east-1.amazonaws.com'], credentialName: { zh: 'AWS 访问密钥', en: 'AWS access key' },
  },
  {
    installId: 'svc_pending', kind: 'custom_tools', category: 'custom', source: 'custom',
    name: { zh: '团队知识库', en: 'Team wiki' }, description: { zh: '团队文档与页面', en: 'Team docs and pages' },
    state: 'active', credentialState: 'needs_binding', runOn: { kind: 'remote' },
    tools: [
      tool('search', '搜索文档', 'Search docs', 'read'), tool('get_page', '读取页面', 'Read a page', 'read'), tool('list_spaces', '列出空间', 'List spaces', 'read'), tool('recent', '查看最近更新', 'View recent changes', 'read'),
      tool('create_page', '新建页面', 'Create a page', 'unrated'), tool('archive_page', '归档页面', 'Archive a page', 'unrated'),
    ],
    custom: { endpointHost: 'wiki.example.test', authKind: 'oauth', egress: null, audience: { scope: 'team', name: '平台组', members: 12 } },
  },
  {
    installId: 'svc_authorized', kind: 'custom_tools', category: 'custom', source: 'custom',
    name: { zh: '文档中心', en: 'Docs center' }, description: { zh: '公司文档与报表', en: 'Company docs and reports' },
    state: 'active', credentialState: 'ready', runOn: { kind: 'remote' },
    tools: [tool('report.read', '查看报表', 'View reports', 'read'), tool('doc.search', '搜索文档', 'Search docs', 'read'), tool('report.write', '更新报表', 'Update reports', 'unrated')],
    custom: { endpointHost: 'docs.example.test', authKind: 'token', egress: { machineName: '工作站' }, audience: { scope: 'user' } },
    recent: { zh: '今天 · 搜索文档 6 次', en: 'Today · Search docs 6 times' },
  },
  {
    installId: 'svc_cat_mine', kind: 'custom_tools', category: 'custom', source: 'custom',
    name: { zh: '问卷收集', en: 'Survey desk' }, description: { zh: '问卷与回收结果', en: 'Surveys and responses' },
    state: 'active', credentialState: 'ready', runOn: { kind: 'remote' }, unreachable: true,
    tools: [],
    custom: { endpointHost: 'survey.example.test', authKind: 'token', egress: null, audience: { scope: 'user' } },
  },
  {
    installId: 'sk_review', kind: 'custom_guide', category: 'custom', source: 'custom',
    name: { zh: '代码评审守则', en: 'Code review guide' }, description: { zh: '评审合并请求时先读它', en: 'Read before reviewing a pull request' },
    state: 'active', credentialState: 'none', runOn: { kind: 'remote' }, tools: [],
    custom: {
      audience: { scope: 'user' }, when: '评审合并请求时先读它',
      body: '## 评审顺序\n\n1. 先看改动范围是否超出需求\n2. 新增测试要写明判据编号\n3. 发现问题只报缺口，不直接改代码\n\n## 不放行的情况\n\n- 旧方案的代码没有删干净\n- 测试的预期取自被测代码本身',
      toolRefs: [{ plugin: { zh: '文档中心', en: 'Docs center' }, tool: { zh: '查看报表', en: 'View reports' } }, { plugin: { zh: '团队知识库', en: 'Team wiki' }, tool: { zh: '搜索文档', en: 'Search docs' } }],
    },
  },
  {
    installId: 'skill_release', kind: 'custom_guide', category: 'custom', source: 'custom',
    name: { zh: '发版检查清单', en: 'Release checklist' }, description: { zh: '准备发版时读', en: 'Read before a release' },
    state: 'disabled', credentialState: 'none', runOn: { kind: 'remote' }, tools: [],
    custom: { audience: { scope: 'team', name: '平台组', members: 12 }, when: '准备发版时读', body: '1. 发布线上的修复先回合\n2. 迁移与回滚都要演练过', toolRefs: [] },
  },
]

const L = (id: string, zh: string, en: string, dzh: string, den: string, category: 'ops' | 'product' | 'other', version: string, extra: Partial<PluginListing> = {}): PluginListing =>
  ({ id, name: { zh, en }, description: { zh: dzh, en: den }, category, source: 'official', version, ...extra })
const catalogSeed = (): PluginListing[] => [
  L('cloudflare', 'Cloudflare', 'Cloudflare', '网站、域名解析与用量费用', 'Sites, DNS and usage costs', 'ops', '1.0.0'),
  L('github', 'GitHub', 'GitHub', '仓库、议题与自托管执行器', 'Repos, issues and self-hosted runners', 'other', '1.2.0'),
  L('postmark', 'Postmark', 'Postmark', '发信域名与发信账号', 'Sending domains and account', 'ops', '1.1.0', { installId: 'ad_postmark' }),
  L('aliyun', '阿里云', 'Alibaba Cloud', '云服务器、网络与费用', 'Servers, networking and billing', 'ops', '1.1.0', { installId: 'ad_aliyun' }),
  L('volcengine', '火山引擎', 'Volcengine', '云服务器与费用', 'Servers and billing', 'ops', '1.0.0', { installId: 'ad_volc' }),
  L('robin', '知更', 'Robin', '计划、里程碑与判据', 'Plans, milestones and criteria', 'product', '1.4.0', { source: 'builtin', installId: 'ad_robin' }),
  L('xinfeng', '信蜂', 'Xinfeng Mail', '邮件收发与发信域名', 'Mail and sending domains', 'product', '2.0.1', { source: 'builtin' }),
  L('keytail', '守狸', 'Keytail', '密钥保管', 'Credential vault', 'product', '1.3.0', { source: 'builtin' }),
  L('tencent', '腾讯云', 'Tencent Cloud', '云服务器、域名与费用', 'Servers, domains and billing', 'ops', '1.0.0'),
  L('aws', 'AWS', 'AWS', '云服务器、存储与费用', 'Servers, storage and billing', 'ops', '1.0.1'),
  L('sentry', 'Sentry', 'Sentry', '线上报错与告警', 'Production errors and alerts', 'ops', '1.0.0'),
  L('feishu', '飞书', 'Feishu', '消息、日程与文档', 'Messages, calendar and docs', 'other', '1.1.0'),
  L('notion', 'Notion', 'Notion', '页面与数据库', 'Pages and databases', 'other', '1.0.0'),
  L('linear', 'Linear', 'Linear', '议题、迭代与项目', 'Issues, cycles and projects', 'other', '1.0.0'),
  L('stripe', 'Stripe', 'Stripe', '收款、订阅与退款', 'Payments, subscriptions and refunds', 'ops', '1.0.0'),
  L('vercel', 'Vercel', 'Vercel', '部署、域名与用量', 'Deployments, domains and usage', 'ops', '1.0.0'),
]

const previews: Record<'official' | 'third_party', PluginInstallPreview> = {
  official: {
    name: { zh: 'Cloudflare', en: 'Cloudflare' }, version: '1.0.0', source: 'official', publisher: 'lumenlan', runOptions: ['cloud', 'machine'], machines: ['工作站', 'MacBook'],
    tools: [
      tool('list_dns', '查看域名与解析记录', 'View domains and DNS records', 'read'), tool('get_billing', '查看用量费用', 'View usage costs', 'read'), tool('list_certs', '查看源站证书', 'View origin certificates', 'read'),
      tool('upsert_dns', '添加、修改解析记录', 'Add or edit DNS records', 'write'), tool('set_ssl', '设置加密模式', 'Set encryption mode', 'write'),
      tool('delete_dns', '删除解析记录', 'Delete DNS records', 'delete'), tool('revoke_cert', '吊销源站证书', 'Revoke an origin certificate', 'delete'),
    ],
    policy: policy(), credential: { zh: '一个 Cloudflare 令牌', en: 'A Cloudflare token' }, hosts: ['api.cloudflare.com'],
  },
  third_party: {
    name: { zh: 'AWS 只读查看', en: 'AWS read-only' }, version: '0.3.0', source: 'third_party', publisher: 'github.com/someone', runOptions: ['machine'], machines: ['工作站', 'MacBook'],
    tools: [tool('list_instances', '查看云服务器', 'View servers', 'read'), tool('get_cost', '查看本月费用', 'View this month’s cost', 'read'), tool('export_report', '导出报表', 'Export a report', 'unrated')],
    policy: policy(), credential: { zh: 'AWS 访问密钥 ID 与访问密钥', en: 'AWS access key ID and secret' }, hosts: ['ec2.*.amazonaws.com', 'ce.us-east-1.amazonaws.com'],
  },
}

const diffSeed: PluginDiffLine[] = [
  { change: 'added', label: { zh: '创建快照', en: 'Create a snapshot' }, note: { zh: '会产生费用，每次先问你', en: 'Costs money; asks you every time' } },
  { change: 'added', label: { zh: '查看快照', en: 'View snapshots' } },
  { change: 'stricter', label: { zh: '解绑固定公网地址', en: 'Unbind a static IP' }, note: { zh: '从「修改」改为「删除」，每次先问你', en: 'Moves from Change to Delete; asks you every time' } },
  { change: 'removed', label: { zh: '查看网络', en: 'View network' } },
]
const machinesSeed: PluginMachine[] = [{ name: '工作站', online: true }, { name: 'MacBook', online: true }, { name: '家里的台式机', online: false }]
const teamsSeed = ['平台组', '运营组']
const checkedTools = (): OpsToolView[] => [
  tool('search', '搜索工单', 'Search tickets', 'read'), tool('get', '查看工单详情', 'View a ticket', 'read'),
  tool('comment', '回复工单', 'Reply to a ticket', 'unrated'), tool('close', '关闭工单', 'Close a ticket', 'unrated'),
]
const refsSeed: PluginAbilityRef[] = [
  { ref: 'docs__report_read', plugin: { zh: '文档中心', en: 'Docs center' }, tool: { zh: '查看报表', en: 'View reports' } },
  { ref: 'docs__doc_search', plugin: { zh: '文档中心', en: 'Docs center' }, tool: { zh: '搜索文档', en: 'Search docs' } },
  { ref: 'docs__report_write', plugin: { zh: '文档中心', en: 'Docs center' }, tool: { zh: '更新报表', en: 'Update reports' } },
  { ref: 'kb__search', plugin: { zh: '团队知识库', en: 'Team wiki' }, tool: { zh: '搜索文档', en: 'Search docs' } },
  { ref: 'kb__get_page', plugin: { zh: '团队知识库', en: 'Team wiki' }, tool: { zh: '读取页面', en: 'Read a page' } },
  { ref: 'postmark__list_domains', plugin: { zh: 'Postmark', en: 'Postmark' }, tool: { zh: '查看发信域名', en: 'View sending domains' } },
]
const guideRefsSeed: Record<string, string[]> = { sk_review: ['docs__report_read', 'kb__search'], skill_release: [] }
// i18n-allow-block-end

let items: PluginView[] | null = null
const empty = () => new URLSearchParams(location.search).get('plugins') === 'empty'
function all(): PluginView[] {
  if (!items) items = empty() ? [] : seed()
  return items
}
function find(id: string): PluginView {
  const p = all().find((x) => x.installId === id)
  if (!p) throw new Error('not found')
  return p
}

export const mockPlugins = {
  async list() { await wait(); return all().map((x) => ({ ...x })) },
  /** 目录分页：示例每页 6 条（正式接口每页 20 条），好在示例数据里看到「到底取下一页」。?catalog=fail 看读不到，?catalog=slow 看读取中。 */
  async catalog(q: PluginCatalogQuery = {}): Promise<PluginCatalogPage> {
    const mode = new URLSearchParams(location.search).get('catalog')
    await wait(mode === 'slow' ? 600_000 : q.cursor ? 700 : 260)
    if (mode === 'fail') throw new Error('catalog unavailable')
    const text = (q.q ?? '').trim().toLowerCase()
    const installed = new Set(all().map((x) => x.installId))
    const hit = catalogSeed()
      .map((x) => ({ ...x, installId: x.installId && installed.has(x.installId) ? x.installId : installed.has(`ad_${x.id}`) ? `ad_${x.id}` : undefined }))
      .filter((x) => (!q.category || q.category === 'all' || x.category === q.category) && (!text || `${x.id} ${x.name.zh} ${x.name.en} ${x.description.zh} ${x.description.en}`.toLowerCase().includes(text)))
    const at = Number(q.cursor ?? 0) || 0
    const items = hit.slice(at, at + 6)
    return { items, nextCursor: at + 6 < hit.length ? String(at + 6) : undefined }
  },
  async preview(which: 'official' | 'third_party', listing?: PluginListing) {
    await wait(260)
    const pv = previews[which]
    return listing ? { ...pv, name: listing.name, version: listing.version } : pv
  },
  async upgradeDiff(_id: string) { await wait(); return diffSeed },
  async setState(id: string, state: 'active' | 'disabled') { await wait(); const p = find(id); p.state = state; return { ...p } },
  async upgrade(id: string) { await wait(); const p = find(id); p.version = p.availableVersion; p.availableVersion = undefined; return { ...p } },
  async uninstall(id: string) { await wait(); items = all().filter((x) => x.installId !== id) },
  async install(pv: PluginInstallPreview, runOn: PluginRunOn): Promise<PluginView> {
    await wait(300)
    const p: PluginView = {
      installId: `ad_${pv.name.en.toLowerCase().replace(/\W+/g, '_')}`, kind: 'package', category: 'ops', source: pv.source, publisher: pv.publisher, version: pv.version,
      name: pv.name, description: { zh: '', en: '' }, state: 'active', credentialState: 'ready', runOn,
      tools: pv.tools, policy: pv.policy, hosts: pv.hosts, credentialName: pv.credential,
    }
    items = [p, ...all()]
    return { ...p }
  },
  async setPolicy(id: string, pol: OpsPolicy) { await wait(); const p = find(id); p.policy = pol; return { ...p } },
  async setRunOn(id: string, runOn: PluginRunOn) { await wait(); const p = find(id); p.runOn = runOn; return { ...p } },
  async machines() { await wait(80); return machinesSeed },
  async teams() { await wait(80); return teamsSeed },
  async checkService(input: PluginServiceInput) {
    await wait(500)
    if (/fail|down/.test(input.endpoint)) throw new Error('unreachable')
    return { tools: checkedTools(), policy: policy(), authKind: input.authKind === 'auto' ? ('oauth' as const) : input.authKind }
  },
  async saveService(input: PluginServiceInput, id?: string): Promise<PluginView> {
    await wait(300)
    let host = input.endpoint
    try { host = new URL(input.endpoint).host } catch { /* 原样显示 */ }
    const custom = { endpointHost: host, authKind: input.authKind === 'auto' ? ('oauth' as const) : input.authKind, egress: input.egressMachine ? { machineName: input.egressMachine } : null, audience: input.audience === 'team' ? { scope: 'team' as const, name: input.team, members: 12 } : { scope: 'user' as const } }
    if (id) {
      const p = find(id)
      p.name = { zh: input.displayName, en: input.displayName }
      p.custom = { ...p.custom, ...custom }
      if (input.policy) p.policy = input.policy
      return { ...p }
    }
    const p: PluginView = {
      installId: `svc_${Date.now()}`, kind: 'custom_tools', category: 'custom', source: 'custom', name: { zh: input.displayName, en: input.displayName }, description: { zh: '', en: '' },
      state: 'active', credentialState: custom.authKind === 'none' ? 'none' : custom.authKind === 'token' && input.token ? 'ready' : 'needs_binding', runOn: { kind: 'remote' },
      tools: checkedTools(), custom,
    }
    items = [p, ...all()]
    return { ...p }
  },
  async abilityRefs() { await wait(80); return refsSeed },
  async guideRefs(id: string) { await wait(80); return guideRefsSeed[id] ?? [] },
  async saveGuide(input: PluginGuideInput, id?: string): Promise<PluginView> {
    await wait(300)
    const toolRefs = refsSeed.filter((r) => input.refs.includes(r.ref)).map((r) => ({ plugin: r.plugin, tool: r.tool }))
    const custom = { audience: input.audience === 'team' ? { scope: 'team' as const, name: input.team, members: 12 } : { scope: 'user' as const }, when: input.when, body: input.body, toolRefs }
    if (id) {
      const p = find(id)
      p.name = { zh: input.title, en: input.title }
      p.description = { zh: input.when, en: input.when }
      p.custom = custom
      guideRefsSeed[id] = input.refs
      return { ...p }
    }
    const p: PluginView = {
      installId: `sk_${Date.now()}`, kind: 'custom_guide', category: 'custom', source: 'custom', name: { zh: input.title, en: input.title }, description: { zh: input.when, en: input.when },
      state: 'active', credentialState: 'none', runOn: { kind: 'remote' }, tools: [], custom,
    }
    guideRefsSeed[p.installId] = input.refs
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
    if (!token?.trim()) throw new Error('empty token')
    p.credentialState = 'ready'
    return { plugin: { ...p } }
  },
}

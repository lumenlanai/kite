// 目录里每一家的示例：条目、连接方式、能做什么（只在 dev 的 mock 分支被动态引入，生产构建摇掉）。
// GitHub、Cloudflare、Postmark、阿里云、火山引擎的连接方式与教程取自各家插件自己的清单（../dev/plugin-connect.json），其余按各家常见的方式写。
import type { LocalText, OpsCredField } from '../wire/events'
import type { PluginConnectMethod, PluginListing, PluginPermissions, PluginTool } from '../wire/plugins'
import type { VaultType } from '../wire/vault'
import published from '../dev/plugin-connect.json'

// i18n-allow-block: 开发示例数据，只在 dev 的 mock 分支存在，生产构建会摇掉
const L = (zh: string, en = zh): LocalText => ({ zh, en })
type Row = [zh: string, en: string]
const tools = (rows: Record<string, [...Row, PluginTool['risk']]>): PluginTool[] => Object.entries(rows).map(([name, [zh, en, risk]]) => ({ name, label: L(zh, en), risk }))

interface Sample { site: LocalText; hosts: string[]; methods: PluginConnectMethod[] }
const login = (site: LocalText, host: string, scopes: Row[]): PluginConnectMethod =>
  ({ id: 'oauth', kind: 'oauth', label: L('授权登录', `Sign in with ${site.en}`), recipients: [{ kind: 'kite_signs', hosts: [host] }], scopes: scopes.map(([zh, en]) => ({ label: L(zh, en) })) })
const secret = (id: string, type: string, label: LocalText, help: LocalText, fields: OpsCredField[], recipient: PluginConnectMethod['recipients'][number]): PluginConnectMethod =>
  ({ id: type, kind: 'secret', label, help, fields, vaultType: `${id}/${type}`, checked: true, recipients: [recipient] })
const token = (id: string, host: string, label: LocalText, help: LocalText): PluginConnectMethod =>
  secret(id, 'api_token', label, help, [{ key: 'token', label: L('令牌', 'Token'), secret: true }], { kind: 'kite_signs', hosts: [host] })
const pair = (id: string, hosts: string[], help: LocalText, a: string, b: string): PluginConnectMethod =>
  secret(id, 'access_key', L('访问密钥', 'Access key'), help, [{ key: 'access_key_id', label: L(a), secret: false }, { key: 'access_key_secret', label: L(b), secret: true }], { kind: 'plugin_per_call', hosts })
const signIn = (site: LocalText, host: string, scopes: Row[], ...more: PluginConnectMethod[]): Sample => ({ site, hosts: [host], methods: [login(site, host, scopes), ...more] })
const keyed = (site: LocalText, method: PluginConnectMethod): Sample => ({ site, hosts: method.recipients[0]!.hosts, methods: [method] })

const awsKey = (hosts: string[]) => keyed(L('AWS'), pair('aws', hosts, L('填 IAM 用户的访问密钥，不要用根用户的。', 'Enter an IAM user’s key, not the root user’s.'), 'Access key ID', 'Secret access key'))
const SAMPLES: Record<string, Sample> = {
  ...(published as unknown as Record<string, Sample>),
  tencent: keyed(L('腾讯云', 'Tencent Cloud'), pair('tencent', ['cvm.tencentcloudapi.com', 'dnspod.tencentcloudapi.com', 'billing.tencentcloudapi.com'], L('填子用户的密钥，不要用主账号的。', 'Enter a sub-user’s key, not your main account’s.'), 'SecretId', 'SecretKey')),
  aws: awsKey(['ec2.*.amazonaws.com', 's3.*.amazonaws.com', 'ce.us-east-1.amazonaws.com']),
  'aws-view': awsKey(['ec2.*.amazonaws.com', 'ce.us-east-1.amazonaws.com']),
  sentry: keyed(L('Sentry'), token('sentry', 'sentry.io', L('用户令牌', 'User token'), L('填你在 Sentry 建的用户令牌。', 'Enter a user token you made in Sentry.'))),
  stripe: keyed(L('Stripe'), token('stripe', 'api.stripe.com', L('受限密钥', 'Restricted key'), L('填只开了所需权限的受限密钥。', 'Enter a restricted key with only the permissions you need.'))),
  vercel: keyed(L('Vercel'), token('vercel', 'api.vercel.com', L('访问令牌', 'Access token'), L('填你在 Vercel 账号设置里建的令牌。', 'Enter a token you made in your Vercel account settings.'))),
  feishu: signIn(L('飞书', 'Feishu'), 'open.feishu.cn', [['收发消息', 'Send and receive messages'], ['查看和安排日程', 'View and schedule events'], ['读写你能打开的文档', 'Read and write docs you can open']]),
  notion: signIn(L('Notion'), 'api.notion.com', [['读写你选中的页面和数据库', 'Read and write the pages and databases you pick']], token('notion', 'api.notion.com', L('填令牌', 'Use a token'), L('填内部集成的令牌。', 'Enter an internal integration token.'))),
  linear: signIn(L('Linear'), 'api.linear.app', [['查看工作区', 'View your workspace'], ['新建和更新议题', 'Create and update issues']], token('linear', 'api.linear.app', L('填密钥', 'Use an API key'), L('填个人 API 密钥。', 'Enter a personal API key.'))),
  robin: signIn(L('知更', 'Robin'), 'robin.lumenlan.com', [['查看项目和里程碑', 'View projects and milestones'], ['更新达成条件', 'Update criteria']]),
  xinfeng: signIn(L('信蜂', 'Xinfeng Mail'), 'xinfeng.lumenlan.com', [['查看和发送邮件', 'Read and send mail'], ['管理发信域名', 'Manage sending domains']]),
  keytail: signIn(L('守狸', 'Keytail'), 'keytail.lumenlan.com', [['查看密钥的名称和用途', 'View the names and uses of keys'], ['申请使用密钥', 'Request access to keys']]),
}
/** 这一家的账号怎么连：并进插件的 permissions。 */
const sampleAccount = (name: string): Pick<PluginPermissions, 'connectSite' | 'connect'> => ({ connectSite: SAMPLES[name]!.site, connect: SAMPLES[name]!.methods })
/** 这一家的密钥在保险箱里是哪一种。 */
export function sampleVaultType(name: string): VaultType {
  const m = SAMPLES[name]!.methods.find((x) => x.kind === 'secret')!
  return { key: m.vaultType!, site: SAMPLES[name]!.site, type: m.label, fields: m.fields! }
}

const servers = (more: Parameters<typeof tools>[0] = {}) => tools({
  list_resources: ['查看云服务器', 'View servers', 'read'], get_billing: ['查看账单', 'View billing', 'read'],
  start_server: ['启动云服务器', 'Start a server', 'write'], stop_server: ['停止云服务器', 'Stop a server', 'write'], ...more,
})
const TOOLS: Record<string, PluginTool[]> = {
  cloudflare: tools({
    list_dns: ['查看域名与解析记录', 'View domains and DNS records', 'read'], get_billing: ['查看用量费用', 'View usage costs', 'read'], list_certs: ['查看源站证书', 'View origin certificates', 'read'],
    upsert_dns: ['添加、修改解析记录', 'Add or edit DNS records', 'write'], set_ssl: ['设置加密模式', 'Set encryption mode', 'write'],
    delete_dns: ['删除解析记录', 'Delete DNS records', 'delete'], revoke_cert: ['吊销源站证书', 'Revoke an origin certificate', 'delete'],
  }),
  github: tools({ list_repos: ['查看仓库', 'View repositories', 'read'], list_issues: ['查看议题', 'View issues', 'read'], list_runners: ['查看自托管执行器', 'View self-hosted runners', 'read'], create_issue: ['新建议题', 'Create an issue', 'write'], delete_file: ['删除文件', 'Delete a file', 'delete'] }),
  postmark: tools({
    get_account: ['查看发信账号', 'View account', 'read'], list_domains: ['查看发信域名', 'View domains', 'read'], create_domain: ['添加发信域名', 'Add a domain', 'write'],
    verify_dkim: ['验证 DKIM', 'Verify DKIM', 'write'], verify_return_path: ['验证退信地址', 'Verify return path', 'write'], delete_domain: ['删除发信域名', 'Delete a domain', 'delete'],
  }),
  aliyun: servers({ list_network: ['查看网络', 'View network', 'read'], unbind_eip: ['解绑固定公网地址', 'Unbind a static IP', 'write'], quote_server: ['新开云服务器', 'Create a server', 'cost'], release_server: ['释放云服务器', 'Release a server', 'delete'] }),
  volcengine: servers(),
  tencent: servers({ list_domains: ['查看域名', 'View domains', 'read'] }),
  aws: servers({ list_buckets: ['查看存储桶', 'View buckets', 'read'] }),
  'aws-view': tools({ list_instances: ['查看云服务器', 'View servers', 'read'], get_cost: ['查看本月费用', 'View this month’s cost', 'read'], list_buckets: ['查看存储桶', 'View buckets', 'read'], export_report: ['导出报表', 'Export a report', 'unrated'] }),
  sentry: tools({ list_issues: ['查看报错', 'View errors', 'read'], list_alerts: ['查看告警', 'View alerts', 'read'], resolve_issue: ['标记为已解决', 'Mark as resolved', 'write'] }),
  stripe: tools({ list_payments: ['查看收款', 'View payments', 'read'], list_subscriptions: ['查看订阅', 'View subscriptions', 'read'], create_refund: ['退款', 'Refund a payment', 'cost'] }),
  vercel: tools({ list_deployments: ['查看部署', 'View deployments', 'read'], get_usage: ['查看用量', 'View usage', 'read'], redeploy: ['重新部署', 'Redeploy', 'write'], remove_domain: ['移除域名', 'Remove a domain', 'delete'] }),
  feishu: tools({ list_events: ['查看日程', 'View events', 'read'], read_doc: ['读取文档', 'Read a doc', 'read'], send_message: ['发送消息', 'Send a message', 'write'] }),
  notion: tools({ search: ['搜索页面', 'Search pages', 'read'], get_page: ['读取页面', 'Read a page', 'read'], update_page: ['更新页面', 'Update a page', 'write'] }),
  linear: tools({ list_issues: ['查看议题', 'View issues', 'read'], list_cycles: ['查看迭代', 'View cycles', 'read'], create_issue: ['新建议题', 'Create an issue', 'write'] }),
  robin: tools({ list_projects: ['查看项目', 'View projects', 'read'], get_milestone: ['查看里程碑', 'View milestones', 'read'], update_criterion: ['更新达成条件', 'Update criteria', 'write'] }),
  xinfeng: tools({ list_mail: ['查看邮件', 'View mail', 'read'], list_domains: ['查看发信域名', 'View sending domains', 'read'], send_mail: ['发送邮件', 'Send mail', 'write'] }),
  keytail: tools({ list_keys: ['查看密钥名称', 'View key names', 'read'], request_key: ['申请使用密钥', 'Request access to a key', 'write'] }),
}
const CLOUD = ['remote', 'cloud', 'machine']
/** 目录里的一家装上后要的权限；没有账号要连的（应用）只有能做什么。 */
export const samplePermissions = (name: string, runOptions = CLOUD): PluginPermissions =>
  SAMPLES[name] ? { tools: TOOLS[name] ?? [], hosts: SAMPLES[name]!.hosts, runOptions, ...sampleAccount(name) } : { tools: [], hosts: [], runOptions: ['remote'] }

const listing = (name: string, zh: string, en: string, description: string, category: 'ops' | 'product' | 'other', version: string, extra: Partial<PluginListing> = {}): PluginListing =>
  ({ name, displayName: L(zh, en), description: L(description), category, source: 'official', version, connects: !!SAMPLES[name], ...extra })
/** 从地址安装时读到的那一个。 */
export const thirdListing = (): PluginListing => listing('aws-view', 'AWS 只读查看', 'AWS read-only', '云服务器与费用', 'ops', '0.3.0', { source: 'third_party' })
export const catalogSeed = (withApps: boolean): PluginListing[] => [
  ...(withApps ? [listing('ops', '运维', 'Ops', '各家云与服务的费用、资源与操作记录，在一页里看', 'ops', '1.0.0', { source: 'builtin', app: true })] : []),
  listing('cloudflare', 'Cloudflare', 'Cloudflare', '网站、域名解析与用量费用', 'ops', '1.0.0'),
  listing('github', 'GitHub', 'GitHub', '仓库、议题与自托管执行器', 'other', '1.2.0'),
  listing('postmark', 'Postmark', 'Postmark', '发信域名与发信账号', 'ops', '1.1.0', { iconSha256: 'sample-a' }),
  listing('aliyun', '阿里云', 'Alibaba Cloud', '云服务器、网络与费用', 'ops', '1.1.0', { iconSha256: 'sample-b' }),
  listing('volcengine', '火山引擎', 'Volcengine', '云服务器与费用', 'ops', '1.0.0'),
  listing('robin', '知更', 'Robin', '计划、里程碑与判据', 'product', '1.4.0', { source: 'builtin', iconSha256: 'sample-missing' }),
  listing('xinfeng', '信蜂', 'Xinfeng Mail', '邮件收发与发信域名', 'product', '2.0.1', { source: 'builtin' }),
  listing('keytail', '守狸', 'Keytail', '密钥保管', 'product', '1.3.0', { source: 'builtin' }),
  listing('tencent', '腾讯云', 'Tencent Cloud', '云服务器、域名与费用', 'ops', '1.0.0'),
  listing('aws', 'AWS', 'AWS', '云服务器、存储与费用', 'ops', '1.0.1'),
  listing('sentry', 'Sentry', 'Sentry', '线上报错与告警', 'ops', '1.0.0'),
  listing('feishu', '飞书', 'Feishu', '消息、日程与文档', 'other', '1.1.0'),
  listing('notion', 'Notion', 'Notion', '页面与数据库', 'other', '1.0.0'),
  listing('linear', 'Linear', 'Linear', '议题、迭代与项目', 'other', '1.0.0'),
  listing('stripe', 'Stripe', 'Stripe', '收款、订阅与退款', 'ops', '1.0.0'),
  listing('vercel', 'Vercel', 'Vercel', '部署、域名与用量', 'ops', '1.0.0'),
]
// i18n-allow-block-end

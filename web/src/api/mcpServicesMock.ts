// 「MCP 服务」「Skill」的 mock（只在 dev 的 mock 分支被调用）：内存里一份，八种访问状态各有一行，登记 / 绑定 / 停用 / 删除都能点通。
// 地址里带 deny / down / plain 分别扮演「不允许 / 连不上 / 不是 MCP」，令牌写 bad 扮演「被服务拒绝」，方便视觉门与手点。
// 登记检查的其余情形：cert-self / cert-issuer / cert-name / cert-expired 是证书不被信任（粘贴任意证书后 self / issuer 通过；cert-bare 不带证书详情），
// authx（选「无需登录」或「网页登录授权」）是登录方式不符，pub（选「自动识别」）要登记人明确选，internal（非组织层）是内网地址层级不对，
// secret（选「网页登录授权」）还要补客户端密钥；其余按所选方式通过，无需登录 = ready，其余 = member_binding。
import { McpApiError } from './mcpServicesApi'
import type { DecisionView, MCPChangeResult } from '../wire/events'
import type {
  MCPBindingView,
  MCPCertProblem,
  MCPChangeView,
  MCPEffectiveView,
  MCPEgressMachine,
  MCPLimitsView,
  MCPLimitValues,
  MCPOAuthInput,
  MCPServiceAccess,
  MCPServiceCheckResponse,
  MCPServiceInput,
  MCPServicePatch,
  MCPServiceToolView,
  MCPServiceView,
  MCPToolMine,
  OpsCredentialCountsReply,
  SkillDetail,
  SkillInput,
  SkillPatch,
  SkillView,
} from './mcpServices'

// i18n-allow-block: 示例账号的用户数据（服务显示名、工具说明、Skill 正文），只在 dev 的 mock 分支存在
function tool(name: string, readOnly: boolean, mine: MCPToolMine = 'usable', access: 'open' | 'grant' = 'open'): MCPServiceToolView {
  return { name, exposedName: `demo__${name}`, description: readOnly ? `只读：${name}` : `会改动数据：${name}`, readOnly, access, mine }
}
function service(id: string, name: string, displayName: string, access: MCPServiceAccess, extra: Partial<MCPServiceView> = {}): MCPServiceView {
  return {
    id, name, displayName, source: 'user', sourceName: '我的', authKind: 'token', state: 'enabled', access, manageable: true, endpoint: `https://${name}.example.test/mcp`,
    tools: [tool('report.read', true), tool('report.write', false)], ...extra,
  }
}

const seedServices = (): MCPServiceView[] => [
  service('svc_ready', 'crm', '客户资料库', 'available', { authKind: 'none' }),
  service('svc_unbound', 'tickets', '工单系统', 'unbound', { tools: [tool('ticket.list', true, 'needs_binding'), tool('ticket.close', false, 'needs_binding')] }),
  service('svc_pending', 'wiki', '团队知识库', 'pending', { authKind: 'oauth' }),
  service('svc_authorized', 'docs', '文档中心', 'authorized', { trustCerts: '-----BEGIN CERTIFICATE-----\nMIIBsample0fixture0certificate0text0only\n-----END CERTIFICATE-----' }),
  service('svc_expired', 'billing', '账单查询', 'expired', { authKind: 'oauth' }),
  service('svc_revoked', 'ledger', '总账', 'revoked', { source: 'org', sourceName: '组织', manageable: false, endpoint: undefined, revokedBy: 'Alice', revokedAt: Date.now() - 3600_000, tools: [tool('ledger.read', true, 'grant_revoked', 'grant')] }),
  service('svc_disabled', 'hr', '人事系统', 'disabled', { source: 'org', sourceName: '组织', manageable: false, endpoint: undefined, state: 'disabled' }),
  service('svc_shadowed', 'tickets2', '工单系统（团队）', 'shadowed', { source: 'team', sourceName: '团队', manageable: false, endpoint: undefined, shadowedBy: 'org' }),
  service('svc_catalog', 'metrics', '指标看板', 'unbound', { setup: 'catalog_needs_binding', tools: [] }),
  service('svc_secret', 'sso', '统一登录服务', 'unbound', { authKind: 'oauth', setup: 'client_secret_required' }),
  // 绑定了电脑的服务：六种电脑状态与「还要确认地址」各一行。
  service('svc_eg_online', 'intranet', '内网工单', 'authorized', { egress: { machineId: 'm_office', machineName: '办公室台式机', state: 'online', hosts: ['tickets.corp.test:443'] } }),
  service('svc_eg_offline', 'lab', '实验室数据', 'authorized', { egress: { machineId: 'm_lab', machineName: '实验室工作站', state: 'offline', hosts: ['lab.corp.test:443'] } }),
  service('svc_eg_old', 'nas', '资料柜', 'authorized', { egress: { machineId: 'm_old', machineName: '旧笔记本', state: 'outdated', hosts: ['nas.corp.test:443'] } }),
  service('svc_eg_gone', 'archive', '归档库', 'authorized', { egress: { machineId: 'm_gone', machineName: '', state: 'removed', hosts: ['archive.corp.test:443'] } }),
  service('svc_eg_depoff', 'erp', '进销存', 'authorized', { egress: { machineId: 'm_office', machineName: '办公室台式机', state: 'deployment_off', hosts: ['erp.corp.test:443'] } }),
  service('svc_eg_shared', 'plainsvc', '内部看板', 'authorized', { endpoint: 'http://board.corp.test/mcp', egress: { machineId: 'm_shared', machineName: '共享的电脑', state: 'shared', hosts: ['board.corp.test:80'] } }),
  service('svc_eg_hosts', 'sso2', '内网登录', 'unbound', { authKind: 'oauth', setup: 'egress_hosts_required', egress: { machineId: 'm_office', machineName: '办公室台式机', state: 'online', hosts: ['sso.corp.test:443'], pendingHosts: ['auth.corp.test:443'] } }),
  // MCS-UX：补齐「组织 / 团队里能用的」「我自己停用的」「团队服务等管理员补设置」三种。
  service('svc_org_dir', 'directory', '公司通讯录', 'available', { authKind: 'none', source: 'org', sourceName: '组织', manageable: false, endpoint: undefined, tools: [tool('people.search', true), tool('people.get', true)] }),
  service('svc_team_kb', 'designkb', '设计素材库', 'authorized', { source: 'team', sourceName: '团队', manageable: false, endpoint: undefined }),
  service('svc_mine_off', 'notes', '会议纪要', 'disabled', { state: 'disabled' }),
  service('svc_team_secret', 'okr', '目标管理', 'unbound', { authKind: 'oauth', source: 'team', sourceName: '团队', manageable: false, endpoint: undefined, setup: 'client_secret_required' }),
  // MCS-XUX：后端真实会给的组合——已绑定但工具列表没读到（能管 / 不能管）、工具全没对你开放、电脑问题叠在绑定或确认地址上。
  service('svc_cat_mine', 'survey', '问卷收集', 'authorized', { setup: 'catalog_needs_binding', tools: [] }),
  service('svc_cat_team', 'roadmap', '产品路线图', 'authorized', { source: 'team', sourceName: '团队', manageable: false, endpoint: undefined, setup: 'catalog_needs_binding', tools: [] }),
  service('svc_closed', 'finance', '财务报表', 'authorized', { source: 'org', sourceName: '组织', manageable: false, endpoint: undefined, tools: [tool('fin.read', true, 'needs_grant', 'grant'), tool('fin.export', false, 'grant_revoked', 'grant')] }),
  service('svc_eg_off_unbound', 'devbox', '开发机文档', 'unbound', { egress: { machineId: 'm_lab', machineName: '实验室工作站', state: 'offline', hosts: ['devbox.corp.test:443'] } }),
  service('svc_eg_gone_hosts', 'portal', '内网门户', 'unbound', { authKind: 'oauth', setup: 'egress_hosts_required', egress: { machineId: 'm_gone2', machineName: '', state: 'removed', hosts: ['portal.corp.test:443'], pendingHosts: ['idp.corp.test:443'] } }),
]
// ?mcpMany=1：再加 24 个我登记的服务（翻页与搜索）；?mcpEmpty=1：一个服务都没有（空态）。
const MANY = ['销售线索', '合同台账', '采购审批', '库存盘点', '物流跟踪', '发票开具', '报销单据', '考勤记录', '招聘看板', '培训课程', '资产登记', '客服工单', '舆情监测', '数据仓库', '日志检索', '监控告警', '发布记录', '代码搜索', '设计稿库', '翻译记忆', '法务条款', '供应商库', '项目周报', '会议室预订']
const seedAll = (): MCPServiceView[] => {
  const p = new URLSearchParams(location.search)
  if (p.get('mcpEmpty') === '1') return []
  const base = seedServices()
  if (p.get('mcpMany') !== '1') return base
  return [...base, ...MANY.map((n, i) => service(`svc_many_${i}`, `m${i}x`, n, i % 5 === 0 ? 'expired' : 'authorized'))]
}
const MACHINES: MCPEgressMachine[] = [
  { id: 'm_office', name: '办公室台式机', state: 'online' }, { id: 'm_lab', name: '实验室工作站', state: 'offline' }, { id: 'm_old', name: '旧笔记本', state: 'outdated' },
]
const seedSkills = (): SkillView[] => [
  { id: 'sk_review', name: 'review-habit', title: '评审习惯', summary: '评审时先看风险再看风格', source: 'user', sourceName: '我的', state: 'enabled', effect: 'active', manageable: true, version: 1, toolRefs: [{ ref: 'docs/report.read', mine: 'usable' }, { ref: 'tickets/ticket.close', mine: 'needs_binding' }] },
  { id: 'sk_org', name: 'release-rules', title: '发布规范', summary: '发布前逐条核对清单', source: 'org', sourceName: '组织', state: 'enabled', effect: 'team_off', manageable: false, version: 3, publish: 'optional', toolRefs: [] },
]
const BODY = '## 评审习惯\n\n1. 先看风险\n2. 再看风格\n\n用到的工具会在下方列出。'
// i18n-allow-block-end

// 「等你决定」里的变更卡（?mockMcpCards=1）：登记、删除、Skill 改前改后。
// i18n-allow-block: 示例数据
const cardStatus: Record<string, 'answered'> = {}
const cardResult: Record<string, 'applied' | 'rejected'> = {}
const AGENT: DecisionView['asker'] = { kind: 'agent', name: 'Claude Code' }
const BODY_BEFORE = '1. 先看风险\n2. 再看风格'
const BODY_AFTER = '1. 先看风险\n2. 再看风格\n3. 最后核对工具权限'
const MEMBERS12 = ['张三', '李四', '王五', '赵六', '钱七', '孙八', '周九', '吴十', '郑一', '冯二', '陈三', '褚四']
function cardList(): DecisionView[] {
  const at = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
  const cards: DecisionView[] = [
    {
      id: 'mc_mock_1', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(3),
      mcpChange: { op: 'create', scope: 'user', scopeName: '我的', name: 'tickets', displayName: '工单系统', endpoint: 'https://tickets.example.test/mcp', authKind: 'token', outcome: 'member_binding', previewHash: 'h1',
        tools: [{ name: 'ticket.list', access: 'open', readOnly: true }, { name: 'ticket.close', access: 'open', readOnly: false }] },
    },
    {
      id: 'mc_mock_2', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(6),
      mcpChange: { op: 'delete', scope: 'user', scopeName: '我的', serviceId: 'svc_authorized', name: 'docs', displayName: '文档中心', endpoint: 'https://docs.example.test/mcp', authKind: 'token', deletes: { bindings: 3, grants: 2 }, previewHash: 'h2' },
    },
    {
      id: 'sk_mock_1', kind: 'skill_change', status: 'pending', question: '', asker: AGENT, createdAt: at(9),
      skillChange: { op: 'update', scope: 'user', scopeName: '我的', skillId: 'sk_review', name: 'review-habit', title: '评审习惯', summary: '评审时先看风险再看风格', body: BODY_AFTER, bodyBefore: BODY_BEFORE, toolRefs: ['docs/report.read'], previewHash: 'h3' },
    },
    {
      id: 'mc_mock_4', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(12),
      mcpChange: { op: 'create', scope: 'user', scopeName: '我的', name: 'intranet', displayName: '内网工单', endpoint: 'http://tickets.corp.test/mcp', previewHash: 'h4', checkAfterConfirm: true, extraHosts: ['auth.corp.test:443'],
        egress: { machine: '办公室台式机', plain: true } } as MCPChangeView,
    },
    {
      id: 'mc_mock_5', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(15),
      mcpChange: { op: 'set_egress', scope: 'user', scopeName: '我的', serviceId: 'svc_eg_online', name: 'intranet', displayName: '内网工单', endpoint: 'https://tickets.corp.test/mcp', previewHash: 'h5',
        egress: { machine: '', before: '办公室台式机' }, deletes: { bindings: 1, grants: 0 } } as MCPChangeView,
    },
    {
      id: 'mc_mock_6', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(18),
      mcpChange: { op: 'set_limits', scope: '', scopeName: '', name: '', displayName: '', previewHash: 'h6',
        limits: { version: 2, before: { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 60, userCallsPerDay: 0 }, after: { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 120, userCallsPerDay: 5000 }, recommended: { maxUserServices: 50, bindingCallsPerMin: 70, userCallsPerMin: 150, userCallsPerDay: 18000 } } } as MCPChangeView,
    },
    {
      id: 'mc_mock_7', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(21),
      mcpChange: { op: 'publish', scope: 'org', scopeName: '组织', serviceId: 'svc_report', name: 'reports', displayName: '报表服务', endpoint: 'https://reports.example.test/mcp', authKind: 'token', previewHash: 'h7', audienceMembers: MEMBERS12.slice(0, 3) } as MCPChangeView,
    },
    {
      id: 'mc_mock_8', kind: 'mcp_change', status: 'pending', question: '', asker: AGENT, createdAt: at(24),
      mcpChange: { op: 'publish', scope: 'org', scopeName: '组织', serviceId: 'svc_report', name: 'reports', displayName: '报表服务', endpoint: 'https://reports.example.test/mcp', authKind: 'token', previewHash: 'h8', audience: ['平台组'], audienceMembers: MEMBERS12,
        shadowMembers: [['后端组', 3], ['前端组', 2], ['数据组', 4], ['测试组', 1], ['运维组', 2]].map(([team, count]) => ({ team: team as string, count: count as number })) } as MCPChangeView,
    },
    {
      id: 'sk_mock_2', kind: 'skill_change', status: 'pending', question: '', asker: AGENT, createdAt: at(27),
      skillChange: { op: 'skill_publish', scope: 'org', scopeName: '组织', skillId: 'sk_weekly', name: 'weekly', title: '周报规范', summary: '写周报先列结论再列数据', publish: 'optional', audienceMembers: MEMBERS12, previewHash: 'h9' },
    },
  ]
  return cards.map((c): DecisionView => {
    const result = cardResult[c.id]
    if (!cardStatus[c.id]) return c
    const r: MCPChangeResult = { status: result ?? 'rejected' }
    return { ...c, status: 'answered', answeredBy: 'user', answeredAt: new Date().toISOString(), ...(c.mcpChange ? { mcpChange: { ...c.mcpChange, result: r } } : { skillChange: { ...c.skillChange!, result: r } }) }
  })
}
// i18n-allow-block-end

// 调用上限：默认全不限；?mcpAdmin=off 看非管理员，?mcpMem=off 看读不到内存，?mcpLimitsStale=1 让第一次保存撞「已被改过」。
const q = () => new URLSearchParams(location.search)
let limits: MCPLimitsView = {
  version: 0, values: { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 0, userCallsPerDay: 0 },
  recommended: { maxUserServices: 50, bindingCallsPerMin: 70, userCallsPerMin: 150, userCallsPerDay: 18000 },
  basis: { milliCores: 2500, cpuFrom: 'quota', memoryMiB: 4096, estimated: true },
  ranges: { maxUserServices: { min: 1, max: 1000 }, bindingCallsPerMin: { min: 1, max: 100_000 }, userCallsPerMin: { min: 1, max: 100_000 }, userCallsPerDay: { min: 1, max: 10_000_000 } },
}
let staleOnce = true
let services = seedAll()
let skills = seedSkills()
const seen = new Set<string>()
let seq = 0
function pick<T extends { id: string }>(list: T[], id: string): T {
  const hit = list.find((x) => x.id === id)
  if (!hit) throw new McpApiError('mcp_service_not_found', 404)
  return hit
}
const find = (id: string) => pick(services, id)
const findSkill = (id: string) => pick(skills, id)

export const mockMcp = {
  cards: (): DecisionView[] => cardList(),
  answerCard: async (id: string, action: string): Promise<DecisionView> => {
    cardStatus[id] = 'answered'
    cardResult[id] = action === 'confirm' ? 'applied' : 'rejected'
    return cardList().find((c) => c.id === id)!
  },
  effective: async (): Promise<MCPEffectiveView> => {
    const max = limits.values.maxUserServices
    return {
      rev: String(seq), services: structuredClone(services), skills: structuredClone(skills),
      ...(max > 0 ? { limits: { services: { used: services.filter((x) => x.source === 'user').length, max } } } : {}),
      ...(q().get('mcpAdmin') === 'off' ? {} : { limitsManageable: true as const }),
    }
  },
  egressMachines: async (): Promise<MCPEgressMachine[]> => structuredClone(MACHINES),
  // 运维接入的凭据计数：?mockOpsCreds= none（一份也没有；?mcpVault=empty 同效）/ untagged（只有没写平台的）/ fail（读取失败）/ unconnected（云鸢没连上保管应用）/ unsupported（不支持）；缺省有 2 份已标平台的、1 份没写平台的。
  opsCredentialCounts: async (_catalogId: string, credentialId?: string): Promise<OpsCredentialCountsReply> => {
    const mode = q().get('mockOpsCreds') ?? (q().get('mcpVault') === 'empty' ? 'none' : null)
    if (mode === 'fail') throw new McpApiError('mcp_vault_unreachable', 503)
    if (mode === 'unconnected') throw new McpApiError('ops_vault_not_connected', 409)
    if (mode === 'unsupported') throw new McpApiError('ops_credentials_unsupported', 404)
    const counts = mode === 'none' ? { matched: 0, untagged: 0 } : mode === 'untagged' ? { matched: 0, untagged: 1 } : { matched: 2, untagged: 1 }
    if (!credentialId) return { counts }
    return { counts, item: credentialId === 'gone' || counts.matched + counts.untagged === 0 ? null : { id: credentialId, name: '生产环境令牌', fit: counts.matched ? 'matched' : 'untagged' } } // i18n-allow: 示例数据
  },
  getLimits: async (): Promise<MCPLimitsView> => {
    const v = structuredClone(limits)
    if (q().get('mcpMem') === 'off') delete v.basis.memoryMiB
    if (q().get('mcpCores') === 'half') v.basis.milliCores = 500
    return v
  },
  putLimits: async (version: number, values: MCPLimitValues): Promise<MCPLimitsView> => {
    if (q().get('mcpLimitsStale') === '1' && staleOnce) {
      staleOnce = false
      limits = { ...limits, version: limits.version + 1, values: { ...limits.values, userCallsPerMin: 90 }, updatedBy: 'acc_other_admin', updatedAt: Date.now() }
      throw new McpApiError('mcp_limits_stale', 409)
    }
    if (version !== limits.version) throw new McpApiError('mcp_limits_stale', 409)
    for (const k of Object.keys(values) as (keyof MCPLimitValues)[]) {
      const r = limits.ranges[k]
      if (values[k] !== 0 && (!Number.isInteger(values[k]) || values[k] < r.min || values[k] > r.max)) throw new McpApiError('mcp_input_invalid', 400, k)
    }
    if (JSON.stringify(values) !== JSON.stringify(limits.values)) {
      // 自己保存：修改人是当前账号，界面显示「你」。
      const me = (await import('../stores/auth')).useAuthStore().user?.id ?? 'acc_me'
      limits = { ...limits, version: limits.version + 1, values: { ...values }, updatedBy: me, updatedAt: Date.now() }
    }
    return mockMcp.getLimits()
  },
  managed: async () => structuredClone(services.filter((s) => s.manageable)),
  check: async (input: MCPServiceInput): Promise<MCPServiceCheckResponse> => {
    if (/deny/.test(input.endpoint)) throw new McpApiError('mcp_endpoint_denied', 422, 'endpoint')
    if (/down/.test(input.endpoint)) throw new McpApiError('mcp_endpoint_unreachable', 422, 'endpoint')
    if (/plain/.test(input.endpoint)) throw new McpApiError('mcp_endpoint_not_mcp', 422, 'endpoint')
    if (/internal/.test(input.endpoint) && input.scope !== 'org') throw new McpApiError('mcp_endpoint_private_scope', 422, 'scope', undefined, '', 0, { allowedScopes: ['org'] })
    const pem = input.auth.trustCerts?.trim() ?? ''
    if (/PRIVATE KEY/.test(pem)) throw new McpApiError('mcp_trust_cert_private_key', 400, 'auth.trustCerts')
    if (pem && !/^-----BEGIN CERTIFICATE-----[\s\S]*-----END CERTIFICATE-----$/.test(pem)) throw new McpApiError('mcp_input_invalid', 400, 'auth.trustCerts')
    const bad = /cert-(self|issuer|name|expired|bare)/.exec(input.endpoint)?.[1]
    if (bad && !(pem && (bad === 'self' || bad === 'issuer'))) {
      const problem = ({ self: 'self_signed', issuer: 'issuer_unknown', name: 'name_mismatch', expired: 'expired', bare: 'self_signed' } as Record<string, MCPCertProblem['problem']>)[bad]
      const cert = { problem, subject: 'CN=fixture-mcp', fingerprint: Array.from({ length: 32 }, (_, i) => ((i * 37 + 11) % 256).toString(16).padStart(2, '0').toUpperCase()).join(':'), notAfter: Date.now() + (bad === 'expired' ? -9 : 200) * 86_400_000, names: bad === 'name' ? ['intranet.corp.test', '10.0.0.8'] : [] }
      throw new McpApiError('mcp_endpoint_cert_untrusted', 422, 'endpoint', undefined, '', 0, bad === 'bare' ? {} : { cert })
    }
    if (/authx/.test(input.endpoint) && (input.auth.kind === 'none' || input.auth.kind === 'oauth')) throw new McpApiError('mcp_auth_kind_unsupported', 422, 'auth.kind', undefined, '', 0, { chosenAuthKind: input.auth.kind, suggestedAuthKind: 'token' })
    if (/pub/.test(input.endpoint) && input.auth.kind === 'auto') throw new McpApiError('mcp_auth_kind_required', 422, 'auth.kind')
    if (services.some((s) => s.name === input.name)) throw new McpApiError('mcp_name_taken', 409, 'name')
    if (input.egressMachineId === 'm_lab' || input.egressMachineId === 'm_old') throw new McpApiError('mcp_machine_unavailable', 409, 'egressMachineId')
    if (input.egressMachineId === 'm_shared' && /^http:/i.test(input.endpoint)) throw new McpApiError('mcp_machine_shared_plaintext', 422, 'endpoint')
    const authKind = input.auth.kind === 'auto' ? 'token' : input.auth.kind
    const pending = (input.egressMachineId && /extra/.test(input.endpoint)) || (/secret/.test(input.endpoint) && authKind === 'oauth')
    return { check: { authKind, ...(pending ? {} : { outcome: authKind === 'none' ? 'ready' as const : 'member_binding' as const }), ...(/secret/.test(input.endpoint) && authKind === 'oauth' ? { setup: 'client_secret_required' as const } : {}), ...(input.egressMachineId && /extra/.test(input.endpoint) ? { extraHosts: ['auth.corp.test:443'] } : {}), tools: [{ name: 'report.read', access: 'grant', readOnly: false }, { name: 'report.write', access: 'grant', readOnly: false }] } }
  },
  add: async (input: MCPServiceInput): Promise<MCPServiceView> => {
    await mockMcp.check(input)
    const kind = input.auth.kind === 'auto' ? 'token' : input.auth.kind
    const tools = (input.tools ?? []).map((x) => ({ ...tool(x.name, x.readOnly), access: x.access, exposedName: `${input.name}__${x.name}` }))
    const m = MACHINES.find((x) => x.id === input.egressMachineId)
    if (services.filter((x) => x.source === 'user').length >= (limits.values.maxUserServices || Infinity)) throw new McpApiError('mcp_service_limit', 409, '', undefined, '', limits.values.maxUserServices)
    const view = service(`svc_new_${++seq}`, input.name, input.displayName, kind === 'none' ? 'available' : 'unbound', { authKind: kind, endpoint: input.endpoint, ...(input.auth.trustCerts ? { trustCerts: input.auth.trustCerts } : {}), tools: tools as MCPServiceToolView[], ...(m ? { egress: { machineId: m.id, machineName: m.name, state: m.state, hosts: [] } } : {}) })
    services = [...services, view]
    return structuredClone(view)
  },
  patch: async (id: string, p: MCPServicePatch): Promise<MCPServiceView> => {
    const s = find(id)
    if (p.displayName !== undefined) s.displayName = p.displayName
    if (p.state) { s.state = p.state; s.access = p.state === 'disabled' ? 'disabled' : s.authKind === 'none' ? 'available' : 'unbound' }
    if (p.oauthClientSecret) delete s.setup
    if (p.trustCerts !== undefined) {
      if (/PRIVATE KEY/.test(p.trustCerts)) throw new McpApiError('mcp_trust_cert_private_key', 400, 'auth.trustCerts')
      if (p.trustCerts && !/^-----BEGIN CERTIFICATE-----[\s\S]*-----END CERTIFICATE-----$/.test(p.trustCerts.trim())) throw new McpApiError('mcp_input_invalid', 400, 'auth.trustCerts')
      if (p.trustCerts) s.trustCerts = p.trustCerts
      else delete s.trustCerts
    }
    if (p.egressHosts) delete s.setup
    if (p.egressMachineId !== undefined) {
      const m = MACHINES.find((x) => x.id === p.egressMachineId)
      if (m) s.egress = { machineId: m.id, machineName: m.name, state: m.state, hosts: [] }
      else delete s.egress
      if (s.authKind !== 'none') s.access = 'unbound'
      delete s.setup
    }
    if (p.tools) s.tools = s.tools.map((x) => ({ ...x, ...(p.tools!.find((y) => y.name === x.name) ?? {}) }))
    return structuredClone(s)
  },
  refresh: async (id: string): Promise<MCPServiceView> => { const s = find(id); s.catalogAt = Date.now(); delete s.setup; return structuredClone(s) },
  remove: async (id: string) => { find(id); services = services.filter((s) => s.id !== id) },
  binding: async (id: string): Promise<MCPBindingView> => {
    const s = find(id)
    // 示例里的网页登录：第一次读到还没完成，第二次读到已授权。
    if (s.access === 'pending' && seen.has(id)) s.access = 'authorized'
    seen.add(id)
    return { access: s.access, revokedBy: s.revokedBy, revokedAt: s.revokedAt }
  },
  bindToken: async (id: string, token: string): Promise<MCPBindingView> => {
    const s = find(id)
    if (/bad/.test(token)) throw new McpApiError('mcp_binding_invalid', 400)
    s.access = 'authorized'
    delete s.setup
    return { access: 'authorized' }
  },
  bindStart: async (id: string) => { find(id).access = 'pending'; seen.delete(id); return { kind: 'oauth' as const, authorizeUrl: `${location.origin}/sample-authorize.html?${new URLSearchParams({ state: id, site: find(id).displayName, name: find(id).displayName })}` } },
  oauthComplete: async (input: MCPOAuthInput) => {
    if (input.state.startsWith('flow_')) {
      const r = await (await import('./connectMock')).mockConnect.complete(input)
      if (!r) throw new McpApiError('mcp_oauth_flow_expired', 410)
      return r
    }
    if (input.state === 'expired') throw new McpApiError('mcp_oauth_flow_expired', 410)
    if (input.state === 'mismatch') throw new McpApiError('mcp_oauth_flow_mismatch', 403)
    if (input.error) return { serviceId: 'svc_pending', outcome: input.error === 'access_denied' ? 'canceled' : 'failed' }
    const s = find(services.some((x) => x.id === input.state) ? input.state : 'svc_pending')
    if (input.code === 'sample-short') return { serviceId: s.id, outcome: 'scope_short' }
    s.access = 'authorized'
    return { serviceId: s.id, outcome: 'done' }
  },
  unbind: async (id: string) => { const s = find(id); s.access = 'unbound' },
  skill: async (id: string): Promise<SkillDetail> => ({ ...structuredClone(findSkill(id)), body: BODY }),
  addSkill: async (input: SkillInput): Promise<SkillDetail> => {
    if (skills.some((s) => s.name === input.name)) throw new McpApiError('skill_name_taken', 409, 'name')
    const v: SkillView = { id: `sk_new_${++seq}`, name: input.name, title: input.title, summary: input.summary, source: 'user', sourceName: '我的', state: 'enabled', effect: 'active', manageable: true, version: 1, toolRefs: input.toolRefs.map((ref) => ({ ref, mine: 'usable' as const })) } // i18n-allow: 示例数据
    skills = [...skills, v]
    return { ...structuredClone(v), body: input.body }
  },
  patchSkill: async (id: string, p: SkillPatch): Promise<SkillDetail> => {
    const s = findSkill(id)
    if (p.title !== undefined) s.title = p.title
    if (p.summary !== undefined) s.summary = p.summary
    if (p.toolRefs) s.toolRefs = p.toolRefs.map((ref) => ({ ref, mine: 'usable' as const }))
    if (p.state) { s.state = p.state; s.effect = p.state === 'disabled' ? 'disabled' : 'active' }
    s.version++
    return { ...structuredClone(s), body: p.body ?? BODY }
  },
  removeSkill: async (id: string) => { findSkill(id); skills = skills.filter((s) => s.id !== id) },
}

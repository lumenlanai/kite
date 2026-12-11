// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import type { MCPChangeView, MCPLimitsView, MCPServiceAccess, MCPServiceView } from '../../api/mcpServices'
import type { DecisionView } from '../../wire/events'

// 判据 C3（网页部分）：每种服务状态落进哪一组、有没有按钮、副行说什么，绑定与登记走真实弹框，结果只走浮层、列表结构不变。
// 判据 C2 / C3（v5 网页部分，K-U5）：出站电脑副行与字段、保险箱凭据、服务数上限气泡、调用上限弹框与 set_limits 卡。
// MCS-UX（区块改版）：三类分组与分页、搜索筛选、深链、管理员行、修改设置按原因聚焦、名称建议、三张待决卡。
const h = vi.hoisted(() => ({
  rows: [] as MCPServiceView[], effectiveError: '', bindingSeen: 0, bindStartUrl: 'https://auth.example.test/authorize?demo=1',
  caps: { mcpMachineEgress: false, mcpCredentialVault: false, mcpPrivateScopes: [] as string[], load: async () => undefined } as Record<string, unknown>,
  checkErr: null as Error | null,
  creds: [] as { ref: string; title: string; updatedAt: number }[], admin: false, svcLimit: null as { used: number; max: number } | null, stale: false, limits: {} as MCPLimitsView, user: null as { id: string } | null,
}))
vi.mock('../../stores/webCaps', async () => {
  const { reactive } = await import('vue')
  return { useWebCapsStore: () => reactive(h.caps) }
})
vi.mock('../../stores/auth', () => ({ useAuthStore: () => ({ user: h.user }) }))
vi.mock('../../api/mcpServicesApi', async (orig) => {
  const real = await orig<typeof import('../../api/mcpServicesApi')>()
  const find = (id: string) => h.rows.find((r) => r.id === id)!
  return {
    ...real,
    mcpApi: {
      effective: vi.fn(async () => {
        if (h.effectiveError) throw new real.McpApiError(h.effectiveError, 404)
        return { rev: '1', services: structuredClone(h.rows), skills: [], ...(h.admin ? { limitsManageable: true } : {}), ...(h.svcLimit ? { limits: { services: h.svcLimit } } : {}) }
      }),
      egressMachines: vi.fn(async () => [{ id: 'm1', name: 'Office PC', state: 'online' }, { id: 'm2', name: 'Lab PC', state: 'offline' }]),
      credentials: vi.fn(async () => h.creds),
      bindCredential: vi.fn(async (id: string, ref: string) => {
        if (ref === 'gone') throw new real.McpApiError('mcp_credential_not_found', 400)
        find(id).access = 'authorized'
        return { access: 'authorized' }
      }),
      patch: vi.fn(async () => ({})),
      getLimits: vi.fn(async () => structuredClone(h.limits)),
      putLimits: vi.fn(async (_v: number, values: MCPLimitsView['values']) => {
        if (!h.stale) { h.limits = { ...h.limits, version: h.limits.version + 1, values }; return h.limits }
        h.stale = false
        h.limits = { ...h.limits, version: 5, values: { ...h.limits.values, userCallsPerMin: 90 }, updatedBy: 'Alice', updatedAt: Date.parse('2026-12-05T08:00:00Z') }
        throw new real.McpApiError('mcp_limits_stale', 409)
      }),
      bindToken: vi.fn(async (id: string, token: string) => {
        if (token === 'bad') throw new real.McpApiError('mcp_binding_invalid', 400)
        find(id).access = 'authorized'
        return { access: 'authorized' }
      }),
      bindStart: vi.fn(async () => ({ kind: 'oauth', authorizeUrl: h.bindStartUrl })),
      binding: vi.fn(async () => ({ access: ++h.bindingSeen > 1 ? 'authorized' : 'pending' })),
      check: vi.fn(async (input: { endpoint: string; egressMachineId?: string }) => {
        if (h.checkErr) throw h.checkErr
        if (input.endpoint.includes('deny')) throw new real.McpApiError('mcp_endpoint_denied', 422, 'endpoint')
        return { check: { authKind: 'token', outcome: 'member_binding', tools: [{ name: 'report.read', access: 'grant', readOnly: false }], ...(input.egressMachineId ? { extraHosts: ['auth.corp.test:443'] } : {}) } }
      }),
      add: vi.fn(async () => ({})),
      refresh: vi.fn(async () => ({})),
    },
  }
})

import { McpApiError, mcpApi } from '../../api/mcpServicesApi'
import McpServicesPanel from './McpServicesPanel.vue'
import McpChangeCard from './McpChangeCard.vue'

const svc = (id: string, access: MCPServiceAccess, over: Partial<MCPServiceView> = {}): MCPServiceView => ({
  id, name: id, displayName: `Svc ${id}`, source: 'user', sourceName: 'Mine', authKind: 'token', state: 'enabled', access, manageable: true, tools: [], ...over,
})
const mountPanel = async (props: Record<string, unknown> = {}, attach = false) => {
  const w = mount(McpServicesPanel, { props, attachTo: attach ? document.body : undefined, global: { plugins: [createPinia()] } })
  await flushPromises()
  return w
}
const rowOf = (w: VueWrapper, id: string) => w.get(`[data-testid="mcp-row-${id}"]`)
const scrolled: Element[] = [] // jsdom 没有 scrollIntoView：记下是谁被滚到可视区
const PEM = '-----BEGIN CERTIFICATE-----\nBBB\n-----END CERTIFICATE-----'
const toasts = () => useToasts().items.value.map((x) => x.message)

const LIMITS: MCPLimitsView = {
  version: 3, values: { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 60, userCallsPerDay: 0 }, recommended: { maxUserServices: 50, bindingCallsPerMin: 70, userCallsPerMin: 150, userCallsPerDay: 18000 },
  basis: { milliCores: 500, cpuFrom: 'quota', memoryMiB: 1024, estimated: true },
  ranges: { maxUserServices: { min: 1, max: 1000 }, bindingCallsPerMin: { min: 1, max: 100000 }, userCallsPerMin: { min: 1, max: 100000 }, userCallsPerDay: { min: 1, max: 10000000 } },
}
beforeEach(() => {
  locale.value = 'zh'; setActivePinia(createPinia()); h.rows = []; h.effectiveError = ''; h.bindingSeen = 0; h.bindStartUrl = 'https://auth.example.test/authorize?demo=1'
  h.caps.mcpMachineEgress = false; h.caps.mcpCredentialVault = false; h.caps.ops = false; h.creds = []; h.admin = false; h.svcLimit = null; h.stale = false; h.limits = structuredClone(LIMITS); h.user = null
  localStorage.clear(); scrolled.length = 0
  Element.prototype.scrollIntoView = function (this: Element) { scrolled.push(this) }
})
afterEach(() => { vi.clearAllMocks(); vi.useRealTimers(); document.body.innerHTML = ''; for (const t of useToasts().items.value) dismissToast(t.id) })

it('状态收敛：每种服务状态落进哪一组、有没有按钮、副行说什么（逐行；组顺序、收起记忆、中英都齐）', async () => {
  const E = (state: 'online' | 'offline' | 'outdated' | 'removed' | 'deployment_off' | 'shared', over: { pendingHosts?: string[] } = {}) => ({ machineId: 'm1', machineName: state === 'removed' ? '' : 'Office PC', state, hosts: [] as string[], ...over })
  const closed = [{ name: 't', exposedName: 's__t', description: '', readOnly: false, access: 'grant', mine: 'needs_grant' }] as MCPServiceView['tools']
  h.rows = [
    svc('shadow', 'shadowed', { shadowedBy: 'org', manageable: false }), svc('revoked', 'revoked', { revokedBy: 'Alice', revokedAt: Date.now() - 3 * 864e5, manageable: false }),
    svc('offMine', 'available', { state: 'disabled' }), svc('offOrg', 'available', { state: 'disabled', source: 'org', manageable: false }),
    svc('secret', 'unbound', { setup: 'client_secret_required' }), svc('secretNo', 'unbound', { setup: 'client_secret_required', manageable: false }),
    svc('gone', 'authorized', { egress: E('removed') }), svc('depoff', 'authorized', { egress: E('deployment_off') }), svc('shared', 'authorized', { egress: E('shared') }),
    svc('offline', 'authorized', { egress: E('offline') }), svc('outdated', 'authorized', { egress: E('outdated') }),
    svc('hosts', 'unbound', { setup: 'egress_hosts_required', egress: E('online', { pendingHosts: ['auth.corp.test:443'] }) }),
    svc('catalog', 'unbound', { setup: 'catalog_needs_binding' }), svc('unbound', 'unbound'), svc('pending', 'pending'), svc('expired', 'expired'),
    svc('refresh', 'authorized', { setup: 'catalog_needs_binding' }), svc('wait', 'authorized', { setup: 'catalog_needs_binding', manageable: false }),
    svc('noTools', 'authorized', { tools: closed }), svc('via', 'authorized', { egress: E('online') }), svc('plain', 'available', { authKind: 'none' }),
    svc('offlineUnbound', 'unbound', { egress: E('offline') }), svc('goneHosts', 'unbound', { setup: 'egress_hosts_required', egress: E('removed', { pendingHosts: ['auth.corp.test:443'] }) }),
  ]
  const w = await mountPanel()
  expect(w.findAll('li.msp-group').map((g) => g.text().replace('›', ''))).toEqual(['需要你处理14', '可以使用2', '用不了7'])
  expect(w.findAll('li.msp-row[data-cls="off"]')).toHaveLength(0) // 「用不了」默认收起
  expect(w.get('[data-testid="mcp-group-toggle"]').attributes('aria-expanded')).toBe('false')
  await w.get('[data-testid="mcp-group-toggle"]').trigger('click')
  expect(localStorage.getItem('kite.mcp.offOpen')).toBe('1') // 点开记住
  const read = (id: string) => { const r = rowOf(w, id); return [r.attributes('data-cls'), r.find('[data-testid="mcp-primary"]').exists() ? r.get('[data-testid="mcp-primary"]').text() : '', r.find('[data-testid="mcp-sub"]').exists() ? r.get('[data-testid="mcp-sub"]').text() : ''] }
  const online = '经「Office PC」访问，这台电脑离线，打开它就能用'
  const want: Record<string, string[]> = {
    shadow: ['off', '', '与组织的同名服务重名，以组织的为准'], revoked: ['off', '', '你的访问已被撤销（3 天前），需要时请联系管理员'], offMine: ['off', '', '你已停用这个服务'], offOrg: ['off', '', '管理员已停用'],
    secret: ['act', '修改设置', '还需要填写客户端密钥才能登录'], secretNo: ['off', '', '还差管理员补全设置，暂时用不了'],
    gone: ['act', '修改设置', '原来经过的电脑已不可用，请改选'], depoff: ['act', '修改设置', '现在不能经电脑访问，请改回经云鸢访问'], shared: ['act', '修改设置', '「Office PC」正分享给别人，不加密的地址不能经它访问'],
    offline: ['act', '', online], outdated: ['act', '', '经「Office PC」访问，这台电脑上的云鸢需要更新'], hosts: ['act', '修改设置', '登录还要经「Office PC」访问另外的地址，确认后才能用'],
    catalog: ['act', '绑定账号', '绑定账号后才能读到它的工具'], unbound: ['act', '绑定账号', '还没绑定你的账号'], pending: ['act', '绑定账号', '上次绑定没有完成'], expired: ['act', '绑定账号', '授权已过期，重新绑定后才能用'],
    refresh: ['act', '', '还没读到它的工具，可以在「⋯」里刷新工具列表'], wait: ['off', '', '还没读到它的工具，暂时用不了'], noTools: ['off', '', '它的工具都还没对你开放，需要时请联系管理员'],
    via: ['ok', '', '经「Office PC」访问'], plain: ['ok', '', ''],
    offlineUnbound: ['act', '', online], goneHosts: ['act', '修改设置', '原来经过的电脑已不可用，请改选'], // 电脑的问题排在绑定、确认地址之前
  }
  for (const [id, row] of Object.entries(want)) expect([id, ...read(id)]).toEqual([id, ...row])
  expect(rowOf(w, 'revoked').get('[data-testid="mcp-sub"]').attributes('title')).toBeTruthy() // 撤销时间悬停给完整时间
  expect(rowOf(w, 'revoked').text()).not.toContain('Alice')
  // 需要你处理组里：有按钮能当场处理的在前，只能去别处处理的（电脑离线、要更新、刷新工具列表）在后。
  const acts = w.findAll('li.msp-row[data-cls="act"]').map((r) => r.attributes('data-testid')!.slice(8))
  expect(acts.map((id) => !!want[id][1])).toEqual([...acts.map((id) => !!want[id][1])].sort((a, b) => Number(b) - Number(a)))
  expect(acts.slice(-4).sort()).toEqual(['offline', 'offlineUnbound', 'outdated', 'refresh'])
  w.unmount()
  expect(localStorage.getItem('kite.mcp.offOpen')).toBe('1')
  const again = await mountPanel() // 记住的展开状态：重开仍是展开的
  expect(again.findAll('li.msp-row[data-cls="off"]')).toHaveLength(7)

  locale.value = 'en'
  await nextTick()
  expect([read2(again, 'revoked'), read2(again, 'gone'), read2(again, 'hosts'), read2(again, 'refresh')]).toEqual([
    'Your access was revoked (3 d ago). Ask an admin if you need it back.', 'The computer it used is no longer available. Choose another.',
    'Sign-in needs Office PC to reach more addresses. Review them to continue.', 'Its tools haven’t loaded yet. Refresh them from the ⋯ menu.',
  ])
  expect(rowOf(again, 'unbound').get('[data-testid="mcp-primary"]').text()).toBe('Connect account')
  expect(rowOf(again, 'gone').get('[data-testid="mcp-primary"]').text()).toBe('Edit settings')
  expect(again.findAll('li.msp-group').map((g) => g.text().replace('›', ''))).toEqual(['Needs you14', 'Ready2', 'Unavailable7'])
  expect(again.text()).not.toMatch(/[一-鿿]/)

  // 运维：开了运维才标每个工具的风险档，目录里没标级别的非只读工具写「没标级别」，从目录登记的服务多一行「在运维里看」。
  expect(again.find('[data-testid="mcp-tool-risk"]').exists()).toBe(false)
  h.caps.ops = true
  h.rows = [svc('cat', 'authorized', { catalogId: 'aliyun', tools: [
    { name: 'a', exposedName: 'cat__a', description: '', readOnly: true, access: 'open', mine: 'usable', risk: 'read' },
    { name: 'b', exposedName: 'cat__b', description: '', readOnly: false, access: 'open', mine: 'usable', risk: 'cost' },
    { name: 'c', exposedName: 'cat__c', description: '', readOnly: false, access: 'open', mine: 'usable' },
  ] }), svc('own', 'authorized')]
  const opsPanel = await mountPanel()
  await rowOf(opsPanel, 'cat').get('[data-testid="mcp-row-main"]').trigger('click')
  await rowOf(opsPanel, 'own').get('[data-testid="mcp-row-main"]').trigger('click')
  expect(opsPanel.findAll('[data-testid="mcp-tool-risk"]').map((x) => x.text())).toEqual(['Costs money', 'Unrated'])
  expect([rowOf(opsPanel, 'cat').find('[data-testid="mcp-open-ops"]').exists(), rowOf(opsPanel, 'own').find('[data-testid="mcp-open-ops"]').exists()]).toEqual([true, false])
  expect(opsPanel.text()).not.toMatch(/[一-鿿]/)
})
const read2 = (w: VueWrapper, id: string) => rowOf(w, id).get('[data-testid="mcp-sub"]').text()

it('绑定账号：令牌被拒时说明贴在输入框下的预留位并保留输入；成功后只弹浮层，列表结构不变', async () => {
  h.rows = [svc('b', 'unbound'), svc('d', 'authorized')]
  const w = await mountPanel()
  const shape = () => w.findAll('li.msp-row').map((r) => r.attributes('data-testid')).sort() // 绑好后这一行从「需要你处理」移到「可以使用」：行不增不减，只是归组变
  const before = shape()

  await rowOf(w, 'b').get('[data-testid="mcp-primary"]').trigger('click')
  const token = w.get('[data-testid="mcp-bind-token"]')
  await token.setValue('bad')
  await w.get('[data-testid="mcp-bind-dialog"]').trigger('submit')
  await flushPromises()
  expect(w.get('[data-testid="mcp-bind-error"]').text()).toBe('服务没有接受这个令牌，请检查后重试。')
  expect((w.get('[data-testid="mcp-bind-token"]').element as HTMLInputElement).value).toBe('bad')
  expect(w.get('[data-testid="mcp-bind-error"]').element.tagName).toBe('SPAN') // 说明位始终在，出现前后弹框结构不变

  await w.get('[data-testid="mcp-bind-token"]').setValue('good')
  await w.get('[data-testid="mcp-bind-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.bindToken).toHaveBeenLastCalledWith('b', 'good')
  expect(w.find('[data-testid="mcp-bind-dialog"]').exists()).toBe(false)
  expect(toasts()).toEqual(['已绑定 Svc b'])
  expect(rowOf(w, 'b').attributes('data-access')).toBe('authorized')
  expect(shape()).toEqual(before) // 浮层前后：行不增不减；提示不在面板里
  expect(w.text()).not.toContain('已绑定') // 提示在浮层里，不在面板里

  // 保险箱凭据：功能开着才出现第二个选项；空态替换列表本身；凭据取不到的说明贴在列表下的预留位；选中后绑定走凭据引用、不经令牌框。
  h.rows = [svc('v', 'unbound')]
  const off = await mountPanel()
  await rowOf(off, 'v').get('[data-testid="mcp-primary"]').trigger('click')
  expect(off.find('[data-testid="mcp-bind-mode-vault"]').exists()).toBe(false)
  off.unmount()
  h.caps.mcpCredentialVault = true
  h.creds = []
  const v = await mountPanel()
  await rowOf(v, 'v').get('[data-testid="mcp-primary"]').trigger('click')
  expect(v.get('[data-testid="mcp-bind-mode-paste"]').text()).toBe('粘贴令牌')
  expect(v.get('[data-testid="mcp-bind-lead"]').text()).toBe('在这个服务里生成一个访问令牌，粘贴到下面。智能体会以你的身份使用它。')
  await v.get('[data-testid="mcp-bind-mode-vault"]').trigger('click')
  await flushPromises()
  expect(v.get('[data-testid="mcp-bind-lead"]').text()).toBe('从保险箱里选一个已经存好的访问令牌。智能体会以你的身份使用它。') // 引导句随分段切换
  expect(v.get('[data-testid="mcp-bind-dialog"]').classes()).toContain('mbd-tall') // 有保险箱分段时弹框固定高一档，切换前后不变
  expect(v.get('[data-testid="mcp-bind-vault-empty"]').text()).toBe('保险箱里还没有可用的凭据。')
  expect(v.find('[data-testid="mcp-bind-creds"]').exists()).toBe(false)
  v.unmount()
  h.creds = [{ ref: 'gone', title: '旧令牌', updatedAt: Date.parse('2026-12-01T00:00:00Z') }, { ref: 'cred_b', title: '工单令牌', updatedAt: Date.parse('2026-12-02T00:00:00Z') }]
  const v2 = await mountPanel()
  await rowOf(v2, 'v').get('[data-testid="mcp-primary"]').trigger('click')
  await v2.get('[data-testid="mcp-bind-mode-vault"]').trigger('click')
  await flushPromises()
  expect(v2.get('[data-testid="mcp-bind-creds"]').text()).toContain('旧令牌')
  expect(v2.get('[data-testid="mcp-bind-creds"]').text()).toMatch(/更新于 \d+ 天前/) // 凭据更新时间用相对时间
  await v2.findAll('[data-testid="mcp-bind-creds"] input')[0].setValue(true)
  await v2.get('[data-testid="mcp-bind-dialog"]').trigger('submit')
  await flushPromises()
  expect(v2.get('[data-testid="mcp-bind-cred-error"]').text()).toBe('这条凭据现在取不到，请在凭据保险箱里确认后重试。')
  await v2.findAll('[data-testid="mcp-bind-creds"] input')[1].setValue(true)
  await v2.get('[data-testid="mcp-bind-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.bindCredential).toHaveBeenLastCalledWith('v', 'cred_b')
  expect(mcpApi.bindToken).toHaveBeenCalledTimes(2) // 只有上面粘贴令牌的两次，从保险箱选的不经令牌框
})

it('网页登录授权：状态行固定占位（空 → 等待 → 已授权）；授权页地址只收 http(s)', async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] }) // 只假冒轮询用的定时器，flushPromises 仍走真实调度
  const open = vi.spyOn(window, 'open').mockReturnValue(null)
  h.rows = [svc('c', 'pending', { authKind: 'oauth' })]
  const w = await mountPanel()
  await rowOf(w, 'c').get('[data-testid="mcp-primary"]').trigger('click')
  const status = () => w.get('[data-testid="mcp-bind-status"]')
  expect(status().text()).toBe('')

  await w.get('[data-testid="mcp-bind-dialog"]').trigger('submit')
  await flushPromises()
  expect(open).toHaveBeenCalledWith('https://auth.example.test/authorize?demo=1', '_blank', 'noopener')
  expect(status().text()).toBe('等待你完成登录…')
  await vi.advanceTimersByTimeAsync(4100)
  await nextTick()
  expect(status().text()).toBe('已授权')

  h.bindStartUrl = 'javascript:alert(1)'
  await w.get('[data-testid="mcp-bind-dialog"]').trigger('submit')
  await flushPromises()
  expect(open).toHaveBeenCalledTimes(1)
  expect(toasts()).toContain('登录页地址不可用，请稍后再试。')
})

it('登记服务：先检查再过目工具后保存；地址不被允许时说明贴在地址下并保留输入', async () => {
  const w = await mountPanel()
  expect(w.get('[data-testid="mcp-empty"]').text()).toBe('还没有 MCP 服务。登记一个服务后，你的智能体就能在对话里使用它的工具。')
  // 名称按地址主机名建议：跳过保留名与通用前缀（mcp / api / www / 二级域），都不合适就留空；IP 不建议
  const suggest = async (url: string) => {
    const p = await mountPanel()
    await p.get('[data-testid="mcp-add"]').trigger('click')
    await p.get('[data-testid="mcp-field-endpoint"]').setValue(url)
    await p.get('[data-testid="mcp-field-endpoint"]').trigger('blur')
    const name = (p.get('[data-testid="mcp-field-name"]').element as HTMLInputElement).value
    p.unmount()
    return name
  }
  expect([await suggest('https://mcp.notion.com/mcp'), await suggest('https://api.github.com/mcp'), await suggest('https://kite.lumenlan.com/mcp'), await suggest('http://10.0.0.5/mcp')]).toEqual(['notion', 'github', '', ''])
  h.caps.mcpPrivateScopes = ['org']
  await w.get('[data-testid="mcp-add"]').trigger('click')
  expect(w.get('[data-testid="mcp-steps"] li.on').text()).toBe('填写服务')
  expect(w.get('[data-testid="mcp-err-endpoint"]').text()).toBe('检查和调用都从部署本机发出，请填部署本机能访问到的地址；内网地址只能在组织登记') // 部署允许内网地址时，地址说明写明从哪里检查、哪些层可登记
  await w.get('[data-testid="mcp-field-name"]').setValue('crm')
  await w.get('[data-testid="mcp-field-display"]').setValue('客户资料库')
  await w.get('[data-testid="mcp-field-endpoint"]').setValue('https://deny.example.test/mcp')
  await w.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(w.get('[data-testid="mcp-err-endpoint"]').text()).toBe('这个地址不在允许访问的范围内。')
  expect((w.get('[data-testid="mcp-field-endpoint"]').element as HTMLInputElement).value).toBe('https://deny.example.test/mcp')

  // 检查没过的各种情形：说明写在对应字段下面的固定说明位里，输入保留；证书不被信任时展开「高级」并写明服务出示的证书；登录方式不符给一键改成建议的方式
  const note = (id: string) => w.get(`[data-testid="mcp-err-${id}"]`)
  const tryCheck = async (e: Error | null) => { h.checkErr = e; await w.get('[data-testid="mcp-service-dialog"]').trigger('submit'); await flushPromises() }
  await tryCheck(new McpApiError('mcp_endpoint_not_mcp', 422, 'endpoint'))
  expect(note('endpoint').text()).toContain('应答不是 MCP 服务')
  await tryCheck(new McpApiError('mcp_endpoint_unreachable', 422, 'endpoint'))
  expect(note('endpoint').text()).toContain('连不上这个地址')
  const cert = { problem: 'self_signed' as const, subject: 'CN=fixture-mcp', fingerprint: Array.from({ length: 32 }, (_, i) => (i + 10).toString(16).padStart(2, '0').toUpperCase()).join(':'), notAfter: Date.parse('2030-01-02T00:00:00Z') }
  await tryCheck(new McpApiError('mcp_endpoint_cert_untrusted', 422, 'endpoint', undefined, '', 0, { cert }))
  expect(note('endpoint').text()).toContain('证书是服务自己签发的')
  expect([w.get('details.msd-adv').attributes('open') !== undefined, note('trust').text(), note('trust').attributes('title')]).toEqual([true, expect.stringMatching(/^服务出示的证书：CN=fixture-mcp，指纹 0A:0B:0C:0D:0E:0F:10:11:…，/), cert.fingerprint])
  await tryCheck(new McpApiError('mcp_endpoint_cert_untrusted', 422, 'endpoint')) // 没带证书详情：只在地址说明位说一句
  expect([note('endpoint').text(), note('trust').text()]).toEqual(['这个地址的证书不被信任。', expect.stringContaining('以 -----BEGIN CERTIFICATE----- 开头')])
  await tryCheck(new McpApiError('mcp_auth_kind_unsupported', 422, 'auth.kind', undefined, '', 0, { chosenAuthKind: 'oauth', suggestedAuthKind: 'token' }))
  expect(note('auth').text()).toContain('这个服务能连上，但不支持「网页登录授权」。请改成「访问令牌」再检查。')
  await w.get('[data-testid="mcp-auth-switch"]').trigger('click')
  expect(w.get('[data-testid="mcp-field-auth"]').text()).toContain('访问令牌')
  expect(note('auth').text()).toBe('')
  await tryCheck(new McpApiError('mcp_auth_kind_required', 422, 'auth.kind'))
  expect(note('auth').text()).toContain('需要你来定。请选「无需登录」或「访问令牌」。')
  await tryCheck(new McpApiError('mcp_endpoint_private_scope', 422, 'scope', undefined, '', 0, { allowedScopes: ['org'] })) // 只有一个归属可选：写在地址说明位
  expect(note('endpoint').text()).toBe('这是部署内网里的地址，需要由部署管理员在组织登记，再发布给你。')
  await tryCheck(new McpApiError('mcp_input_invalid', 400, 'auth.trustCerts'))
  expect(note('trust').text()).toBe('这里只能粘贴证书，最多 8 张，只用于 https 地址。')
  const pem = '-----BEGIN CERTIFICATE-----\nAAA\n-----END CERTIFICATE-----'
  await w.get('[data-testid="mcp-field-trust"]').setValue(pem)
  await tryCheck(null)
  expect(mcpApi.check).toHaveBeenLastCalledWith(expect.objectContaining({ auth: expect.objectContaining({ trustCerts: pem }) }))
  await w.get('[data-testid="mcp-field-trust"]').setValue('')

  await w.get('[data-testid="mcp-field-endpoint"]').setValue('https://crm.example.test/mcp')
  await w.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(w.get('[data-testid="mcp-tools-review"]').text()).toContain('report.read')
  expect(w.get('[data-testid="mcp-steps"] li.on').text()).toBe('确认工具')
  expect(w.get('[data-testid="mcp-outcome"]').text()).toBe('保存后，每位成员要先在「设置 → MCP 服务」绑定自己的账号，再以本人身份使用。')
  await w.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.add).toHaveBeenCalledWith(expect.objectContaining({ scope: 'user', name: 'crm', endpoint: 'https://crm.example.test/mcp', auth: { kind: 'token' }, confirm: true, tools: [{ name: 'report.read', access: 'open', readOnly: false }] }))
  expect(w.find('[data-testid="mcp-service-dialog"]').exists()).toBe(false)
  expect(toasts()).toEqual(['已登记 客户资料库'])

  // 归属可选时（团队版）：内网地址不能登记在当前归属 → 说明写在归属下面并指出该改成哪一层，地址说明位不动
  const o = await mountPanel({ scopeOptions: [{ scope: 'user', label: '个人' }, { scope: 'org', label: '组织' }] })
  await o.get('[data-testid="mcp-add"]').trigger('click')
  await o.get('[data-testid="mcp-field-name"]').setValue('crm')
  await o.get('[data-testid="mcp-field-display"]').setValue('客户资料库')
  await o.get('[data-testid="mcp-field-endpoint"]').setValue('https://crm.corp.test/mcp')
  h.checkErr = new McpApiError('mcp_endpoint_private_scope', 422, 'scope', undefined, '', 0, { allowedScopes: ['org'] })
  await o.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect([o.get('[data-testid="mcp-err-owner"]').text(), o.get('[data-testid="mcp-err-endpoint"]').text()]).toEqual(['这是部署内网里的地址，只能在组织登记。请把归属改成「组织」，保存后再发布给需要的团队。', expect.stringContaining('内网地址只能在组织登记')])
  h.checkErr = null
  o.unmount()

  // 从哪里访问：部署关着就没有这个字段；开着时默认云鸢，离线电脑可见但不可选；http 地址选电脑多一句（说明位始终在）；检查发现的其他主机列在过目工具上方，保存时带上
  await w.get('[data-testid="mcp-add"]').trigger('click')
  expect(w.find('[data-testid="mcp-field-egress"]').exists()).toBe(false)
  w.unmount()
  h.caps.mcpMachineEgress = true
  const e = await mountPanel()
  await e.get('[data-testid="mcp-add"]').trigger('click')
  await e.get('[data-testid="mcp-field-name"]').setValue('intranet')
  await e.get('[data-testid="mcp-field-display"]').setValue('内网工单')
  await e.get('[data-testid="mcp-field-endpoint"]').setValue('http://tickets.corp.test/mcp')
  expect(e.get('[data-testid="mcp-field-egress"]').text()).toContain('云鸢（默认）')
  expect(e.find('[data-testid="mcp-egress-plain"]').exists()).toBe(false)
  await e.get('[data-testid="mcp-field-egress"]').trigger('click')
  await flushPromises()
  const opt = (id: string) => document.body.querySelector(`[data-testid="mcp-field-egress-opt-${id}"]`) as HTMLElement
  expect([opt('m2').getAttribute('aria-disabled'), opt('m2').textContent]).toEqual(['true', expect.stringContaining('离线')])
  opt('m1').click()
  await flushPromises()
  expect(e.get('[data-testid="mcp-egress-plain"]').text()).toBe('这个地址不加密，你的令牌会经过这台电脑。')
  await e.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.check).toHaveBeenLastCalledWith(expect.objectContaining({ egressMachineId: 'm1' }))
  expect(e.get('[data-testid="mcp-egress-extra"]').text()).toBe('还会访问：auth.corp.test:443。保存即表示允许这台电脑访问它们。')
  await e.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.add).toHaveBeenLastCalledWith(expect.objectContaining({ egressMachineId: 'm1', egressHosts: ['auth.corp.test:443'] }))

  // 编辑：待确认的主机列出来，保存即加入；改选电脑或改回云鸢先确认「绑定会解除」
  h.rows = [svc('r', 'unbound', { setup: 'egress_hosts_required', endpoint: 'https://r.corp.test/mcp', trustCerts: PEM, egress: { machineId: 'm1', machineName: 'Office PC', state: 'online', hosts: [], pendingHosts: ['auth.corp.test:443'] } })]
  const ed = await mountPanel({}, true)
  expect(ed.get('[data-testid="mcp-primary"]').text()).toBe('修改设置')
  await ed.get('[data-testid="mcp-primary"]').trigger('click')
  await flushPromises()
  expect(document.activeElement?.getAttribute('data-testid')).toBe('mcp-egress-extra') // 因为要确认地址进来：焦点落在「还会访问」那一段
  expect(ed.get('[data-testid="mcp-egress-extra"]').text()).toContain('auth.corp.test:443')
  expect(ed.get('[data-testid="mcp-egress-hint"]').text()).toBe('换一台电脑或改回云鸢后，需要重新绑定账号。')
  expect(ed.get('[data-testid="mcp-fixed"]').text()).toContain('登记后不能修改') // 地址与登录方式是只读摘要，不是灰输入框
  await ed.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.patch).toHaveBeenLastCalledWith('r', expect.objectContaining({ egressHosts: ['auth.corp.test:443'] }))
  await ed.get('[data-testid="mcp-primary"]').trigger('click')
  await ed.get('[data-testid="mcp-field-egress"]').trigger('click')
  await flushPromises()
  opt('empty').click()
  await nextTick()
  expect((ed.get('[data-testid="mcp-field-trust"]').element as HTMLTextAreaElement).value).toBe(PEM) // 改回云鸢后证书框出现；不改证书，下面的保存请求里没有 trustCerts
  await ed.get('[data-testid="mcp-service-dialog"]').trigger('submit')
  await flushPromises()
  expect(document.body.querySelector('.cd-message')?.textContent).toBe('改为经云鸢访问？你在这个服务上的绑定会解除，保存后请重新绑定账号。')
  expect(mcpApi.patch).toHaveBeenCalledTimes(1) // 确认前不保存
  ;(document.body.querySelector('.cd-confirm') as HTMLElement).click()
  await flushPromises()
  expect(mcpApi.patch).toHaveBeenLastCalledWith('r', { tools: [], egressMachineId: '' })
  ed.unmount()

  // 按原因进来：补客户端密钥 → 焦点在密钥框、说明位写原因（填了字就消失）；电脑在分享 → 焦点在「从哪里访问」、说明位第二行写同一句原因（改选后消失，说明位仍在）
  h.rows = [svc('s1', 'unbound', { authKind: 'oauth', setup: 'client_secret_required' }), svc('s2', 'authorized', { egress: { machineId: 'm1', machineName: 'Office PC', state: 'shared', hosts: [] } })]
  const f = await mountPanel({}, true)
  await rowOf(f, 's1').get('[data-testid="mcp-primary"]').trigger('click')
  await flushPromises()
  expect([document.activeElement?.getAttribute('data-testid'), f.get('[data-testid="mcp-err-secret"]').text()]).toEqual(['mcp-field-client-secret', '还需要填写客户端密钥才能登录'])
  await f.get('[data-testid="mcp-field-client-secret"]').setValue('x')
  expect(f.get('[data-testid="mcp-err-secret"]').text()).toBe('')
  f.unmount()
  const g = await mountPanel({}, true)
  await rowOf(g, 's2').get('[data-testid="mcp-primary"]').trigger('click')
  await flushPromises()
  expect([document.activeElement?.getAttribute('data-testid'), g.get('[data-testid="mcp-egress-issue"]').text()]).toEqual(['mcp-field-egress', '「Office PC」正分享给别人，不加密的地址不能经它访问'])
  await g.get('[data-testid="mcp-field-egress"]').trigger('click')
  await flushPromises()
  opt('empty').click()
  await flushPromises()
  expect([g.find('[data-testid="mcp-egress-issue"]').exists(), g.find('[data-testid="mcp-err-egress"]').exists()]).toEqual([false, true])
})

it('分页只数前两组、搜索筛选与深链、部署关闭整块不出现；服务数上限；管理员行与调用上限弹框；待决卡', async () => {
  // 分页只数「需要你处理」「可以使用」（每页 20）；「用不了」整组在翻页条之下、不计页，展开收起不改页数与所在页；翻页后列表开头滚回可视区
  const okRows = Array.from({ length: 38 }, (_, i) => svc(`ok${String(i).padStart(2, '0')}`, 'available', { authKind: 'none' }))
  h.rows = [...okRows, ...['x', 'y', 'z'].map((k) => svc(`off${k}`, 'revoked', { manageable: false }))]
  const w = await mountPanel()
  const ids = () => w.findAll('li.msp-row[data-cls="ok"]').length
  expect([ids(), w.findAll('li.msp-row[data-cls="off"]').length]).toEqual([20, 0])
  scrolled.length = 0
  await w.get('[data-testid="cursor-page-next"]').trigger('click')
  expect([ids(), w.get('[data-testid="cursor-page-no"]').text(), (w.get('[data-testid="cursor-page-next"]').element as HTMLButtonElement).disabled]).toEqual([18, '第 2 页', true])
  expect(scrolled.length).toBeGreaterThan(0)
  await w.get('[data-testid="mcp-group-toggle"]').trigger('click')
  expect([ids(), w.get('[data-testid="cursor-page-no"]').text(), w.findAll('li.msp-row[data-cls="off"]').length, w.get('li.msp-group[data-cls="off"]').text().replace('›', '')]).toEqual([18, '第 2 页', 3, '用不了3'])
  expect(w.get('.msp-pagerrow').element.compareDocumentPosition(w.get('li.msp-group[data-cls="off"]').element) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy() // 翻页条在「用不了」之上

  localStorage.clear() // 上面点开「用不了」记住了展开；下面要看默认收起
  // 搜索与筛选：服务总数（含收起的）≥ 8 才出工具条；只有一种来源时没有筛选；搜索时自动展开「用不了」；无结果的话替换列表
  const few = Array.from({ length: 7 }, (_, i) => svc(`f${i}`, 'available', { authKind: 'none' }))
  h.rows = few
  expect((await mountPanel()).find('[data-testid="mcp-toolbar"]').exists()).toBe(false)
  h.rows = [...few.slice(0, 5), svc('rv', 'revoked', { manageable: false }), svc('tm', 'available', { source: 'team', manageable: false }), svc('og', 'available', { source: 'org', manageable: false })]
  const bar = await mountPanel({}, true)
  expect(bar.find('[data-testid="mcp-toolbar"]').exists()).toBe(true)
  expect(bar.findAll('li.msp-row[data-cls="off"]')).toHaveLength(0)
  await bar.get('[data-testid="mcp-search"]').setValue('Svc rv')
  expect(bar.find('[data-testid="mcp-row-rv"]').exists()).toBe(true)
  expect(localStorage.getItem('kite.mcp.offOpen')).toBeNull() // 搜索展开不写进记忆
  await bar.get('[data-testid="mcp-search"]').setValue('zzz')
  expect(bar.get('[data-testid="mcp-nomatch"]').text()).toBe('没有找到相关的服务。')
  await bar.get('[data-testid="mcp-search"]').setValue('')
  await bar.get('[data-testid="mcp-filter"]').trigger('click')
  await flushPromises()
  expect([...document.body.querySelectorAll('[data-testid^="mcp-filter-opt-"]')].map((o) => o.textContent?.trim())).toEqual(['全部来源', '我的', '团队', '组织'])
  ;(document.body.querySelector('[data-testid="mcp-filter-opt-team"]') as HTMLElement).click()
  await flushPromises()
  expect(bar.findAll('li.msp-row').map((r) => r.attributes('data-testid'))).toEqual(['mcp-row-tm'])
  bar.unmount()
  h.rows = [...few, svc('rv', 'revoked', { manageable: false })]
  expect((await mountPanel()).find('[data-testid="mcp-filter"]').exists()).toBe(false)

  // 深链：收起组里的行 → 展开所在组（不写记忆）、详情展开、滚到可视区；第 2 页的行 → 翻到第 2 页；绑定类另开绑定弹框，修改设置类不开编辑弹框
  h.rows = [...okRows, svc('offx', 'revoked', { manageable: false })]
  const dl = await mountPanel({ focusId: 'offx' })
  expect([rowOf(dl, 'offx').find('[data-testid="mcp-detail"]').exists(), scrolled.includes(rowOf(dl, 'offx').element), localStorage.getItem('kite.mcp.offOpen')]).toEqual([true, true, null])
  const dl2 = await mountPanel({ focusId: 'ok30' })
  expect([dl2.get('[data-testid="cursor-page-no"]').text(), rowOf(dl2, 'ok30').find('[data-testid="mcp-detail"]').exists()]).toEqual(['第 2 页', true])
  h.rows = [svc('b', 'unbound')]
  const linked = await mountPanel({ focusId: 'b' })
  expect(linked.find('[data-testid="mcp-bind-dialog"]').exists()).toBe(true)
  expect(linked.emitted('focused')).toHaveLength(1)
  h.rows = [svc('g', 'authorized', { egress: { machineId: 'm1', machineName: '', state: 'removed', hosts: [] } })]
  const fix = await mountPanel({ focusId: 'g' })
  expect([fix.find('[data-testid="mcp-service-dialog"]').exists(), fix.find('[data-testid="mcp-detail"]').exists()]).toEqual([false, true])

  h.effectiveError = 'mcp_feature_off'
  const off = await mountPanel()
  expect(off.find('[data-testid="mcp-services-panel"]').exists()).toBe(false)

  // 服务数上限：到上限时「登记服务」置灰、出贴附气泡、不打开弹框；非管理员的区块头只有一个按钮
  h.effectiveError = ''
  h.rows = [svc('a', 'available', { authKind: 'none' })]
  h.svcLimit = { used: 3, max: 3 }
  const full = await mountPanel()
  const rowsBefore = full.findAll('[data-testid^="mcp-row-"]').length
  expect([full.findAll('.mcs-head button').length, full.find('[data-testid="mcp-admin-row"]').exists()]).toEqual([1, false]) // 非管理员：区块头一个按钮，没有管理员行
  expect(full.get('[data-testid="mcp-add"]').attributes('aria-disabled')).toBe('true')
  await full.get('[data-testid="mcp-add"]').trigger('click')
  expect(document.body.querySelector('[data-testid="mcp-limit-bubble"]')?.textContent).toContain('已达到可登记的上限（3 个）。删除不用的服务后再登记。')
  expect(full.find('[data-testid="mcp-service-dialog"]').exists()).toBe(false)
  expect(full.findAll('[data-testid^="mcp-row-"]')).toHaveLength(rowsBefore) // 气泡前后列表不变

  // 调用上限弹框（部署管理员）：顶行按核数显示、推荐值只填输入框、越界说明贴字段并保留输入、留空 = 0、已被改过则换成最新值、保存成功走浮层；「上次修改」行始终占位
  h.svcLimit = null
  h.admin = true
  const a = await mountPanel()
  expect([a.get('[data-testid="mcp-limits-summary"]').text(), a.findAll('.mcs-head button').length]).toEqual(['已设 1 项', 1]) // 管理员行在区块底部，区块头仍只有「登记服务」
  await a.get('[data-testid="mcp-limits"]').trigger('click')
  await flushPromises()
  const note = (k: string) => a.get(`[data-testid="mcp-limits-note-${k}"]`)
  const input = (k: string) => a.get(`[data-testid="mcp-limits-input-${k}"]`)
  const shape = () => a.findAll('[data-testid^="mcp-limits-row-"]').map((r) => r.element.children.length)
  const shape0 = shape()
  expect(a.get('[data-testid="mcp-limits-basis"]').text()).toBe('推荐值按这台服务器的 0.5 核 CPU、1 GB 内存估算，仅供参考，保存后才会生效。')
  expect(a.get('[data-testid="mcp-limits-chip-userCallsPerMin"]').text()).toBe('推荐 150')
  expect([a.get('[data-testid="mcp-limits-by"]').text(), (input('maxUserServices').element as HTMLInputElement).placeholder, (input('userCallsPerMin').element as HTMLInputElement).value]).toEqual(['', '不限', '60'])
  await a.get('[data-testid="mcp-limits-use-userCallsPerDay"]').trigger('click')
  expect((input('userCallsPerDay').element as HTMLInputElement).value).toBe('18000')
  expect(mcpApi.putLimits).not.toHaveBeenCalled() // 用推荐值只填输入框
  await input('maxUserServices').setValue('5000')
  await a.get('[data-testid="mcp-limits-dialog"]').trigger('submit')
  await flushPromises()
  expect(note('maxUserServices').text()).toBe('请填 0 或 1–1000 之间的整数。')
  expect([(input('maxUserServices').element as HTMLInputElement).value, shape()]).toEqual(['5000', shape0])
  expect(mcpApi.putLimits).not.toHaveBeenCalled()
  await input('maxUserServices').setValue('')
  h.stale = true
  await a.get('[data-testid="mcp-limits-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.putLimits).toHaveBeenLastCalledWith(3, { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 60, userCallsPerDay: 18000 }) // 留空 = 0
  expect([(input('userCallsPerMin').element as HTMLInputElement).value, (input('userCallsPerDay').element as HTMLInputElement).value]).toEqual(['90', '']) // 换成最新值
  expect(a.get('[data-testid="mcp-limits-by"]').text()).toMatch(/^上次修改：.+/)
  expect(a.get('[data-testid="mcp-limits-by"]').text()).not.toContain('Alice') // 修改人是账号标识，不直接显示
  expect(shape()).toEqual(shape0) // 「上次修改」从无到有、浮层出现，弹框各行位置不变
  expect(toasts()).toContain('设置刚被改过，已载入最新值，请确认后再保存。')
  await input('maxUserServices').setValue('30')
  await a.get('[data-testid="mcp-limits-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.putLimits).toHaveBeenLastCalledWith(5, { maxUserServices: 30, bindingCallsPerMin: 0, userCallsPerMin: 90, userCallsPerDay: 0 })
  expect(a.find('[data-testid="mcp-limits-dialog"]').exists()).toBe(false)
  expect(a.get('[data-testid="mcp-limits-summary"]').text()).toBe('已设 2 项') // 保存后管理员行的概况刷新
  expect(toasts()).toContain('已保存调用上限')
  expect(vi.mocked(mcpApi.effective).mock.calls.length).toBeGreaterThan(1) // 保存后刷新生效视图

  h.user = { id: 'u1' }
  h.limits = { ...LIMITS, updatedBy: 'u1', updatedAt: Date.now() - 36e5 }
  const me = await mountPanel()
  await me.get('[data-testid="mcp-limits"]').trigger('click')
  await flushPromises()
  expect(me.get('[data-testid="mcp-limits-by"]').text()).toBe('上次由你修改：1 小时前') // 本人修改的写「你」

  // 待决卡：set_limits 只列四行改前改后（未改的灰显、0 写不限、末尾推荐值），没有服务字段行；登记卡与改选卡带「从哪里访问」
  const mk = (mcpChange: MCPChangeView): DecisionView => ({ id: 'mc_x', kind: 'mcp_change', status: 'pending', question: '', asker: { kind: 'agent', name: 'Claude Code' }, createdAt: new Date().toISOString(), mcpChange })
  const card = (c: MCPChangeView) => mount(McpChangeCard, { props: { decision: mk(c) }, global: { plugins: [createPinia()] } })
  const lim = card({ op: 'set_limits', scope: '', scopeName: '', name: '', displayName: '', previewHash: 'h', limits: { version: 2, before: { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 60, userCallsPerDay: 0 }, after: { maxUserServices: 0, bindingCallsPerMin: 0, userCallsPerMin: 120, userCallsPerDay: 5000 }, recommended: { maxUserServices: 50, bindingCallsPerMin: 70, userCallsPerMin: 150, userCallsPerDay: 18000 } } })
  expect([lim.get('[data-testid="mcc-kind"]').text(), lim.get('[data-testid="mcc-question"]').text()]).toEqual(['调用上限变更', 'Claude Code 想修改调用上限'])
  expect(lim.findAll('[data-testid^="mcd-limit-"]').map((r) => r.text())).toEqual([ // 设置项 · 现在 · 改为 · 推荐
    '每人可登记的服务数不限不变50', '每人每个服务每分钟调用次数不限不变70', '每人每分钟调用次数60120150', '每人每天调用次数不限500018000',
  ])
  expect(lim.get('[data-testid="mcd-limit-maxUserServices"]').classes()).toContain('mcd-same')
  for (const id of ['mcd-owner', 'mcd-endpoint', 'mcd-auth', 'mcd-tools', 'mcd-deletes']) expect(lim.find(`[data-testid="${id}"]`).exists()).toBe(false) // 没有空的「归属」等服务字段行
  const create = card({ op: 'create', scope: 'user', scopeName: '我的', name: 'intranet', displayName: '内网工单', endpoint: 'http://tickets.corp.test/mcp', previewHash: 'h', checkAfterConfirm: true, extraHosts: ['auth.corp.test:443'], egress: { machine: 'Office PC', plain: true } })
  expect(create.get('[data-testid="mcd-egress"]').text()).toBe('Office PC')
  expect([create.get('[data-testid="mcd-auth"]').text(), create.get('[data-testid="mcd-tools"]').text(), create.get('[data-testid="mcd-owner"]').text()]).toEqual(['确认后读取', '工具确认后读取。工具先按可用、非只读保存，之后可在「修改设置」里改', '我的'])
  expect(create.get('[data-testid="mcd-attn"]').text()).toBe('地址不加密，令牌会经过这台电脑还会访问：auth.corp.test:443') // 需要留意的几件事收在卡底一个注意块里
  const move = card({ op: 'set_egress', scope: 'user', scopeName: '我的', name: 'intranet', displayName: '内网工单', previewHash: 'h', egress: { machine: '', before: 'Office PC' }, deletes: { bindings: 1, grants: 0 } })
  expect([move.get('[data-testid="mcd-egress"]').text(), move.get('[data-testid="mcd-attn"]').text(), move.get('[data-testid="mcc-kind"]').text()]).toEqual(['Office PC → 云鸢', '将解除你在这个服务上的绑定', 'MCP 服务变更'])
  expect(move.find('[data-testid="mcd-deletes"]').exists()).toBe(false) // 与「解除绑定」同一件事，不再重复写「将删除 1 位成员的绑定」
})

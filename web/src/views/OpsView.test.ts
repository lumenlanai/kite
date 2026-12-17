// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import { dismissToast, useToasts } from '../composables/useToast'
import { installTestAuth } from '../test/auth.fixture'
import type { OpsCatalogEntry, OpsConnection, OpsHealth, OpsProvide } from '../wire/events'

// 判据 C8（运维页只按目录出区块）：把另一家换进来（换 id、换名字、provides 相同），页面节点结构逐个一致；
// 没声明费用 / 资源的服务不出对应区块。费用读不到时原位说明、四格与区块高度结构不变。
// 判据 C9（网页部分）：行上的开机先弹带报价的确认，同意只确认一次，结果走浮层、表格行数不变。
// 判据 C12（网页部分）：从运维页打开连接弹框，产生费用一档没有「直接执行」，提交体带 policy。
// 判据（运维接入「先选已有凭据」）：从连接卡「去连接」进来，地址里只有目录号和卡号，建议的凭据从卡的内容里取、不进地址；连接成功后页面不再自己改卡的状态（服务端结清）。
const h = vi.hoisted(() => ({
  catalog: [] as OpsCatalogEntry[],
  conns: [] as OpsConnection[],
  push: vi.fn(),
  replace: vi.fn(),
  query: {} as Record<string, string>,
  /** 设置 · 插件里读到的插件；ops_connection 卡片的数据。 */
  plugins: [] as unknown[],
  cardRows: [] as unknown[],
}))
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: h.push, replace: h.replace }),
  useRoute: () => ({ path: '/ops', get query() { return h.query } }),
}))
vi.mock('../api/ops', async (orig) => {
  const real = await orig<typeof import('../api/ops')>()
  return {
    ...real,
    opsApi: {
      catalog: vi.fn(async () => h.catalog),
      overview: vi.fn(async () => h.conns),
      resources: vi.fn(async () => ({ status: 'ok', total: 0, rows: [], fetchedAt: '2026-12-09T00:00:00Z' })),
      calls: vi.fn(async () => ({ calls: [] })),
      callTool: vi.fn(async () => ({
        status: 'needs_confirmation',
        call: {
          callId: 'c1', serviceId: 'svc_a', serviceName: 'Cloud A', tool: 'start_server', toolLabel: 'Start server', risk: 'cost', status: 'awaiting_confirmation', kind: 'call',
          who: { kind: 'me', name: 'me' }, createdAt: '2026-12-09T00:00:00Z',
          preview: { summary: { zh: '开机「web-1」', en: 'Start “web-1”' }, lines: [{ zh: '2 核 4G', en: '2 vCPU 4G' }], quote: { unit: { amountMinor: 18, currency: 'CNY' }, per: 'hour' }, previewHash: 'h1' },
        },
      })),
      confirm: vi.fn(async () => ({ call: { status: 'succeeded' } })),
      reject: vi.fn(async () => ({})),
      connect: vi.fn(async () => h.conns[0] ?? { serviceId: 'svc_new', catalogId: 'a', name: 'Cloud A', account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct' }),
      begin: vi.fn(async () => ({ serviceId: 'svc_a' })),
      activate: vi.fn(async () => conn('a', 'Cloud A')),
      discard: vi.fn(async () => {}),
      test: vi.fn(async () => conn('a', 'Cloud A')),
    },
  }
})

vi.mock('../api/plugins', async (orig) => {
  const real = await orig<typeof import('../api/plugins')>()
  return { ...real, pluginsApi: { ...real.pluginsApi, list: vi.fn(async () => h.plugins), cards: vi.fn(async () => h.cardRows) } }
})

vi.mock('../api/mcpServicesApi', async (orig) => {
  const real = await orig<typeof import('../api/mcpServicesApi')>()
  return { ...real, mcpApi: { ...real.mcpApi, egressMachines: vi.fn(async () => []), opsCredentialCounts: vi.fn(async (_id: string, credentialId?: string) => ({ counts: { matched: 1, untagged: 0 }, ...(credentialId ? { item: { id: credentialId, name: '生产令牌', fit: 'matched' as const } } : {}) })) } }
})

import { mcpApi } from '../api/mcpServicesApi'
import { useDecisionsStore } from '../stores/decisions'
import { useWebCapsStore } from '../stores/webCaps'
import { opsApi } from '../api/ops'
import { config } from '../api/config'
import OpsView from './OpsView.vue'

const entry = (id: string, name: string, provides: OpsProvide[]): OpsCatalogEntry => ({
  id, name: { zh: name, en: name }, blurb: { zh: '', en: '' }, source: 'kite', authKind: 'token', fields: [], provides, tools: [], help: { zh: '', en: '' },
})
const money = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
const conn = (catalogId: string, name: string, over: Partial<OpsConnection> = {}): OpsConnection => ({
  serviceId: `svc_${catalogId}`, catalogId, name, account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct',
  policy: { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }, policyEditable: true,
  billing: { status: 'ok', balance: money(10000), monthToDate: money(2500), forecast: money(8000), lastMonth: money(7000), items: [], fetchedAt: new Date().toISOString() },
  resources: { status: 'ok', total: 1, rows: [{ id: 'i-1', kind: 'server', name: 'web-1', state: 'stopped', actions: ['start', 'release'] }], fetchedAt: '2026-12-09T00:00:00Z' },
  ...over,
})

/** 去掉文字、只留标签 / testid / class 的节点骨架：两家结构一致就等于「区块只由目录决定」。 */
function skeleton(el: Element): string {
  const kids = [...el.children].map(skeleton).join('')
  return `<${el.tagName}${el.getAttribute('data-testid') ? `#${el.getAttribute('data-testid')}` : ''}.${el.className}>${kids}</>`
}
const mountPage = async (pinia = createPinia()) => {
  const w = mount(OpsView, { global: { plugins: [pinia], stubs: { KeytailFrame: true } }, attachTo: document.body })
  await flushPromises()
  return w
}
const pickService = async (w: VueWrapper, id: string) => {
  await w.get(`[data-testid="ops-rail-item"][data-service="svc_${id}"]`).trigger('click')
  await flushPromises()
}
const toasts = () => useToasts().items.value.map((x) => x.message)

beforeEach(() => {
  h.query = {}
  h.plugins = []
  h.cardRows = []
  h.replace.mockClear()
  h.push.mockClear()
  sessionStorage.clear()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  setActivePinia(createPinia())
  for (const x of useToasts().items.value) dismissToast(x.id)
})
afterEach(() => {
  vi.clearAllMocks()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  locale.value = 'zh'
  document.body.innerHTML = ''
})

it('试连按原因显示说明和操作，换凭据时回到待选择状态', async () => {
  // 从添加服务、嵌入框选择和启用走到试连。预期来自分类表，只有指定出站机器离线才提到电脑。
  const cases = [
    [{ health: 'ok' }, '已连上', '账号：acct', ['完成']],
    [{ health: 'auth_failed', healthCode: 'ops_permission_denied' }, '甲云拒绝了这份凭据', '凭据可能已过期，或者权限不够。换一份凭据再试。', ['关闭', '换一份']],
    [{ health: 'needs_you', healthCode: 'credential_unusable' }, '没能从密钥保管应用取出这份凭据', '这份凭据暂时用不了。换一份凭据，或稍后再试。', ['关闭', '换一份']],
    ...['sync', 'escrow', 'approval', 'ai_access', 'connect'].map((healthCode) => [
      { health: 'needs_you', healthCode }, '还差一步：到密钥保管应用里确认', '打开密钥保管应用处理后回来点「再试一次」。', ['关闭', '去密钥保管应用', '再试一次'],
    ] as const),
    [{ health: 'unreachable', healthCode: 'mcp_vault_unreachable' }, '暂时取不到凭据', '密钥保管应用暂时没有响应，稍后再试。', ['关闭', '再试一次']],
    [{ health: 'unreachable', healthCode: 'egress_offline', egress: { machineId: 'm_lab', machineName: '实验室主机', online: false } }, '连不上 甲云', '执行这项服务的电脑「实验室主机」不在线。等它上线，或换一台电脑访问。', ['关闭', '换一台']],
    [{ health: 'unreachable', healthCode: 'mcp_upstream_timeout' }, '连不上 甲云', '甲云暂时没有响应，稍后再试。', ['关闭', '再试一次']],
  ] as const
  h.catalog = [{ ...entry('a', '甲云', ['health', 'activity']), fields: [{ key: 'token', label: { zh: '令牌', en: 'Token' }, secret: true }] }]
  h.conns = []
  const node = (id: string) => document.querySelector<HTMLElement>(`[data-testid="${id}"]`)!
  for (const [health, title, note, actions] of cases) {
    const code = 'healthCode' in health ? health.healthCode : ''
    const pinia = createPinia()
    setActivePinia(pinia)
    useWebCapsStore().mcpCredentialVault = true
    vi.mocked(opsApi.test).mockResolvedValueOnce(conn('a', '甲云', {
      account: health.health === 'ok' ? 'acct' : '', billing: undefined, resources: undefined, ...health,
    }))
    const page = await mountPage(pinia)
    await page.get('[data-testid="ops-cat"]').trigger('click') // 空态里的目录卡：直接带着目录项进到填凭据那一步（页头「添加服务」改去插件）
    await flushPromises()
    node('ops-add-vault').click()
    await flushPromises()
    page.getComponent({ name: 'KeytailFrame' }).vm.$emit('result', { outcome: 'bound', bindingId: 'mb_first' })
    await flushPromises()
    node('ops-add-connect').click()
    await flushPromises()
    const result = node('ops-add-test')
    expect(result.querySelector('b')?.textContent).toBe(title)
    expect(result.querySelector('.acd-note')?.textContent).toBe(note)
    expect(result.textContent?.includes('电脑')).toBe(code === 'egress_offline')
    const buttons = [...node('ops-add-dialog').querySelectorAll<HTMLButtonElement>('footer button')]
    expect(buttons.map((button) => button.textContent)).toEqual(actions)
    if (code === 'credential_unusable') {
      buttons[1].click()
      await flushPromises()
      expect(node('ops-add-cred').dataset.state).toBe('matched')
      expect(node('ops-add-connect')).toHaveProperty('disabled', true)
      node('ops-add-vault').click()
      await flushPromises()
      page.getComponent({ name: 'KeytailFrame' }).vm.$emit('result', { outcome: 'bound', bindingId: 'mb_second' })
      await flushPromises()
      node('ops-add-connect').click()
      await flushPromises()
      expect(opsApi.activate).toHaveBeenLastCalledWith('svc_a', { keytailBindingId: 'mb_second', replaceCredential: true })
    }
    page.unmount()
  }
})

it('主卡片在原说明行提供选择凭据和更换凭据的入口；需要你处理按原因说人话，「重新确认」在弹框里换原连接', async () => {
  h.catalog = [entry('a', '甲云', ['health', 'activity'])]
  const open = vi.spyOn(window, 'open')
  const shapes = new Set<string>()
  const needs = (healthCode: string): Partial<OpsConnection> => ({ health: 'needs_you', healthCode })
  for (const [health, msg, action, en] of [
    [{ health: 'needs_binding', healthCode: 'mcp_binding_required' }, '还没选好甲云用哪份凭据', '去选择'],
    [{ health: 'needs_you', healthCode: 'credential_unusable' }, '没能从密钥保管应用取出甲云的凭据', '换一份'],
    [needs('sync'), '密钥保管应用里有新的改动还没确认。点「重新确认」，在密钥保管应用里解锁一次就好。', '重新确认', 'Your Key Vault app has changes that aren\'t confirmed yet. Tap "Confirm again" and unlock Key Vault app once.'],
    [needs('escrow'), '这份凭据要在密钥保管应用里再允许一次，你不在线时云鸢才能用。', '重新确认', 'Allow this credential once more in Key Vault app so Kite can use it while you\'re away.'],
    [needs('approval'), '这次使用要你在密钥保管应用里批准。', '重新确认', 'Key Vault app needs your approval for this use.'],
    [needs('ai_access'), '这份凭据在密钥保管应用里没有允许智能体使用。', '重新确认', 'This credential isn\'t allowed for agents in Key Vault app.'],
    [needs('connect'), '云鸢和密钥保管应用的连接要重新确认一次。', '重新确认', 'Kite\'s link to Key Vault app needs to be confirmed again.'],
    [{ health: 'needs_you' }, '密钥保管应用要你确认一次，才能继续使用这份凭据。', '重新确认'],
  ] as [Partial<OpsConnection>, string, string, string?][]) {
    h.conns = [conn('a', '甲云', health)]
    const page = await mountPage()
    await pickService(page, 'a')
    const line = page.get('[data-testid="ops-health-line"]')
    expect(line.text()).toBe(`${msg} ${action}`)
    expect(page.find('[data-testid="ops-account-line"]').exists()).toBe(false)
    if (health.health === 'needs_you') shapes.add(skeleton(page.get('[data-testid="ops-page"]').element)) // 各原因同占原说明行，卡片结构一致
    if (en) {
      locale.value = 'en'
      await flushPromises()
      expect(line.text()).toBe(`${en} Confirm again`)
      locale.value = 'zh'
      await flushPromises()
    }
    await line.get('button').trigger('click')
    expect(document.querySelector('[data-testid="ops-add-dialog"] h2')?.textContent).toContain('甲云')
    expect(open).not.toHaveBeenCalled()
    if (health.health === 'needs_you') {
      expect(skeleton(page.get('[data-testid="ops-page"]').element)).toBe([...shapes][0]) // 弹框不挤占卡片
    }
    page.unmount()
  }
  expect(shapes.size).toBe(1)
  h.catalog = [entry('aliyun', '阿里云', ['health', 'resources'])]
  h.conns = [conn('aliyun', '阿里云', { health: 'partial', healthCode: 'mcp_upstream_denied',
    resources: { status: 'unreachable', code: 'mcp_upstream_denied', total: 0, rows: [], fetchedAt: '' } })]
  const partial = await mountPage()
  await pickService(partial, 'aliyun')
  const line = partial.get('[data-testid="ops-health-line"]')
  expect(line.text()).toBe('账号可连接，暂时无法读取此地区的资源。 重试')
  await line.get('button').trigger('click')
  await flushPromises()
  expect(opsApi.resources).toHaveBeenCalledWith('svc_aliyun')
  expect(partial.find('[data-testid="ops-health-line"]').exists()).toBe(false)
  expect(partial.find('[data-testid="ops-add-dialog"]').exists()).toBe(false)
  partial.unmount()
})

it('换一家（换 id、名字，provides 相同）页面结构逐节点一致；没声明费用 / 资源的不出区块；费用读不到时原位说明、格子不增不减', async () => {
  h.catalog = [entry('a', '甲云', ['billing', 'resources', 'activity']), entry('b', '乙云', ['billing', 'resources', 'activity']), entry('c', '丙发信', ['health', 'activity'])]
  const sig = async (id: string, name: string) => {
    h.conns = [conn(id, name)]
    const w = await mountPage()
    await pickService(w, id)
    const s = skeleton(w.get('[data-testid="ops-page"]').element)
    w.unmount()
    return s
  }
  const a = await sig('a', '甲云')
  expect(await sig('b', '乙云')).toBe(a)

  // 只提供 health / activity 的服务：没有费用与资源区块，只有操作记录。
  h.conns = [conn('c', '丙发信', { billing: undefined, resources: undefined })]
  const none = await mountPage()
  await pickService(none, 'c')
  expect([none.find('[data-testid="ops-billing"]').exists(), none.find('[data-testid="ops-tab-resources"]').exists(), none.find('[data-testid="ops-tab-activity"]').exists()]).toEqual([false, false, true])
  none.unmount()

  // 费用读不到：说明占明细那一行，四格仍是四格，健康说明替换账号行（不新增节点）。
  h.conns = [conn('a', '甲云')]
  const ok = await mountPage()
  await pickService(ok, 'a')
  const okShape = [ok.findAll('[data-testid="ops-billing"] .ops-kv').length, ok.findAll('[data-testid="ops-billing"] > *').length]
  // 明细为空也留着明细那一行（与读不到时的说明同一行规则），两态区块同高。
  const okRow = ok.get('[data-testid="ops-billing"] > .ops-bill-items').element.tagName
  expect(ok.find('[data-testid="ops-account-line"]').exists()).toBe(true)
  ok.unmount()
  h.conns = [conn('a', '甲云', { health: 'partial' as OpsHealth, billing: { status: 'permission_denied', fetchedAt: new Date().toISOString() } })]
  const denied = await mountPage()
  await pickService(denied, 'a')
  expect([denied.findAll('[data-testid="ops-billing"] .ops-kv').length, denied.findAll('[data-testid="ops-billing"] > *').length]).toEqual([okShape[0], okShape[1]])
  expect(denied.get('[data-testid="ops-billing-unavailable"]').text()).toContain('账单读取权限')
  expect(denied.get('[data-testid="ops-billing"] > .ops-bill-items').element.tagName).toBe(okRow)
  expect(denied.get('[data-testid="ops-billing"] > .ops-bill-items').attributes('data-testid')).toBe('ops-billing-unavailable')
  expect([denied.find('[data-testid="ops-account-line"]').exists(), denied.get('[data-testid="ops-health-line"]').text()]).toEqual([false, expect.stringContaining('读不到费用')])
  expect(denied.get('[data-testid="ops-health-cap"]').text()).toBe('部分读不到')
  expect(denied.get('[data-testid="ops-summary"]').text()).toContain('甲云未计入')
  locale.value = 'en'
  await flushPromises()
  // 服务名是目录 / 用户给的专名，不随界面语言翻译；去掉专名后界面文字里不能再有中文。
  expect(denied.get('[data-testid="ops-page"]').text().replace(/甲云|乙云|丙发信/g, '')).not.toMatch(/[一-鿿]/)
  denied.unmount()

  const mockWas = config.mock
  config.mock = false // 卡片按钮走真实的 pluginsApi.callCard → opsApi.callTool
  // C19（网页）：这一家的插件带了 ops_connection 卡片，换一家结构仍一致；同名的第二个按钮发的是它自己的 tool / args，待确认走浮层，卡片结构不变。
  locale.value = 'zh'
  const plug = (catalogId: string) => ({
    installId: `ad_${catalogId}`, kind: 'package', name: catalogId, displayName: { zh: '甲云', en: 'Cloud A' }, serviceId: `svc_${catalogId}`, editable: true, state: 'active',
    cards: [{ id: 'quick', position: 'ops_connection', kind: 'actions', title: { zh: '常用操作', en: 'Quick actions' } }],
  })
  const row = { id: 'quick', status: 'ok', at: '2026-12-09T00:00:00Z', data: { buttons: [
    { id: 'b1', label: { zh: '开机', en: 'Start' }, tool: 'start_server', args: { name: 'web-1' } },
    { id: 'b2', label: { zh: '开机', en: 'Start' }, tool: 'start_server', args: { name: 'web-2' } },
  ] } }
  const cardsOf = async (id: string, name: string) => {
    h.plugins = [plug(id)]
    h.cardRows = [row]
    h.conns = [conn(id, name)]
    const w = await mountPage()
    await pickService(w, id)
    return w
  }
  const ca = await cardsOf('a', '甲云')
  const withCards = skeleton(ca.get('[data-testid="ops-page"]').element)
  expect(ca.findAll('[data-testid="plugin-cards"] button').map((b) => b.text())).toEqual(['开机', '开机'])
  await ca.get('[data-testid="plugin-card-quick-b2"]').trigger('click')
  await flushPromises()
  expect(opsApi.callTool).toHaveBeenCalledTimes(1)
  expect(opsApi.callTool).toHaveBeenCalledWith(expect.objectContaining({ serviceId: 'svc_a', tool: 'start_server', arguments: { name: 'web-2' } }))
  expect(toasts()).toEqual(['「开机」在等你确认'])
  expect(skeleton(ca.get('[data-testid="ops-page"]').element)).toBe(withCards) // 提示前后版面不变
  // 页头「添加服务」去插件的运维分类；这一家的「插件设置」按服务号选中；?service= 读一次后抹掉。
  await ca.get('[data-testid="ops-add"]').trigger('click')
  await ca.get('[data-testid="ops-settings"]').trigger('click')
  expect(h.push.mock.calls.map((c) => c[0])).toEqual([
    { path: '/ops', query: { settings: 'plugins', add: 'find', category: 'ops' } },
    { path: '/ops', query: { settings: 'plugins', plugin: 'svc_a' } },
  ])
  ca.unmount()
  expect(skeleton((await cardsOf('b', '乙云')).get('[data-testid="ops-page"]').element)).toBe(withCards)
  h.query = { service: 'svc_b' }
  h.plugins = []
  h.conns = [conn('a', '甲云'), conn('b', '乙云')]
  const linked = await mountPage()
  expect(linked.get('[data-testid="ops-rail-item"].on').attributes('data-service')).toBe('svc_b')
  expect(h.replace).toHaveBeenCalledWith({ path: '/ops', query: {} })
  linked.unmount()
  h.plugins = []
  h.cardRows = []
  config.mock = mockWas
})

it('行上开机先弹带报价的确认：同意只确认一次，结果走浮层，表格行数与操作位置不变；不同意只发拒绝', async () => {
  h.catalog = [entry('a', 'Cloud A', ['billing', 'resources', 'activity'])]
  h.conns = [conn('a', 'Cloud A')]
  const w = await mountPage()
  await pickService(w, 'a')
  const rows = () => w.findAll('[data-testid="ops-res-row"]').length
  const before = [rows(), w.findAll('[data-testid="ops-res-row"] button').map((b) => b.text())]
  await w.get('[data-act="start"]').trigger('click')
  await flushPromises()
  expect(opsApi.callTool).toHaveBeenCalledWith(expect.objectContaining({ serviceId: 'svc_a', tool: 'start_server', arguments: { id: 'i-1', kind: 'server' } }))
  const lines = [...document.body.querySelectorAll('.cd-lines li')].map((l) => l.textContent)
  expect(lines).toEqual(['¥0.18/小时', '2 核 4G']) // 报价排在最前
  ;(document.body.querySelector('.cd-cancel') as HTMLElement).click()
  await flushPromises()
  expect(opsApi.reject).toHaveBeenCalledWith('c1')
  expect(opsApi.confirm).not.toHaveBeenCalled()

  await w.get('[data-act="start"]').trigger('click')
  await flushPromises()
  ;(document.body.querySelector('.cd-confirm') as HTMLElement).click()
  await flushPromises()
  expect(opsApi.confirm).toHaveBeenCalledTimes(1)
  expect(opsApi.confirm).toHaveBeenCalledWith('c1', 'h1')
  expect(toasts()).toEqual(['已确认，结果会出现在操作记录里'])
  expect([rows(), w.findAll('[data-testid="ops-res-row"] button').map((b) => b.text())]).toEqual(before) // 浮层前后：行与按钮不变
  expect(w.text()).not.toContain('已确认')
  w.unmount()

  const original = await vi.mocked(opsApi.callTool).mock.results[0].value
  const postmark = conn('postmark', 'Postmark')
  postmark.resources!.rows = [{ id: '42', kind: 'mail_domain', name: 'mail.example.test', state: 'verified', actions: ['delete'] }]
  h.catalog = [entry('postmark', 'Postmark', ['resources', 'activity'])]
  h.conns = [postmark]
  vi.mocked(opsApi.callTool).mockResolvedValueOnce({ status: 'needs_confirmation', call: {
    ...original.call, tool: 'delete_domain', risk: 'delete', preview: {
      ...original.call.preview, quote: undefined, deletes: [{ kind: 'mail_domain', name: 'mail.example.test' }],
    },
  } })
  const mail = await mountPage()
  await pickService(mail, 'postmark')
  await mail.get('[data-act="delete"]').trigger('click')
  await flushPromises()
  expect(opsApi.callTool).toHaveBeenLastCalledWith({ serviceId: 'svc_postmark', tool: 'delete_domain', arguments: { domainId: 42 }, idempotencyKey: expect.any(String) })
  expect(document.body.querySelector('.cd-lines')?.textContent).toContain('删除发信域名 mail.example.test')
  mail.unmount()

  installTestAuth()
  const real = (await vi.importActual<typeof import('../api/ops')>('../api/ops')).opsApi
  const network = vi.fn()
    .mockResolvedValueOnce(new Response('<html>Error</html>', { status: 502 }))
    .mockResolvedValueOnce(new Response('', { status: 200 }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(new Response(JSON.stringify({ code: 'ops_call_settled', field: 'cursor', result: { call: { callId: 'c1', status: 'rejected' } } }), { status: 409 }))
  vi.stubGlobal('fetch', network)
  await expect(real.confirm('c1', 'h1')).rejects.toMatchObject({ code: 'ops_outcome_unknown', status: 502 })
  await expect(real.confirm('c1', 'h1')).rejects.toMatchObject({ code: 'ops_outcome_unknown', status: 200 })
  await expect(real.discard('svc_a')).resolves.toBeUndefined()
  await expect(real.confirm('c1', 'h1')).rejects.toMatchObject({ code: 'ops_call_settled', field: 'cursor', call: { status: 'rejected' } })
})

it('从运维页「添加服务」打开连接弹框：产生费用一档没有「直接执行」，改了写入档后提交体带 policy', async () => {
  const risk = (name: string, r: 'read' | 'write' | 'cost' | 'delete') => ({ name, label: { zh: name, en: name }, risk: r })
  const cat = { ...entry('a', 'Cloud A', ['billing', 'resources', 'activity']), fields: [{ key: 'token', label: { zh: '令牌', en: 'Token' }, secret: true }], tools: [risk('get', 'read'), risk('stop', 'write'), risk('create', 'cost'), risk('drop', 'delete')] }
  h.catalog = [cat]
  h.conns = []
  const w = await mountPage()
  await w.get('[data-testid="ops-cat"]').trigger('click') // 空态里的目录卡；页头「添加服务」改去插件，不再开这个弹框
  await flushPromises()
  const labels = (tier: string) => [...document.querySelectorAll(`[data-testid="ops-tier-${tier}"] button`)].map((b) => b.textContent)
  expect(labels('write')).toEqual(['直接执行', '先问我', '不允许'])
  expect(labels('cost')).toEqual(['先报价再问我', '不允许'])
  expect(labels('delete')).toEqual(['先列清单再问我', '不允许'])
  const token = document.querySelector('[data-testid="ops-add-field-token"]') as HTMLInputElement
  token.value = 'secret'
  token.dispatchEvent(new Event('input'))
  ;(document.querySelector('[data-testid="ops-tier-write"] [data-m="ask"]') as HTMLElement).click()
  await flushPromises()
  ;(document.querySelector('[data-testid="ops-add-connect"]') as HTMLElement).click()
  await flushPromises()
  expect(opsApi.connect).toHaveBeenCalledWith(expect.objectContaining({ catalogId: 'a', fields: { token: 'secret' }, writeMode: 'ask', policy: { read: 'direct', write: 'ask', cost: 'ask', delete: 'ask', unrated: 'ask' } }))
  w.unmount()
})

it('从连接卡「去连接」进来：地址里只有目录号和卡号；弹框读到卡上建议的凭据并核对一次，连接成功后页面不自己改决策卡', async () => {
  const cat = { ...entry('a', 'Cloud A', ['billing']), fields: [{ key: 'token', label: { zh: '令牌', en: 'Token' }, secret: true }] }
  h.catalog = [cat]
  h.conns = []
  h.query = { connect: 'a', card: 'mx_card1' }
  const pinia = createPinia()
  setActivePinia(pinia)
  useWebCapsStore().mcpCredentialVault = true
  const decisions = useDecisionsStore()
  const card = {
    id: 'mx_card1', kind: 'ops_call', status: 'pending', title: 'x', createdAt: '2026-12-09T00:00:00Z',
    opsCall: {
      callId: 'mx_card1', serviceId: '', serviceName: 'Cloud A', tool: 'connect', toolLabel: '', risk: 'write', status: 'awaiting_confirmation', kind: 'connect', catalogId: 'a',
      who: { kind: 'kite', name: 'Kite' }, createdAt: '2026-12-09T00:00:00Z', credential: { id: 'c_prod', name: '生产令牌', fit: 'matched' },
    },
  } as unknown as Parameters<typeof decisions.applyUpdate>[0]
  decisions.items.push(card as never)
  const forget = vi.spyOn(decisions, 'forget')
  const w = await mountPage(pinia)
  expect(vi.mocked(mcpApi.opsCredentialCounts).mock.calls.map((c) => c.slice(0, 2))).toEqual([['a', 'c_prod']])
  expect(document.querySelector('[data-testid="ops-add-cred"]')?.getAttribute('data-state')).toBe('suggested')
  expect(h.replace).not.toHaveBeenCalledWith(expect.objectContaining({ query: expect.objectContaining({ cred: expect.anything() }) }))
  w.unmount()
  expect(forget).not.toHaveBeenCalled()

  // 这家已经有连接：没连好 → 在弹框里换原连接（不新建第二条）；已连好 → 只弹一句，不开弹框、试连一次，页面结构不变。
  h.query = { connect: 'a' }
  h.conns = [conn('a', 'Cloud A', { health: 'needs_you', healthCode: 'sync' })]
  const fix = await mountPage(pinia)
  const node = (id: string) => document.querySelector<HTMLElement>(`[data-testid="${id}"]`)!
  node('ops-add-vault').click()
  await flushPromises()
  expect(opsApi.begin).toHaveBeenCalledWith(expect.objectContaining({ catalogId: 'a', scope: 'user', replaceServiceId: 'svc_a' }))
  fix.getComponent({ name: 'KeytailFrame' }).vm.$emit('result', { outcome: 'bound', bindingId: 'mb_fix' })
  await flushPromises()
  node('ops-add-connect').click()
  await flushPromises()
  expect(opsApi.activate).toHaveBeenCalledWith('svc_a', expect.objectContaining({ keytailBindingId: 'mb_fix', replaceCredential: true }))
  expect(opsApi.connect).not.toHaveBeenCalled()
  fix.unmount()
  document.body.innerHTML = ''

  h.query = {}
  h.conns = [conn('a', 'Cloud A')]
  const plain = await mountPage(pinia)
  const before = skeleton(plain.get('[data-testid="ops-page"]').element)
  plain.unmount()
  h.query = { connect: 'a', card: 'mx_card1' }
  vi.mocked(opsApi.test).mockClear()
  for (const x of useToasts().items.value) dismissToast(x.id)
  const done = await mountPage(pinia)
  expect(toasts()).toEqual(['Cloud A已经连好了'])
  expect(document.querySelector('[data-testid="ops-add-dialog"]')).toBeNull()
  expect(opsApi.test).toHaveBeenCalledTimes(1)
  expect(opsApi.test).toHaveBeenCalledWith('svc_a')
  expect(skeleton(done.get('[data-testid="ops-page"]').element)).toBe(before)
  done.unmount()
})

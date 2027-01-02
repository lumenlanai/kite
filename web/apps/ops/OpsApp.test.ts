// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, KiteAppError, type HostLink } from '../../packages/kite-app-ui/src'
import { toastItems } from '../../packages/kite-app-ui/src/toast'
import { locale } from './i18n'
import OpsApp from './OpsApp.vue'
import type { OpsConnection, OpsProvide, OpsResource } from '../../src/wire/events'
import type { OpsCatalogEntry } from '../../src/wire/apps'

// 判据 C4（运维应用，只凭假宿主走完核心流程）：
// ① 试连发 kite_test_ops_connection，换凭据发 host.open ops.connect{replaceServiceId}；② 说明行入口与「重新确认」同走 ops.connect；
// ③ 换一家（换 id、名字，provides 相同）页面结构逐节点一致，区块只由目录的 provides 决定；
// ④ 行上的动作只发一次 tools/call（名字与参数取自资源的 actionCalls），行数与操作位置不变；
// ⑤「添加服务」发 ops.connect{}；⑥ ?connect=aliyun&card=mx_1 进来发 ops.connect{catalogId:'aliyun', card:'mx_1'}。
const h = {
  catalog: [] as OpsCatalogEntry[],
  conns: [] as OpsConnection[],
  plugins: [] as unknown[],
  cards: [] as unknown[],
  changed: false,
  tools: [] as { name: string; args: Record<string, unknown> }[],
  opens: [] as unknown[],
  navs: [] as unknown[],
  refused: [] as string[],
  replies: {} as Record<string, (args: Record<string, unknown>) => unknown>,
}
const unpermitted = () => new KiteAppError('refused', 'app_permission_required', -32010)
const ok = (value: unknown) => ({ content: [{ type: 'text', text: JSON.stringify(value) }] })
const emptyPage = { status: 'ok', total: 0, rows: [], fetchedAt: '2026-12-09T00:00:00Z' }

/** 假宿主：按工具名回夹具，记录 tools/call、host.open 与 navigate。 */
function fakeHost(query: Record<string, string>): HostLink {
  return {
    async request(method, params) {
      const body = (params ?? {}) as Record<string, unknown>
      if (method === 'ui/initialize') return { hostContext: { theme: 'light', locale: 'zh-CN', 'com.lumenlan.kite/route': { path: '/apps/ops', query } } }
      if (method === 'kite/host.open') { h.opens.push(body); if (h.refused.includes(body.target as string)) throw unpermitted(); return { changed: h.changed } }
      if (method === 'kite/navigate') { h.navs.push(body); return {} }
      if (method !== 'tools/call') return {}
      const name = body.name as string
      const args = (body.arguments ?? {}) as Record<string, unknown>
      h.tools.push({ name, args })
      const custom = h.replies[name]
      if (custom) return ok(await custom(args))
      if (name === 'kite_get_ops_overview') return ok({ connections: h.conns, entries: h.catalog })
      if (name === 'kite_list_ops_resources') return ok(h.conns.find((c) => c.serviceId === args.serviceId)?.resources ?? emptyPage)
      if (name === 'kite_list_ops_calls') return ok({ calls: [] })
      if (name === 'kite_list_plugins') return ok({ plugins: h.plugins })
      if (name === 'kite_list_plugin_cards') return ok(h.cards)
      return ok({})
    },
    notify() {},
    onNotification() {},
    close() {},
  }
}

const entry = (id: string, name: string, provides: OpsProvide[], tools: OpsCatalogEntry['tools'] = []): OpsCatalogEntry => ({
  id, name: { zh: name, en: name }, blurb: { zh: '', en: '' }, source: 'kite', authKind: 'token', fields: [], provides, tools, help: { zh: '', en: '' },
})
const money = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
const startCall = (id: string) => ({ action: 'start', tool: 'aliyun_start_server', risk: 'cost' as const, label: '开机', arguments: { id, kind: 'server' } })
const server = (over: Partial<OpsResource> = {}): OpsResource => ({
  id: 'i-1', kind: 'server', name: 'web-1', state: 'stopped', actions: ['start'], actionCalls: [startCall('i-1')], ...over,
})
const conn = (catalogId: string, name: string, over: Partial<OpsConnection> = {}): OpsConnection => ({
  serviceId: `svc_${catalogId}`, catalogId, name, account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct',
  policy: { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }, policyEditable: true,
  billing: { status: 'ok', balance: money(10000), monthToDate: money(2500), forecast: money(8000), lastMonth: money(7000), items: [], fetchedAt: new Date().toISOString() },
  resources: { status: 'ok', total: 1, rows: [server()], fetchedAt: '2026-12-09T00:00:00Z' },
  ...over,
})
const plugin = (catalogId: string, source = 'official', cards: unknown[] = []) => ({
  installId: `ad_${catalogId}`, kind: 'package', name: catalogId, toolPrefix: catalogId.slice(0, 1), version: '1.0.0', source, serviceId: `svc_${catalogId}`, cards,
})

/** 去掉文字、只留标签 / testid / class 的节点骨架：两家结构一致就等于「区块只由目录决定」；只取两栏骨架，浮层不算。 */
function skeleton(el: Element): string {
  const kids = [...el.children].map(skeleton).join('')
  return `<${el.tagName}${el.getAttribute('data-testid') ? `#${el.getAttribute('data-testid')}` : ''}.${el.className}>${kids}</>`
}
const shape = (w: VueWrapper) => skeleton(w.get('[data-testid="k-shell"]').element)
const mountPage = async (query: Record<string, string> = {}) => {
  const w = mount(OpsApp, { props: { app: createKiteApp(fakeHost(query)) }, attachTo: document.body })
  await flushPromises()
  return w
}
const pick = async (w: VueWrapper, id: string) => {
  await w.get(`.k-rail-item[data-key="svc_${id}"]`).trigger('click')
  await flushPromises()
}
const click = async (w: VueWrapper, selector: string) => {
  await w.get(selector).trigger('click')
  await flushPromises()
}
const toasts = () => [...document.querySelectorAll('[data-testid="k-toast"]')].map((x) => x.textContent)
const called = (name: string) => h.tools.filter((x) => x.name === name)

beforeEach(() => {
  Object.assign(h, { catalog: [], conns: [], plugins: [], cards: [], changed: false, tools: [], opens: [], navs: [], refused: [], replies: {} })
  toastItems.value = []
})
afterEach(() => {
  locale.value = 'zh'
  document.body.innerHTML = ''
})

it('试连按原因显示说明和操作，换凭据时回到待选择状态', async () => {
  h.catalog = [entry('a', '甲云', ['health', 'activity'])]
  h.plugins = [plugin('a')]
  const cases: [Partial<OpsConnection>, string, 'test' | 'replace' | 'plugin' | 'egress'][] = [
    [{ health: 'unreachable', healthCode: 'mcp_upstream_timeout' }, '连不上 甲云：对方暂时没有响应。 重试', 'test'],
    [{ health: 'unreachable', healthCode: 'mcp_vault_unreachable' }, '连不上 甲云：暂时取不到凭据，密钥保管应用没有响应。 重试', 'test'],
    [{ health: 'auth_failed' }, '凭据被拒绝了，可能已被撤销或过期。 换凭据', 'replace'],
    [{ health: 'needs_you', healthCode: 'credential_unusable' }, '没能从密钥保管应用取出甲云的凭据 换一份', 'replace'],
    [{ health: 'unreachable', healthCode: 'egress_offline', egress: { machineId: 'm_lab', machineName: '实验室主机', online: false } }, '连不上 甲云：执行这项服务的电脑（实验室主机）不在线。 换一台电脑', 'egress'],
    // 与旧运维页一致：这两种说明的入口是去插件设置，不是换凭据弹框
    [{ health: 'partial' }, '读不到费用：这份凭据没有账单读取权限，其余信息正常。 换凭据', 'plugin'],
    [{ health: 'credential_expiring', expiresAt: new Date(Date.now() + 2.5 * 86400000).toISOString() }, '3 天后到期，到期后智能体就用不了这项服务。 更新凭据', 'plugin'],
  ]
  for (const [health, line, kind] of cases) {
    Object.assign(h, { tools: [], opens: [], navs: [] })
    toastItems.value = []
    h.conns = [conn('a', '甲云', { billing: undefined, resources: undefined, ...health })]
    h.replies.kite_test_ops_connection = () => conn('a', '甲云', { billing: undefined, resources: undefined })
    const w = await mountPage()
    await pick(w, 'a')
    expect(w.get('[data-testid="ops-health-line"]').text()).toBe(line)
    await w.get('[data-testid="ops-health-line"] button').trigger('click')
    await flushPromises()
    if (kind === 'test') {
      expect(called('kite_test_ops_connection')).toEqual([{ name: 'kite_test_ops_connection', args: { serviceId: 'svc_a' } }])
      expect(w.find('[data-testid="ops-health-line"]').exists()).toBe(false) // 试连通过：说明换回账号行原位
      expect(toasts()).toEqual(['甲云连接正常'])
      expect(h.opens).toEqual([])
    } else {
      expect(called('kite_test_ops_connection')).toEqual([])
      expect(h.opens).toEqual([{ replace: { target: 'ops.connect', replaceServiceId: 'svc_a' }, plugin: { target: 'plugin', installId: 'ad_a' }, egress: { target: 'plugin', installId: 'ad_a', focus: 'egress' } }[kind]])
    }
    w.unmount()
  }

  // 概况那一格：从没读到过资源写「—」，真的 0 条写 0。重试带回资源就换上，没带不清表；等结果时换了一家，不盖那一家的表。
  h.catalog = [entry('a', '甲云', ['resources', 'activity']), entry('b', '乙云', ['resources', 'activity'])]
  const down = { health: 'unreachable', healthCode: 'mcp_vault_unreachable', billing: undefined, resources: undefined } as const
  h.conns = [conn('a', '甲云', down), conn('b', '乙云', { billing: undefined, resources: emptyPage as OpsConnection['resources'] })]
  const w = await mountPage()
  expect(w.findAll('.ops-tile-v').map((x) => x.text())).toEqual(['— 项资源', '0 项资源'])
  await pick(w, 'a')
  const seen = () => [w.get('.k-tab[data-key="resources"] small').text(), w.findAll('[data-testid="k-table-row"]').length]
  const page = conn('a', '甲云').resources
  for (const [resources, after] of [[undefined, ['—', 0]], [page, ['1', 1]], [undefined, ['1', 1]]] as const) {
    h.replies.kite_test_ops_connection = () => conn('a', '甲云', { ...down, resources })
    await click(w, '[data-testid="ops-health-line"] button')
    expect(seen()).toEqual(after)
  }
  let answer = (_: unknown) => {}
  h.replies.kite_test_ops_connection = () => new Promise((resolve) => { answer = resolve })
  await click(w, '[data-testid="ops-health-line"] button')
  await pick(w, 'b')
  answer(conn('a', '甲云'))
  await flushPromises()
  expect(seen()).toEqual(['0', 0])
})

it('主卡片在原说明行提供选择凭据和更换凭据的入口；需要你处理按原因说人话，「重新确认」换原连接的凭据', async () => {
  h.catalog = [entry('a', '甲云', ['health', 'activity'])]
  const shapes = new Set<string>()
  const needs = (healthCode: string): Partial<OpsConnection> => ({ health: 'needs_you', healthCode })
  for (const [health, msg, action, en] of [
    [{ health: 'needs_binding', healthCode: 'mcp_binding_required' }, '还没选好甲云用哪份凭据', '去选择'],
    [needs('sync'), '密钥保管应用里有新的改动还没确认。点「重新确认」，在密钥保管应用里解锁一次就好。', '重新确认', 'Your Key Vault app has changes that aren\'t confirmed yet. Tap "Confirm again" and unlock Key Vault app once.'],
    [needs('escrow'), '这份凭据要在密钥保管应用里再允许一次，你不在线时云鸢才能用。', '重新确认', 'Allow this credential once more in Key Vault app so Kite can use it while you\'re away.'],
    [needs('approval'), '这次使用要你在密钥保管应用里批准。', '重新确认', 'Key Vault app needs your approval for this use.'],
    [needs('ai_access'), '这份凭据在密钥保管应用里没有允许智能体使用。', '重新确认', 'This credential isn\'t allowed for agents in Key Vault app.'],
    [needs('connect'), '云鸢和密钥保管应用的连接要重新确认一次。', '重新确认', 'Kite\'s link to Key Vault app needs to be confirmed again.'],
    [{ health: 'needs_you' }, '密钥保管应用要你确认一次，才能继续使用这份凭据。', '重新确认'],
  ] as [Partial<OpsConnection>, string, string, string?][]) {
    Object.assign(h, { tools: [], opens: [] })
    h.conns = [conn('a', '甲云', health)]
    const w = await mountPage()
    await pick(w, 'a')
    const line = w.get('[data-testid="ops-health-line"]')
    expect(line.text()).toBe(`${msg} ${action}`)
    expect(w.find('[data-testid="ops-account-line"]').exists()).toBe(false)
    if (health.health === 'needs_you') shapes.add(shape(w)) // 各原因同占原说明行，卡片结构一致
    if (en) {
      locale.value = 'en'
      await flushPromises()
      expect(line.text()).toBe(`${en} Confirm again`)
      locale.value = 'zh'
      await flushPromises()
    }
    await line.get('button').trigger('click')
    await flushPromises()
    // 旧页：「选择凭据」只带目录号（还没有凭据可换）；其余「重新确认 / 换凭据」换原连接的凭据
    expect(h.opens).toEqual([health.health === 'needs_binding' ? { target: 'ops.connect', catalogId: 'a' } : { target: 'ops.connect', replaceServiceId: 'svc_a' }])
    expect(called('kite_test_ops_connection')).toEqual([])
    if (health.health === 'needs_you') expect(shape(w)).toBe([...shapes][0])
    w.unmount()
  }
  expect(shapes.size).toBe(1)

  h.catalog = [entry('aliyun', '阿里云', ['health', 'resources'])]
  h.conns = [conn('aliyun', '阿里云', { health: 'partial', healthCode: 'mcp_upstream_denied', resources: { status: 'unreachable', code: 'mcp_upstream_denied', total: 0, rows: [], fetchedAt: '' } })]
  h.replies.kite_list_ops_resources = () => ({ ...emptyPage, status: 'empty' }) // 重试读回来了：一样都没有也算读到
  h.opens.splice(0)
  const partial = await mountPage()
  await pick(partial, 'aliyun')
  expect(partial.get('[data-testid="ops-health-line"]').text()).toBe('账号可连接，暂时无法读取此地区的资源。 重试')
  await partial.get('[data-testid="ops-health-line"] button').trigger('click')
  await flushPromises()
  expect(called('kite_list_ops_resources')).toEqual([{ name: 'kite_list_ops_resources', args: { serviceId: 'svc_aliyun' } }])
  expect(partial.find('[data-testid="ops-health-line"]').exists()).toBe(false)
  expect(h.opens).toEqual([])
  partial.unmount()
})

it('换一家（换 id、名字，provides 相同）页面结构逐节点一致；没声明费用 / 资源的不出区块；费用读不到时原位说明、格子不增不减', async () => {
  h.catalog = [entry('a', '甲云', ['billing', 'resources', 'activity']), entry('b', '乙云', ['billing', 'resources', 'activity']), entry('c', '丙发信', ['health', 'activity'])]
  const sig = async (id: string, name: string) => {
    h.conns = [conn(id, name)]
    const w = await mountPage()
    await pick(w, id)
    const s = shape(w)
    w.unmount()
    return s
  }
  const a = await sig('a', '甲云')
  expect(await sig('b', '乙云')).toBe(a)

  // 只提供 health / activity 的服务：没有费用与资源区块，只有操作记录。
  h.conns = [conn('c', '丙发信', { billing: undefined, resources: undefined })]
  const none = await mountPage()
  await pick(none, 'c')
  expect([none.find('[data-testid="ops-billing"]').exists(), none.find('.k-tab[data-key="resources"]').exists(), none.find('.k-tab[data-key="activity"]').exists()]).toEqual([false, false, true])
  none.unmount()

  // 费用读不到：说明占明细那一行，四格仍是四格，健康说明替换账号行（不新增节点）。
  h.conns = [conn('a', '甲云')]
  const good = await mountPage()
  await pick(good, 'a')
  const cells = (w: VueWrapper) => [w.findAll('[data-testid="ops-billing"] .ops-kv').length, w.findAll('[data-testid="ops-billing"] > *').length]
  const goodCells = cells(good)
  expect(good.find('[data-testid="ops-account-line"]').exists()).toBe(true)
  good.unmount()
  h.conns = [conn('a', '甲云', { health: 'partial', billing: { status: 'permission_denied', fetchedAt: new Date().toISOString() } })]
  const denied = await mountPage()
  expect(denied.get('[data-testid="ops-summary"]').text()).toContain('甲云未计入')
  await pick(denied, 'a')
  expect(cells(denied)).toEqual(goodCells)
  expect(denied.get('[data-testid="ops-billing"] > .ops-items').attributes('data-testid')).toBe('ops-billing-unavailable')
  expect(denied.get('[data-testid="ops-billing-unavailable"]').text()).toContain('账单读取权限')
  expect([denied.find('[data-testid="ops-account-line"]').exists(), denied.get('[data-testid="ops-health-line"]').text()]).toEqual([false, expect.stringContaining('读不到费用')])
  expect(denied.get('[data-testid="ops-health-cap"]').text()).toBe('部分读不到')
  locale.value = 'en'
  await flushPromises()
  // 服务名是目录 / 用户给的专名、行上的动作名由插件按账号语言给，都不随界面语言翻译；去掉它们后界面文字里不能再有中文。
  expect(denied.get('[data-testid="ops-page"]').text().replace(/甲云|乙云|丙发信|开机/g, '')).not.toMatch(/[一-鿿]/)
  locale.value = 'zh'
  denied.unmount()

  // 从没读到过，和读到过但这次连不上、真的是 0 条，各说各的；版面都不变。
  const at = new Date().toISOString()
  for (const [over, bill, fresh, res, count, foot] of [
    [{ health: 'needs_binding', billing: undefined, resources: undefined }, '还没读到费用。', '', '还没读到资源。', '—', ''],
    [{ billing: { status: 'unreachable', fetchedAt: at }, resources: emptyPage }, '还没读到费用。', '', '这个账号下还没有资源。', '0', '0 条'],
    [{ billing: { status: 'unreachable', monthToDate: money(2500), fetchedAt: at } }, '暂时连不上，显示的是上次读到的数。', '刚刚更新', '', '1', '1 条'],
  ] as [Partial<OpsConnection>, string, string, string, string, string][]) {
    h.conns = [conn('a', '甲云', over)]
    const w = await mountPage()
    await pick(w, 'a')
    const text = (s: string) => (w.find(s).exists() ? w.get(s).text() : '')
    expect([text('[data-testid="ops-billing-unavailable"]'), text('.ops-fresh'), text('[data-testid="ops-res-empty"]'), text('.k-tab[data-key="resources"] small'), text('.k-table-foot')]).toEqual([bill, fresh, res, count, foot])
    expect(cells(w)).toEqual(goodCells)
    w.unmount()
  }

  // C19：这一家的插件带了 ops_connection 卡片，换一家结构仍一致；同名的第二个按钮发的是它自己的工具与参数，结果走浮层，卡片结构不变。
  const quick = { id: 'quick', position: 'ops_connection', kind: 'actions', title: { zh: '常用操作', en: 'Quick actions' } }
  h.cards = [{ id: 'quick', status: 'ok', at: '2026-12-09T00:00:00Z', data: { buttons: [
    { id: 'b1', label: { zh: '开机', en: 'Start' }, tool: 'start_server', args: { name: 'web-1' } },
    { id: 'b2', label: { zh: '开机', en: 'Start' }, tool: 'start_server', args: { name: 'web-2' } },
  ] } }]
  const cardsOf = async (id: string, name: string) => {
    h.plugins = [plugin(id, 'official', [quick])]
    h.conns = [conn(id, name)]
    const w = await mountPage()
    await pick(w, id)
    return w
  }
  const ca = await cardsOf('a', '甲云')
  const withCards = shape(ca)
  expect(ca.findAll('[data-testid="plugin-cards"] button').map((b) => b.text())).toEqual(['开机', '开机'])
  expect(called('kite_list_plugin_cards')).toEqual([{ name: 'kite_list_plugin_cards', args: { installId: 'ad_a', position: 'ops_connection' } }])
  await click(ca, '[data-testid="plugin-card-quick-b2"]')
  expect(called('a_start_server')).toEqual([{ name: 'a_start_server', args: { name: 'web-2' } }])
  expect(toasts()).toEqual(['「开机」已完成'])
  expect(shape(ca)).toBe(withCards) // 提示前后版面不变
  // 「插件设置」按这一家的插件打开宿主的插件页。
  await click(ca, '[data-testid="ops-settings"]')
  expect(h.opens).toEqual([{ target: 'plugin', installId: 'ad_a' }])
  ca.unmount()
  expect(shape(await cardsOf('b', '乙云'))).toBe(withCards)

  // ?service= 选中那一家，读一次就从地址里抹掉。
  h.plugins = []
  h.conns = [conn('a', '甲云'), conn('b', '乙云')]
  h.navs = []
  const linked = await mountPage({ service: 'svc_b' })
  expect(linked.get('.k-rail-item.is-on').attributes('data-key')).toBe('svc_b')
  expect(h.navs).toEqual([{ path: '/apps/ops', query: {}, replace: true }])
})

it('行上开机只发一次 tools/call（名字与参数取自 actionCalls）：结果走浮层，表格行数与操作位置不变；被拒时只说一句', async () => {
  h.catalog = [entry('a', 'Cloud A', ['billing', 'resources', 'activity'])]
  h.conns = [conn('a', 'Cloud A')]
  h.plugins = [plugin('a')]
  const w = await mountPage()
  await pick(w, 'a')
  const layout = () => [w.findAll('[data-testid="k-table-row"]').length, w.findAll('[data-testid="k-table-row"] button').map((b) => b.text())]
  const before = layout()
  expect(before).toEqual([1, ['开机']])
  await click(w, '[data-act="start"]')
  expect(called('aliyun_start_server')).toEqual([{ name: 'aliyun_start_server', args: { id: 'i-1', kind: 'server' } }])
  expect(toasts()).toEqual(['已提交：开机「web-1」，结果会出现在操作记录里'])
  expect(layout()).toEqual(before) // 浮层前后：行与按钮不变
  expect(w.get('[data-testid="k-shell"]').text()).not.toContain('已提交') // 提示不进两栏的版面

  // 在「等你决定」里被拒：只弹一句，不另发请求。
  toastItems.value = []
  h.replies.aliyun_start_server = () => { throw new KiteAppError('rejected', 'ops_call_rejected', -32001) }
  await click(w, '[data-act="start"]')
  expect(called('aliyun_start_server')).toHaveLength(2)
  expect(toasts()).toEqual(['你没有同意这一步'])
  expect(layout()).toEqual(before)
  // 对方说了为什么没收：照原话，并写明是谁说的。
  toastItems.value = []
  h.replies.aliyun_start_server = () => { throw new KiteAppError('failed', 'mcp_tool_failed', -32008, { toolCode: 'zone_closed', detail: { source: 'plugin', message: '这个可用区已停售' } }) }
  await click(w, '[data-act="start"]')
  expect(toasts()).toEqual(['Cloud A：这个可用区已停售'])
  w.unmount()
  // 算不准费用：开机说清没有发起与去哪里开，两家都一样；询价照旧说对方给的原因。
  for (const [tool, said] of [['aliyun_start_server', '算不准这台服务器开机后的费用，所以没有发起开机。常见原因是按固定带宽计费，或镜像等需要另外付费。请到云厂商控制台启动它，费用以控制台显示为准。'], ['volcengine_start_server', '算不准这台服务器开机后的费用，所以没有发起开机。常见原因是按固定带宽计费，或镜像等需要另外付费。请到云厂商控制台启动它，费用以控制台显示为准。'], ['aliyun_quote_server', 'Cloud A：算不出价格'], ['aliyun_preview_start_server', 'Cloud A：算不出价格']] as const) {
    h.conns[0]!.resources!.rows = [server({ actionCalls: [{ ...startCall('i-1'), tool }] })]
    h.replies[tool] = () => { throw new KiteAppError('failed', 'mcp_tool_failed', -32008, { toolCode: 'server_billing_unknown', detail: { source: 'plugin', message: '算不出价格' } }) }
    const page = await mountPage()
    await pick(page, 'a')
    toastItems.value = []
    await click(page, '[data-act="start"]')
    expect(toasts()).toEqual([said])
    page.unmount()
  }

  // 删除类动作：参数照 actionCalls 原样发（发信域名要数字编号）；行尾按钮是危险色。
  const postmark = conn('postmark', 'Postmark')
  postmark.resources = { status: 'ok', total: 1, fetchedAt: '2026-12-09T00:00:00Z', rows: [{
    id: '42', kind: 'mail_domain', name: 'mail.example.test', state: 'verified', actions: ['delete'],
    actionCalls: [{ action: 'delete', tool: 'postmark_delete_domain', risk: 'delete', label: '删除', arguments: { domainId: 42 } }],
  }] }
  h.catalog = [entry('postmark', 'Postmark', ['resources', 'activity'])]
  h.conns = [postmark]
  h.tools = []
  const mail = await mountPage()
  await pick(mail, 'postmark')
  expect(mail.get('[data-act="delete"]').classes()).toContain('ops-danger')
  await click(mail, '[data-act="delete"]')
  expect(called('postmark_delete_domain')).toEqual([{ name: 'postmark_delete_domain', args: { domainId: 42 } }])
  mail.unmount()

  // 第三方 / 本机 / 自建来源的插件：照常出现，资源行不出操作按钮，行尾一句说明；官方插件的行没有动作时不写这句。
  for (const [source, line] of [['third_party', '由第三方插件提供，可让智能体操作'], ['official', '']] as const) {
    h.catalog = [entry('a', 'Cloud A', ['resources', 'activity'])]
    h.conns = [conn('a', 'Cloud A', { resources: { status: 'ok', total: 1, rows: [server({ actions: [], actionCalls: undefined })], fetchedAt: '2026-12-09T00:00:00Z' } })]
    h.plugins = [plugin('a', source)]
    const third = await mountPage()
    await pick(third, 'a')
    expect(third.findAll('[data-testid="k-table-row"] button')).toHaveLength(0)
    expect(third.find('[data-testid="ops-third-party"]').exists() ? third.get('[data-testid="ops-third-party"]').text() : '').toBe(line)
    third.unmount()
  }
})

it('从运维页「添加服务」打开连接界面；「权限」打开云鸢的弹框，改了就重读', async () => {
  const risk = (name: string, r: 'read' | 'write' | 'cost' | 'delete') => ({ name, label: { zh: name, en: name }, risk: r })
  h.catalog = [entry('a', 'Cloud A', ['billing', 'resources', 'activity'], [risk('get', 'read'), risk('stop', 'write'), risk('create', 'cost'), risk('drop', 'delete')]), entry('b', 'Cloud B', ['billing'])]
  h.conns = [conn('a', 'Cloud A')]
  const w = await mountPage()
  await click(w, '[data-testid="ops-add"]')
  expect(h.opens).toEqual([{ target: 'ops.connect' }])
  // 宿主弹框里连好（changed）→ 重读概况，且带上刷新。
  h.changed = true
  h.tools = []
  // 左栏只列已连接的：还没连的 Cloud B 不出现。
  expect(w.findAll('.k-rail-item').some((item) => item.text().includes('Cloud B'))).toBe(false)
  await click(w, '[data-testid="ops-add"]')
  expect(h.opens[1]).toEqual({ target: 'ops.connect' })
  expect(called('kite_get_ops_overview')).toEqual([{ name: 'kite_get_ops_overview', args: { probe: false, refresh: true } }])
  h.changed = false

  await pick(w, 'a')
  // 权限在云鸢自己的弹框里改；改了只重读，应用不另外提示。
  Object.assign(h, { opens: [], tools: [], changed: true })
  await click(w, '[data-testid="ops-policy-open"]')
  expect([h.opens, called('kite_get_ops_overview').map((x) => x.args), toasts()]).toEqual([[{ target: 'ops.policy', serviceId: 'svc_a' }], [{ probe: false }], []])
  h.changed = false
  w.unmount()

  // 一个都没连：空态只有「添加服务」。
  h.conns = []
  h.opens = []
  const empty = await mountPage()
  expect(empty.findAll('[data-testid="ops-empty"] button')).toHaveLength(1)
  await click(empty, '[data-testid="ops-empty-add"]')
  expect(h.opens).toEqual([{ target: 'ops.connect' }])
})

it('没有允许查看：换成「去允许」，允许后接着打开原来要看的那一家；只允许查看时，要操作就带去允许', async () => {
  h.catalog = [entry('a', 'Cloud A', ['resources', 'activity'])]
  h.conns = [conn('a', 'Cloud A')]
  h.plugins = [plugin('a')]
  h.replies.kite_get_ops_overview = () => { throw unpermitted() }
  const w = await mountPage({ service: 'svc_a' })
  const denied = () => w.find('[data-testid="ops-denied"]').exists()
  expect(w.get('[data-testid="ops-denied"]').text()).toBe('没有允许查看运维服务去允许')
  expect(h.opens).toEqual([])
  await click(w, '[data-testid="ops-allow"]')
  expect([h.opens, denied(), toasts()]).toEqual([[{ target: 'app.permissions' }], true, []])
  delete h.replies.kite_get_ops_overview
  h.changed = true
  await click(w, '[data-testid="ops-allow"]')
  expect([denied(), w.get('.k-rail-item.is-on').attributes('data-key')]).toEqual([false, 'svc_a'])

  h.changed = false
  h.refused = ['ops.policy', 'ops.connect']
  h.replies.aliyun_start_server = () => { throw unpermitted() }
  for (const [button, first] of [['[data-testid="ops-policy-open"]', ['ops.policy']], ['[data-testid="ops-add"]', ['ops.connect']], ['[data-act="start"]', []]] as const) {
    h.opens = []
    toastItems.value = []
    await click(w, button)
    expect(h.opens.map((x) => (x as { target: string }).target)).toEqual(first)
    // 说清缺的是「操作运维服务」权限，并给直达「改权限」的入口；点了才打开权限弹框。
    expect(document.querySelector('[data-testid="k-toast"]')!.textContent).toContain('缺少「操作运维服务」权限')
    expect(document.querySelector('[data-testid="k-toast-act"]')!.textContent).toBe('改权限')
    await click(w, '[data-testid="k-toast-act"]')
    expect(h.opens.map((x) => (x as { target: string }).target)).toEqual([...first, 'app.permissions'])
  }
  // 英文同样给出缺哪项权限和「改权限」入口。
  toastItems.value = []
  h.opens = []
  locale.value = 'en'
  await click(w, '[data-testid="ops-add"]')
  expect(document.querySelector('[data-testid="k-toast"]')!.textContent).toContain('Missing the “Make changes in connected services” permission')
  expect(document.querySelector('[data-testid="k-toast-act"]')!.textContent).toBe('Change permission')
  locale.value = 'zh'
  await flushPromises()
  toastItems.value = []
  // 应用的清单没声明这项权限（app_not_allowed）也给出缺哪项权限与改权限入口。
  h.opens = []
  h.replies.aliyun_start_server = () => { throw new KiteAppError('refused', 'app_not_allowed', -32010) }
  await click(w, '[data-act="start"]')
  expect(document.querySelector('[data-testid="k-toast"]')!.textContent).toContain('缺少「操作运维服务」权限')
  await click(w, '[data-testid="k-toast-act"]')
  expect(h.opens.map((x) => (x as { target: string }).target)).toEqual(['app.permissions'])
  toastItems.value = []
  // 被这家的权限挡住：云鸢已经提示过，应用不重复。
  h.opens = []
  h.replies.aliyun_start_server = () => { throw new KiteAppError('refused', 'ops_not_allowed', -32010) }
  await click(w, '[data-act="start"]')
  expect([h.opens, toasts()]).toEqual([[], []])
  // 看着的时候被收回：已读到的内容收起来。
  h.replies.kite_list_ops_calls = () => { throw unpermitted() }
  await click(w, '.k-tab[data-key="activity"]')
  expect([denied(), w.findAll('.k-rail-item').length]).toEqual([true, 0])
})

it('从连接卡「去连接」进来：地址里只有目录号和卡号；没连接就开连接、没连好就换原连接的凭据，连好了只说一句并试连一次', async () => {
  h.catalog = [entry('aliyun', '阿里云', ['billing']), entry('a', 'Cloud A', ['billing'])]
  h.conns = []
  const fresh = await mountPage({ connect: 'aliyun', card: 'mx_1' })
  expect(h.opens).toEqual([{ target: 'ops.connect', catalogId: 'aliyun', card: 'mx_1' }])
  expect(h.navs).toEqual([{ path: '/apps/ops', query: {}, replace: true }]) // 地址里的目录号与卡号读一次就抹掉
  fresh.unmount()

  // 这家已经有连接：没连好 → 换原连接的凭据（不新建第二条）；已连好 → 只弹一句、试连一次，页面结构不变。
  Object.assign(h, { opens: [], navs: [], tools: [] })
  h.conns = [conn('a', 'Cloud A', { health: 'needs_you', healthCode: 'sync' })]
  const fix = await mountPage({ connect: 'a', card: 'mx_2' })
  expect(h.opens).toEqual([{ target: 'ops.connect', catalogId: 'a', replaceServiceId: 'svc_a', card: 'mx_2' }])
  fix.unmount()

  Object.assign(h, { opens: [], tools: [] })
  h.conns = [conn('a', 'Cloud A')]
  const plain = await mountPage()
  const before = shape(plain)
  plain.unmount()
  h.tools = []
  toastItems.value = []
  const done = await mountPage({ connect: 'a', card: 'mx_1' })
  expect(toasts()).toEqual(['Cloud A已经连好了'])
  expect(h.opens).toEqual([])
  expect(called('kite_test_ops_connection')).toEqual([{ name: 'kite_test_ops_connection', args: { serviceId: 'svc_a' } }])
  expect(shape(done)).toBe(before)
})

it('能力与工具名 / 宿主界面一一对应（表驱动）', async () => {
  const rows = [
    server({ id: 'i-1', name: 'web-1', terminal: { state: 'ready', serverId: 'srv_1', kind: 'ssh', address: '10.0.0.5', name: 'web-1', joinable: false } }),
    server({ id: 'i-2', name: 'web-2', actions: ['release'], actionCalls: undefined, deviceId: 'dev_2' }),
    server({ id: 'i-3', name: 'web-3', actionCalls: undefined, terminal: { state: 'not_joined', address: '10.0.0.8', joinable: true } }),
    server({ id: 'i-4', name: 'web-4', actions: ['open_device'], actionCalls: undefined, deviceId: 'dev_4' }),
  ]
  const table: [string, Record<string, string>, string, unknown][] = [
    ['打开终端', {}, '[data-testid="k-table-row"]:nth-child(1) [data-testid="ops-terminal"]', { target: 'server.terminal', serverId: 'srv_1', name: 'web-1', kind: 'ssh' }],
    ['释放服务器', {}, '[data-act="release"]', { target: 'server.release', serverId: 'dev_2', name: 'web-2' }],
    ['接入云鸢', {}, '[data-testid="k-table-row"]:nth-child(3) [data-testid="ops-terminal"]', { target: 'server.join', name: 'web-3', address: '10.0.0.8' }],
    ['设备卡片', {}, '[data-act="open_device"]', { target: 'device', machineId: 'dev_4' }],
    ['插件设置', {}, '[data-testid="ops-settings"]', { target: 'plugin', installId: 'ad_a' }],
    ['地址带终端链接', { terminal: 'open', server: 'srv_1' }, '', { target: 'server.terminal', serverId: 'srv_1', name: 'web-1', kind: 'ssh' }],
    ['链接里的服务器还没读到，写明了类型', { terminal: 'open', server: 'srv_9', kind: 'host' }, '', { target: 'server.terminal', serverId: 'srv_9', kind: 'host' }],
    ['链接里的服务器还没读到，没写类型', { terminal: 'open', server: 'srv_9' }, '', undefined],
  ]
  for (const [, query, trigger, expected] of table) {
    Object.assign(h, { opens: [], navs: [], tools: [] })
    h.catalog = [entry('a', 'Cloud A', ['billing', 'resources', 'activity'])]
    h.conns = [conn('a', 'Cloud A', { resources: { status: 'ok', total: 4, rows, fetchedAt: '2026-12-09T00:00:00Z' } })]
    h.plugins = [plugin('a')]
    const w = await mountPage(query)
    if (trigger) {
      await pick(w, 'a')
      await click(w, trigger)
    }
    expect(h.opens).toEqual(expected ? [expected] : [])
    expect(w.find('[data-testid="ops-terminal-tip"]').exists() ? w.get('[data-testid="ops-terminal-tip"]').text() : '').toBe(expected ? '' : '还没读到这台服务器。先查看其他地域，再从那一行打开终端。')
    w.unmount()
  }
  // 读数据用的工具名：概况带目录，资源与操作记录按页取，插件按服务号对上。
  h.tools = []
  const w = await mountPage()
  await pick(w, 'a')
  expect(h.tools.map((x) => x.name)).toEqual(expect.arrayContaining(['kite_get_ops_overview', 'kite_list_plugins', 'kite_list_ops_calls']))
  expect(called('kite_get_ops_overview')[0].args).toEqual({ probe: false })
  w.unmount()

  // 一家一直不回：先列出两家的名称，回了的照常显示，没回的在原位占着，行的顺序和个数不变。
  h.catalog = [entry('a', 'Cloud A', ['billing', 'resources', 'activity']), entry('b', 'Cloud B', ['billing', 'resources', 'activity'])]
  h.conns = [conn('a', 'Cloud A'), conn('b', 'Cloud B')]
  const listed = h.conns.map((c) => ({ ...c, health: '', account: '', billing: undefined, resources: undefined, pending: true }))
  h.replies.kite_get_ops_overview = (args) => {
    if (!args.serviceId) return { connections: listed, entries: h.catalog }
    return args.serviceId === 'svc_a' ? { connections: [h.conns[0]] } : new Promise(() => {})
  }
  const slow = await mountPage()
  const tiles = slow.findAll('[data-testid="ops-tile"]')
  expect(tiles.map((r) => r.find('b').text())).toEqual(['Cloud A', 'Cloud B'])
  expect(tiles[0]!.text()).toContain('¥25')
  expect(tiles[1]!.text()).toContain('正在读取…')
  // 重读时列表没读到：在读的那一行标成没读到，不一直转。
  const answer = h.replies.kite_get_ops_overview!
  h.replies.kite_get_ops_overview = () => { throw new Error('down') }
  h.changed = true
  await click(slow, '[data-testid="ops-add"]')
  expect(slow.findAll('[data-testid="ops-tile"]')[1]!.text()).not.toContain('正在读取…')
  slow.unmount()

  // 地址里指的那一家不等最慢的那家。
  h.replies.kite_get_ops_overview = answer
  const linked = await mountPage({ service: 'svc_a' })
  expect(linked.find('[data-testid="ops-account-line"]').exists()).toBe(true)
  linked.unmount()
})

it('操作记录：动作和位置用有业务含义的中英名称，认不出用通用说法，不露内部工具名或编号', async () => {
  const call = (over: Record<string, unknown>): Record<string, unknown> => ({
    callId: 'oc_1', serviceId: 'svc_a', serviceName: '甲云', tool: 'stop_server', toolLabel: '运维操作', risk: 'write',
    status: 'succeeded', kind: 'call', who: { kind: 'agent', name: '智能体', actionName: '巡检' }, createdAt: new Date(2026, 11, 9, 12, 0).toISOString(), ...over,
  })
  h.catalog = [entry('a', '甲云', ['resources', 'activity'])]
  h.conns = [conn('a', '甲云')]
  h.plugins = [{
    ...plugin('a'),
    displayName: { zh: '甲云', en: 'Cloud A' }, toolPrefix: 'a',
    permissions: { tools: [{ name: 'a_stop_server', label: { zh: '停止服务器', en: 'Stop server' }, risk: 'write' }], hosts: [], runOptions: [] },
  }]
  h.replies.kite_list_ops_calls = () => ({ calls: [
    call({}),
    call({ callId: 'oc_2', tool: 'unknown_tool', toolLabel: '运维操作', who: { kind: 'app', name: '产品交付', appName: '产品交付' } }),
    call({ callId: 'oc_3', tool: 'kite.set_policy', toolLabel: '运维操作', who: { kind: 'me', name: '我' } }),
    call({ callId: 'oc_4', tool: 'mcp_9f3a1c2d-1111-2222-3333-444444444444', toolLabel: '运维操作', serviceId: 'svc_missing', serviceName: 'svc_missing', who: { kind: 'agent', name: '智能体' } }),
  ] })
  const w = await mountPage()
  await flushPromises()
  const cells = () => w.findAll('[data-testid="k-table-row"]').map((r) => r.findAll('td').map((td) => td.text()))
  expect(cells()).toEqual([
    ['12月9日 12:00', '智能体', '巡检 · 甲云', '停止服务器', '写入', '已完成'],
    ['12月9日 12:00', '产品交付', '甲云', '运维操作', '写入', '已完成'],
    ['12月9日 12:00', '你', '甲云', '修改权限', '写入', '已完成'],
    ['12月9日 12:00', '智能体', '其他服务', '运维操作', '写入', '已完成'],
  ])
  expect(w.text()).not.toContain('a_stop_server')
  expect(w.text()).not.toContain('unknown_tool')
  expect(w.text()).not.toContain('mcp_9f3a1c2d')

  locale.value = 'en'
  await flushPromises()
  expect(cells()).toEqual([
    ['Dec 9 12:00', '智能体', '巡检 · Cloud A', 'Stop server', 'Write', 'Done'],
    ['Dec 9 12:00', '产品交付', 'Cloud A', 'Ops action', 'Write', 'Done'],
    ['Dec 9 12:00', 'You', 'Cloud A', 'Change permissions', 'Write', 'Done'],
    ['Dec 9 12:00', '智能体', 'Other service', 'Ops action', 'Write', 'Done'],
  ])
  w.unmount()
})

it('查看其他地域：点了才请求，失败的能单独重试，操作后不收回', async () => {
  type Args = Record<string, unknown>
  const CITY: Record<string, string> = { r1: '甲城', r2: '乙城', r3: '丙城', r4: '丁城' }
  const kinds = (...list: [string, string][]) => list.map(([kind, status]) => ({ kind, status, count: 0 }))
  const region = (id: string, total: number, over: Args = {}) => ({ id, name: { zh: CITY[id], en: id }, status: 'ok', total, kinds: kinds(['server', 'ok']), ...over })
  const lost = (id: string, over: Args = {}) => region(id, 0, { status: 'unreachable', kinds: undefined, ...over })
  const rowsIn = (id: string, from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => server({ id: `${id}-${from + i}`, name: `${id}-${from + i}`, region: id, actions: ['release'], actionCalls: undefined, deviceId: `dev_${id}_${from + i}` }))
  const page = (regions: Args[], rows: OpsResource[] = [], over: Args = {}) => ({ status: 'ok', total: regions.reduce((n, r) => n + (r.total as number), 0), rows, regions, next: regions.length === 1 ? regions[0]!.next : undefined, kindOptions: ['server', 'disk'], fetchedAt: '2026-12-09T00:00:00Z', ...over })
  const asked = () => called('kite_list_ops_resources').map((x) => Object.fromEntries(Object.entries(x.args).filter(([k]) => k !== 'serviceId')))
  const names = (w: VueWrapper) => w.findAll('.ops-nm').map((x) => x.text())
  const foot = (w: VueWrapper) => w.get('.k-table-foot').text()
  const tab = (w: VueWrapper) => w.get('.k-tab[data-key="resources"] small').text()
  const scroll = async (w: VueWrapper) => { await w.get('[data-testid="k-table-scroll"]').trigger('scroll'); await flushPromises() }
  const next = '[data-testid="ops-region-next"]'
  const retry = '[data-testid="ops-region-retry"]'
  const open = async (resources: unknown, over: Partial<OpsConnection> = {}, tile = /^甲城 (\d+\+?|—) 项资源$/) => {
    h.catalog = [entry('a', '甲云', ['resources', 'activity'])]
    h.conns = [conn('a', '甲云', { billing: undefined, resources: resources as OpsConnection['resources'], ...over })]
    h.tools = []
    toastItems.value = []
    const w = await mountPage()
    expect(w.get('.ops-tile-v').text()).toMatch(tile) // 总览那一格只说默认地域
    await pick(w, 'a')
    return w
  }
  /** 依次回这些结果；用完再要就报错。 */
  const script = (...replies: unknown[]) => {
    h.tools = []
    h.replies.kite_list_ops_resources = () => { const r = replies.shift(); if (!r || r instanceof Error) throw r ?? new Error('没有准备这一次的结果'); return r }
  }

  // 点之前不请求；点了接在后面，没读到的地域不影响别的行，重试只读那一个。
  const first = page([region('r1', 3)], rowsIn('r1', 1, 3), { otherRegions: 'c0' })
  const w = await open(first)
  expect([asked(), tab(w), foot(w)]).toEqual([[], '3+', '甲城 · 3 条查看其他地域'])
  expect(w.findAll('[data-testid="ops-kind"] option').map((o) => o.text())).toEqual(['云服务器', '磁盘']) // 一块磁盘都没有也能选
  let answer!: (value: unknown) => void
  script(new Promise((resolve) => { answer = resolve }), page([region('r4', 0)]), page([lost('r2', { name: undefined })]), page([region('r2', 1)], rowsIn('r2', 1, 1)))
  await click(w, next)
  expect([foot(w), names(w).length, w.get(next).attributes('disabled')]).toEqual(['甲城 · 3 条正在查看其他地域…', 3, ''])
  answer(page([lost('r2'), region('r3', 4)], rowsIn('r3', 1, 4), { otherRegions: 'c1', regionsLeft: 1 }))
  await flushPromises()
  expect([asked(), tab(w), foot(w)]).toEqual([[{ otherRegions: 'c0' }], '7+', '已看 3 个地域，还剩 1 个 · 7 条继续查看'])
  expect(w.findAll('[data-testid="k-table-row"]')[3]!.findAll('td')[3]!.text()).toBe('丙城')
  await scroll(w)
  expect([asked()[1], tab(w), foot(w)]).toEqual([{ otherRegions: 'c1' }, '7+', '乙城没读到 · 已看 3 个地域 · 7 条重试'])
  await click(w, retry)
  expect([foot(w), toasts()]).toEqual(['乙城没读到 · 已看 3 个地域 · 7 条重试', ['乙城没读到']]) // 这次没给名称，沿用拿到过的
  await click(w, retry)
  expect([asked().slice(2), tab(w), foot(w)]).toEqual([[{ region: 'r2' }, { region: 'r2' }], '8', '全部 4 个地域 · 8 条'])
  w.unmount()

  // 滚到底先续已展开地域的下一页；释放第 1 行后只重读这个地域、读回原来的页数，别的地域不收回。
  const long = await open(page([region('r1', 51, { next: 'p2' })], rowsIn('r1', 1, 50), { otherRegions: 'c0' }))
  script(page([region('r2', 1)], rowsIn('r2', 1, 1), { otherRegions: 'c1', regionsLeft: 1 }), page([region('r1', 51)], rowsIn('r1', 51, 51)), page([region('r3', 1)], rowsIn('r3', 1, 1)))
  await click(long, next)
  await scroll(long)
  await scroll(long)
  expect([asked(), names(long).length, tab(long)]).toEqual([[{ otherRegions: 'c0' }, { region: 'r1', cursor: 'p2' }, { otherRegions: 'c1' }], 53, '53'])
  script(page([region('r1', 50, { next: 'q2' })], rowsIn('r1', 2, 50)), page([region('r1', 50)], rowsIn('r1', 51, 51)))
  h.changed = true
  await click(long, '[data-act="release"]')
  expect([asked(), names(long)[0], names(long).slice(-3), tab(long)]).toEqual([[{ region: 'r1' }, { region: 'r1', cursor: 'q2' }], 'r1-2', ['r1-51', 'r2-1', 'r3-1'], '52'])
  // 读到一半失败：旧行都在，标成没读全。
  script(page([region('r1', 49, { next: 'z2' })], rowsIn('r1', 3, 50)), new Error('down'))
  await click(long, '[data-act="release"]')
  expect([names(long).length, foot(long)]).toEqual([52, '甲城没读全 · 已看 3 个地域 · 52 条重试'])
  h.changed = false
  long.unmount()

  // 一行都没有就接着查；一批全部失败就停下，等用户点。空态只说查过的种类。
  const none = await open(page([region('r1', 0)], [], { otherRegions: 'c0' }))
  const empty = () => none.get('[data-testid="ops-region-empty"]').text()
  expect([tab(none), empty(), foot(none)]).toEqual(['—', '甲城没有云服务器。 查看其他地域', '甲城 · 0 条'])
  script(page([region('r2', 0)], [], { otherRegions: 'c1', regionsLeft: 2 }), page([lost('r3')], [], { otherRegions: 'c2', regionsLeft: 1 }), page([region('r4', 0)]), page([region('r3', 0)]))
  await click(none, next)
  expect([asked(), empty()]).toEqual([[{ otherRegions: 'c0' }, { otherRegions: 'c1' }], '丙城没读到 继续查看'])
  await click(none, next)
  await click(none, retry)
  expect([asked().slice(2), tab(none), empty(), foot(none)]).toEqual([[{ otherRegions: 'c2' }, { region: 'r3' }], '0', '全部 4 个地域都没有云服务器。', '全部 4 个地域 · 0 条'])
  none.unmount()

  // 换种类沿用展开；旧种类晚到的结果丢弃。其他地域读不到时只弹一句，入口还在。
  const late = await open(first)
  script(new Promise((resolve) => { answer = resolve }), page([region('r1', 1)], [server({ id: 'd-1', kind: 'disk', name: 'd-1', region: 'r1' })], { otherRegions: 'd0' }), new Error('down'))
  await click(late, next)
  await late.get('[data-testid="ops-kind"]').setValue('disk')
  await flushPromises()
  answer(page([region('r2', 1)], rowsIn('r2', 1, 1)))
  await flushPromises()
  expect([asked(), names(late), toasts(), foot(late)]).toEqual([[{ otherRegions: 'c0' }, { kind: 'disk' }, { kind: 'disk', otherRegions: 'd0' }], ['d-1'], ['其他地域暂时读不到'], '甲城 · 1 条查看其他地域'])
  // 地域清单没读到（返回里没有地域，也没有游标）不算查完：入口还在，再点接着查。
  script({ status: 'unreachable', code: 'mcp_upstream_unreachable', total: 0, rows: [], fetchedAt: '' }, page([region('r2', 0)]))
  await click(late, next)
  expect([tab(late), foot(late)]).toEqual(['1+', '甲城 · 1 条查看其他地域'])
  await click(late, next)
  expect([asked(), foot(late)]).toEqual([[{ kind: 'disk', otherRegions: 'd0' }, { kind: 'disk', otherRegions: 'd0' }], '全部 2 个地域 · 1 条'])
  late.unmount()

  // 默认地域没读全、没权限：页头、表体与页脚不互相矛盾。
  const part = { status: 'unreachable', kinds: kinds(['server', 'ok'], ['disk', 'unreachable']) }
  for (const [resources, line, body, kind] of [
    [page([region('r1', 3, part)], rowsIn('r1', 1, 3), { ...part, otherRegions: 'c0' }), '这个地域有些资源没读到。 重试', '甲城没读全 · 3 条重试查看其他地域', '云服务器等 2 种'],
    [page([lost('r1', { status: 'permission_denied' })], [], { status: 'permission_denied', otherRegions: 'c0' }), '当前凭据无法读取此地区的资源，请核对权限。 重试', '没有权限读取这个地域的资源。 查看其他地域', '种类'],
  ] as const) {
    const view = await open(resources, { health: 'partial' })
    expect([view.get('[data-testid="ops-kind"] option').text(), view.get('[data-testid="ops-health-line"]').text(), view.find('.k-table-empty').exists() ? view.get('.k-table-empty').text() + foot(view) : foot(view)]).toEqual([kind, line, body])
    view.unmount()
  }

  // 页头的提示只由读全了的重读来清：翻过页的要读到原来的页数，地域里有一种没读到也不算；账单读不到时改按账单说。
  const line = (w: VueWrapper) => (w.find('[data-testid="ops-health-line"]').exists() ? w.get('[data-testid="ops-health-line"]').text() : '')
  const fix = '[data-testid="ops-health-line"] button'
  const two = (over: Args = {}) => page([region('r1', 2, { next: 'p2', ...over })], rowsIn('r1', 1, 1))
  const tail = () => page([region('r1', 2)], rowsIn('r1', 2, 2))
  for (const [status, after] of [[undefined, ''], ['unreachable', '费用暂时读不到 重试'], ['permission_denied', '读不到费用：这份凭据没有账单读取权限，其余信息正常。 换凭据']] as const) {
    const sick = await open({ ...two(part), ...part }, { health: 'partial', billing: status && { status, fetchedAt: '' } })
    script(tail(), two(), new Error('down'), two(part), tail(), two(), tail())
    await scroll(sick)
    for (const said of ['这个地域有些资源没读到。 重试', '这个地域有些资源没读到。 重试', after]) {
      await click(sick, fix)
      expect([line(sick), names(sick)]).toEqual([said, ['r1-1', 'r1-2']])
    }
    expect(asked()).toEqual([{ region: 'r1', cursor: 'p2' }, ...[1, 2, 3].flatMap(() => [{ region: 'r1' }, { region: 'r1', cursor: 'p2' }])])
    sick.unmount()
  }
  // 提示本来就是账单引起的：资源重读成功也不清。
  h.changed = true
  const bill = await open(first, { health: 'partial', billing: { status: 'unreachable', fetchedAt: '' } })
  script(first)
  await click(bill, '[data-act="release"]')
  expect([asked(), line(bill)]).toEqual([[{ region: 'r1' }], '费用暂时读不到 重试'])
  bill.unmount()

  // 没有地域概念的服务：页头重试也读到原来的页数再整段换上；没读到只弹一句，表格不动。
  const plain = (from: number, next?: string, status = 'ok') => ({ status, total: 2, rows: [server({ id: `n-${from}`, name: `n-${from}` })], next, fetchedAt: '' })
  const flat = await open(plain(1, 'p2', 'unreachable'), { health: 'partial' }, /项资源$/)
  script(plain(2), plain(3, 'q2'), plain(4, undefined, 'unreachable'), plain(5, 'z2'), plain(6))
  await scroll(flat)
  await click(flat, fix)
  expect([names(flat), toasts(), line(flat)]).toEqual([['n-1', 'n-2'], ['账号可连接，暂时无法读取此地区的资源。'], '这个地域有些资源没读到。 重试'])
  await click(flat, fix)
  expect([asked(), names(flat), line(flat)]).toEqual([[{ cursor: 'p2' }, {}, { cursor: 'q2' }, {}, { cursor: 'z2' }], ['n-5', 'n-6'], ''])
  flat.unmount()

  // 换种类还没读回来就释放：按新种类从头读、接着查，旧种类的行和游标都不再用。
  const disks = (id: string, over: Args = {}) => page([region(id, 1, { kinds: kinds(['disk', 'ok']) })], [server({ id: `d-${id}`, kind: 'disk', name: `d-${id}`, region: id })], over)
  const cut = await open(first)
  script(page([region('r2', 1)], rowsIn('r2', 1, 1), { otherRegions: 'c1', regionsLeft: 1 }), new Promise((resolve) => { answer = resolve }), disks('r1', { otherRegions: 'd0' }), disks('r2'))
  await click(cut, next)
  await cut.get('[data-testid="ops-kind"]').setValue('disk')
  await click(cut, '[data-act="release"]')
  answer(disks('r4'))
  await flushPromises()
  expect([asked().slice(1), names(cut), foot(cut)]).toEqual([[{ kind: 'disk' }, { kind: 'disk' }, { kind: 'disk', otherRegions: 'd0' }], ['d-r1', 'd-r2'], '全部 2 个地域 · 2 条'])
  cut.unmount()

  // 释放后马上切到「操作记录」：那个地域照样重读，切回来已是新的。
  const away = await open(first)
  script(page([region('r1', 2)], rowsIn('r1', 2, 3)))
  h.replies.kite_get_ops_overview = () => new Promise((resolve) => { answer = resolve })
  await click(away, '[data-act="release"]')
  await click(away, '.k-tab[data-key="activity"]')
  answer({ connections: h.conns, entries: h.catalog })
  await flushPromises()
  await click(away, '.k-tab[data-key="resources"]')
  expect([asked(), names(away)]).toEqual([[{ region: 'r1' }], ['r1-2', 'r1-3']])
  delete h.replies.kite_get_ops_overview
  away.unmount()

  // 选着种类、默认地域没读到：重试和查看其他地域都给。
  const pickd = await open(first)
  script(page([lost('r1')], [], { otherRegions: 'd0' }), disks('r1'))
  await pickd.get('[data-testid="ops-kind"]').setValue('disk')
  await flushPromises()
  expect(pickd.findAll('.k-table-empty button').map((b) => b.text())).toEqual(['重试', '查看其他地域'])
  await click(pickd, retry)
  expect([asked(), names(pickd)]).toEqual([[{ kind: 'disk' }, { kind: 'disk', region: 'r1' }], ['d-r1']])
  pickd.unmount()

  // 换过凭据：旧凭据读到的行、种类和其他地域马上收起，只按新凭据读默认地域。
  for (const entrance of [fix, '[data-testid="ops-add"]']) {
    const swap = await open(first, { health: 'auth_failed' })
    script(disks('r1', { otherRegions: 'd0' }), disks('r2'))
    await swap.get('[data-testid="ops-kind"]').setValue('disk')
    await flushPromises()
    await click(swap, next)
    expect(names(swap)).toEqual(['d-r1', 'd-r2'])
    h.replies.kite_get_ops_overview = () => new Promise((resolve) => { answer = resolve })
    await click(swap, entrance)
    expect([names(swap), swap.get('.k-table-empty').text()]).toEqual([[], '正在读取…'])
    answer({ connections: [{ ...h.conns[0]!, health: 'ok', resources: page([region('r1', 1)], rowsIn('r1', 9, 9), { otherRegions: 'e0' }) }], entries: h.catalog })
    await flushPromises()
    expect([names(swap), foot(swap), asked().length]).toEqual([['r1-9'], '甲城 · 1 条查看其他地域', 2])
    delete h.replies.kite_get_ops_overview
    swap.unmount()
  }
})

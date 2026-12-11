// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import { dismissToast, useToasts } from '../composables/useToast'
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
      confirm: vi.fn(async () => ({})),
      reject: vi.fn(async () => ({})),
      connect: vi.fn(async () => h.conns[0] ?? { serviceId: 'svc_new', catalogId: 'a', name: 'Cloud A', account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct' }),
      test: vi.fn(async () => ({ serviceId: 'svc_new', catalogId: 'a', name: 'Cloud A', account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct' })),
    },
  }
})

vi.mock('../api/mcpServicesApi', async (orig) => {
  const real = await orig<typeof import('../api/mcpServicesApi')>()
  return { ...real, mcpApi: { ...real.mcpApi, egressMachines: vi.fn(async () => []), opsCredentialCounts: vi.fn(async (_id: string, credentialId?: string) => ({ counts: { matched: 1, untagged: 0 }, ...(credentialId ? { item: { id: credentialId, name: '生产令牌', fit: 'matched' as const } } : {}) })) } }
})

import { mcpApi } from '../api/mcpServicesApi'
import { useDecisionsStore } from '../stores/decisions'
import { useWebCapsStore } from '../stores/webCaps'
import { opsApi } from '../api/ops'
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
  const w = mount(OpsView, { global: { plugins: [pinia] }, attachTo: document.body })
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
  h.replace.mockClear()
  h.push.mockClear()
  sessionStorage.clear()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  setActivePinia(createPinia())
  for (const x of useToasts().items.value) dismissToast(x.id)
})
afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  locale.value = 'zh'
  document.body.innerHTML = ''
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
})

it('从运维页「添加服务」打开连接弹框：产生费用一档没有「直接执行」，改了写入档后提交体带 policy', async () => {
  const risk = (name: string, r: 'read' | 'write' | 'cost' | 'delete') => ({ name, label: { zh: name, en: name }, risk: r })
  const cat = { ...entry('a', 'Cloud A', ['billing', 'resources', 'activity']), fields: [{ key: 'token', label: { zh: '令牌', en: 'Token' }, secret: true }], tools: [risk('get', 'read'), risk('stop', 'write'), risk('create', 'cost'), risk('drop', 'delete')] }
  h.catalog = [cat]
  h.conns = []
  const w = await mountPage()
  await w.get('[data-testid="ops-add"]').trigger('click')
  await flushPromises()
  ;(document.querySelector('[data-testid="ops-cat-option"]') as HTMLElement).click()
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
})

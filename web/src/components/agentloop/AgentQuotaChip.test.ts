// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, disposePinia, setActivePinia, type Pinia } from 'pinia'
import { h } from 'vue'
import { kite } from '../../api/ws'
import { locale } from '../../i18n'
import { useAgentQuotaStore } from '../../stores/agentQuota'
import { useConnStore } from '../../stores/conn'
import { useFleetStore } from '../../stores/fleet'
import type { AgentQuotaRequest, AgentQuotaResponse } from '../../wire/events'
import type { Machine, Session } from '../../wire/view'
import AgentQuotaChip from './AgentQuotaChip.vue'

const session = { id: 's-quota', machineId: 'PC-quota', agent: 'deepseek', vendor: 'deepseek-harness', kind: 'agent' } as unknown as Session
let pinia: Pinia
let wrapper: VueWrapper | undefined
let sent: AgentQuotaRequest[]

// 页头里芯片左右各有一个邻居：状态来回切换，节点数与邻居内容都不该变（版面位置与高度由视觉门在真实浏览器里量）。
const Row = { render: () => h('div', { 'data-testid': 'row' }, [h('span', { 'data-testid': 'left' }, '标题'), h(AgentQuotaChip, { session }), h('span', { 'data-testid': 'right' }, '上下文')]) }
const chipText = () => wrapper!.get('[data-testid="companion-quota-text"]').text()
// 回包只能兑现本页真实发出的请求：有在途的就回它，没有就先发一条（强制）再回。
async function reply(body: Partial<AgentQuotaResponse>) {
  const store = useAgentQuotaStore()
  const key = { machineId: session.machineId, vendor: session.vendor }
  const reqId = store.entryOf(key.machineId, key.vendor)?.currentReqId ?? store.beginRequest({ sessionId: session.id, ...key, force: true })!.reqId
  store.applyResponse({ reqId, sessionId: session.id, status: 'ok', fetchedAtMs: Date.now(), ...body })
  await flushPromises()
}
async function mountRow() {
  wrapper = mount(Row, { attachTo: document.body, global: { plugins: [pinia] } })
  await flushPromises()
}

beforeEach(() => {
  pinia = createPinia(); setActivePinia(pinia)
  locale.value = 'zh'; sent = []
  useConnStore().connected = true
  useFleetStore().machines = [{ id: session.machineId, online: true, owned: true } as unknown as Machine]
  vi.spyOn(kite, 'requestAgentQuota').mockImplementation((req) => { sent.push(req) })
})
afterEach(() => {
  wrapper?.unmount(); wrapper = undefined
  useAgentQuotaStore().reset(); disposePinia(pinia); vi.restoreAllMocks(); document.body.innerHTML = ''
})

it('余额以币种符号显示，中英文都读得出，用完时换成「余额已用完」', async () => {
  await mountRow()
  // 同一台电脑、同一智能体的另一个对话：共用这一份，不再多查一次。
  const other = mount(AgentQuotaChip, { props: { session: { ...session, id: 's-other' } }, global: { plugins: [pinia] } })
  await flushPromises()
  expect(sent).toHaveLength(1)
  other.unmount()
  await reply({ balances: [{ currency: 'CNY', amount: '12.34' }] })
  expect(chipText()).toBe('余额 ¥12.34')
  locale.value = 'en'; await flushPromises()
  expect(chipText()).toBe('Balance ¥12.34')
  locale.value = 'zh'
  await reply({ balances: [{ currency: 'CNY', amount: '0.00', exhausted: true }] })
  expect(chipText()).toBe('余额已用完')
  // 之后读取失败（密钥没配好）：旧余额仍然显示，不因为回包没有额度桶就丢掉。
  await reply({ balances: [{ currency: 'CNY', amount: '12.34' }] })
  await reply({ status: 'unavailable', errorCode: 'key_missing', balances: undefined, fetchedAtMs: undefined })
  expect(chipText()).toBe('余额 ¥12.34')
})

it('只在点刷新时才读的额度：无读数时提示点刷新，点了带上用户触发', async () => {
  await mountRow()
  await reply({ status: 'unavailable', errorCode: 'refresh_on_request' })
  expect(chipText()).toBe('点刷新查看额度')
  await wrapper!.get('[data-testid="companion-quota-toggle"]').trigger('click')
  const refresh = document.querySelector('[data-testid="companion-quota-refresh"]') as HTMLButtonElement
  refresh.click(); await flushPromises()
  expect(sent[sent.length - 1]).toMatchObject({ force: true, trigger: 'user' })
  // 自动轮询（非用户点击）不带 trigger。
  expect(sent[0]!.trigger).toBeUndefined()
})

it('状态来回切换时，芯片所在行的节点数与邻居内容不变，说明只在浮层里', async () => {
  await mountRow()
  const row = wrapper!.get('[data-testid="row"]').element
  const sides = () => ['left', 'right'].map((k) => wrapper!.get(`[data-testid="${k}"]`).element.outerHTML)
  await reply({ buckets: [{ windows: [{ source: 'weekly', windowDurationMins: 10080, usedPercent: 2 }] }] })
  const before = sides(); const kids = row.children.length
  for (const body of [{ balances: [{ currency: 'CNY', amount: '12.34' }] }, { balances: [{ currency: 'CNY', amount: '0', exhausted: true }] }, { status: 'unsupported' as const }, { status: 'unavailable' as const, errorCode: 'refresh_on_request' }, { status: 'unavailable' as const, errorCode: 'usage_parse_failed' }] as Partial<AgentQuotaResponse>[]) {
    await reply(body)
    await wrapper!.get('[data-testid="companion-quota-toggle"]').trigger('click')
    expect(sides()).toEqual(before); expect(row.children.length).toBe(kids)
    expect(wrapper!.find('[data-testid="companion-quota"]').exists()).toBe(true) // C5：读不到时胶囊也不消失
    expect(wrapper!.get('.aqc').element.querySelector('[data-testid="companion-quota-pop"]')).toBeNull()
  }
  // C5：最后一轮是读不出格式（浮层已展开）：胶囊写「额度暂不可用」，弹层写专门原因
  expect(chipText()).toBe('额度暂不可用')
  expect(document.querySelector('[data-testid="companion-quota-pop"]')!.textContent).toContain('读不出这一版智能体的额度')
  // 判据 C3：Grok 没用 grok.com 账号登录——芯片写字（不留空白），浮层说怎么办，行结构不变。
  await reply({ status: 'not_logged_in', errorCode: 'grok_login_required' })
  expect(chipText()).toBe('额度无法获取')
  expect(document.querySelector('[data-testid="companion-quota-pop"]')!.textContent).toContain('用 grok.com 账号登录 Grok')
  expect(sides()).toEqual(before); expect(row.children.length).toBe(kids)
})

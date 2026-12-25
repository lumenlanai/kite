import { defineComponent, h } from 'vue'
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import DeliveryApp from './DeliveryApp.vue'
import { setLocale } from './i18n'
import { usePlace } from './place'
import type { DeliveryMilestone, DeliveryProduct, DeliveryRequirement, DeliverySession, DeliveryVersion } from './types'

const both = (s: string) => ({ zh: s, en: s })
const requirement = (id: string, met = false): DeliveryRequirement => ({ id, text: both(`要求 ${id}`), met })
const session = (id: string, covers: string[], over: Partial<DeliverySession> = {}): DeliverySession => ({
  id, title: both(id), agent: 'Agent', machine: both('mac'), role: 'dev', covers, state: 'running', minutes: 3, lines: [], ...over,
})
const version = (over: Partial<DeliveryVersion>): DeliveryVersion => ({
  version: 'v1.0.0', step: 'develop', requirements: [], sessions: [], todos: [], pulls: [], packages: [], files: [], items: [], fixes: [], history: [], ...over,
})

let page: VueWrapper
/** 从一个地址打开整个应用；返回应用请求去过的地址。 */
async function open(path: string, v: DeliveryVersion, items: DeliveryMilestone[] = [], back = vi.fn(async (_: object) => {})) {
  const navigate = vi.fn(async () => {})
  const product: DeliveryProduct = {
    id: 'kite', name: both('Kite'), milestoneProject: '', acceptanceProject: '', repo: '', branchPattern: '', candidatePattern: '', releasePattern: '', environmentUrl: '',
    versions: [v], journey: { items },
  }
  page = mount(defineComponent({
    setup() {
      const { place, go, swap, back: leave } = usePlace({ route: { path, query: {} }, navigate, back, onRoute: () => () => {} })
      return () => h(DeliveryApp, { products: [product], choices: { milestone: [], acceptance: [], repo: [] }, place: place.value, save: async () => '', onGo: go, onSwap: swap, onBack: leave })
    },
  }), { attachTo: document.body })
  await flushPromises()
  return navigate
}
const at = (id: string) => page.find(`[data-testid="${id}"]`)
const texts = (selector: string) => page.findAll(selector).map((x) => x.text())
afterEach(() => { page.unmount(); setLocale('zh') })

it('首页：每一步说对的那句话，给对的按钮', async () => {
  const written = [requirement('A1', true), requirement('A2')]
  const cases: [Partial<DeliveryVersion>, string, string][] = [
    [{ step: 'plan', hasMilestone: true }, '还没写要求', '让智能体来写'],
    [{ step: 'plan' }, '这一版还没有里程碑', '让智能体来写'],
    [{ step: 'develop', requirements: written, sessions: [session('s', ['A2'])] }, '1 个对话在做，还差 1 条要求', '看进展'],
    [{ step: 'develop', requirements: written, sessions: [session('接口', ['A2'], { state: 'waiting', reason: 'approval' })] }, '「接口」在等你批准', '去处理'],
    [{ step: 'confirm', requirements: written }, '等你确认验收方案', '去确认'],
    [{ step: 'blocked', requirements: written, n: 2 }, '有 2 条没通过，修好之前不能发布', '记进当前里程碑'],
    [{ step: 'passed', requirements: written }, '验收通过，可以发布', '发布'],
    [{ step: 'done', requirements: written, releasedAt: both('昨天') }, '已发布', '查看'],
  ]
  for (const [over, sentence, button] of cases) {
    await open('/kite', version(over))
    expect(at('delivery-home').text(), sentence).toContain(sentence)
    expect((at('delivery-main').exists() ? at('delivery-main') : at('home-look')).text(), sentence).toBe(button)
    // 已发布的版本没全达成时照实写
    if (over.step === 'done') expect(at('delivery-home').text()).toContain('1/2')
    page.unmount()
  }
  setLocale('en')
  await open('/kite', version({ step: 'plan', hasMilestone: true }))
  expect(at('home-todo').text()).toContain('No requirements yet')
})

it('要求：下一级编号算到最近的那条，编号只是开头相同的不算', async () => {
  const v = version({
    requirements: ['C3', 'C4', 'C4.1'].map((id) => requirement(id)),
    sessions: [session('甲', ['C3.1']), session('乙', ['C31']), session('丙', ['C4.1.2'])],
    files: [{ id: 'f', folder: both('报告'), name: '甲的报告.md', kind: 'text', size: '1 KB', at: both('今天'), covers: ['C3.1'] }],
    items: [{ id: 'i', title: both('甲的验收'), redline: false, status: 'passed', materials: 1, requirement: 'C3.2' }],
  })
  const back = vi.fn(async (_: object) => {})
  const navigate = await open('/kite/v1.0.0/reqs', v, [], back)
  const rows = page.findAll('[data-testid="k-table-row"]')
  expect(rows.map((r) => r.findAll('td').slice(1).map((c) => c.text()))).toEqual([
    ['甲', '1 个文件', '在做'],
    ['没对应到对话', '—', '没对应到对话'],
    ['丙', '—', '在做'],
  ])
  await rows[0].trigger('keydown', { key: 'Enter' })
  expect(navigate.mock.calls).toEqual([[{ path: '/kite/v1.0.0/reqs/C3', query: {}, replace: false }]])
  expect(texts('[data-testid="detail-session"] b')).toEqual(['甲'])
  expect(at('delivery-detail').text()).toContain('甲的报告.md')
  expect(at('delivery-detail').text()).toContain('甲的验收')
  // 返回交给云鸢，只说没有上一处时去哪里
  await at('layer-back').trigger('click')
  expect(back.mock.calls).toEqual([[{ path: '/kite/v1.0.0/reqs', query: {} }]])
  expect(navigate).toHaveBeenCalledTimes(1)
})

it('历程：按版本号排，修复版归主版本，只和有日期的上一版比天数', async () => {
  const released = (v: string, releasedAt?: string): DeliveryMilestone => ({ id: v, version: v, status: 'released', releasedAt })
  const items = [released('v0.10.0', '2026-03-01'), released('v0.2.0', '2026-01-30'), released('v0.1.1', '2026-02-10'), released('v0.3.0'), released('v0.1.0', '2026-01-10'), released('v0.11.0', '2026-03-02')]
  const now = version({ version: 'v0.12.0', requirements: [requirement('A1')] })
  await open('/kite', now, items)
  expect(texts('[data-testid="trail-stop"] > span:not(.dm)')).toEqual(['v0.1.0', 'v0.2.0', 'v0.3.0', 'v0.10.0', 'v0.11.0', 'v0.12.0'])
  const seen: Record<string, string[]> = {}
  for (const id of ['v0.1.0', 'v0.1.1', 'v0.2.0', 'v0.3.0', 'v0.10.0', 'v0.11.0']) {
    page.unmount()
    await open(`/kite/v0.12.0/journey/${id}`, now, items)
    expect(at('journey-stop').find('h4').text()).toBe(id)
    seen[id] = [...texts('.ds-facts span'), ...page.findAll('[data-testid="journey-fix"]').map((x) => x.attributes('aria-label')!.split('，')[0])]
  }
  expect(seen).toEqual({ 'v0.1.0': ['v0.1.1'], 'v0.1.1': ['v0.1.1'], 'v0.2.0': ['距上一版 20 天'], 'v0.3.0': [], 'v0.10.0': [], 'v0.11.0': ['距上一版 1 天'] })
  setLocale('en')
  await flushPromises()
  expect(texts('.ds-facts span')).toEqual(['1 day after the previous version'])
})

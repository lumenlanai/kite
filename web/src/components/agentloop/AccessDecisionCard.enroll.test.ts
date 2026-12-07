// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import type { DecisionView } from '../../wire/events'
import AccessDecisionCard from './AccessDecisionCard.vue'

// 电脑请求接入账号的卡：中英文各看四种状态（待同意 / 没批成可重试 / 已接入 / 已过期），不露文案键与内部字段。
const enroll = { hostname: 'studio-mini', os: 'darwin', platform: 'arm64', networkAddr: '203.0.113.24', expiresAt: new Date(Date.now() + 540_000).toISOString() }
const card = (cardStatus: string, over: Partial<DecisionView> = {}, extra: Record<string, unknown> = {}): DecisionView => ({
  id: `en_${cardStatus}`, kind: 'access', status: 'pending', question: '', asker: { kind: 'agent', name: '' },
  createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 540_000).toISOString(), machineId: '',
  access: { sub: 'enroll', sourceId: cardStatus, cardStatus, origin: { id: 's1', name: '接入工作室的 Mac', kind: 'session' }, target: { id: '', name: 'studio-mini', kind: 'machine' }, enroll: { ...enroll, ...extra } },
  ...over,
} as DecisionView)
// 对方报上来的名字被包进了方向隔离符（防冒充），比对时去掉。
const fact = (w: VueWrapper, id: string) => w.get(`[data-testid="${id}"]`).text().replace(/[\u2066-\u2069]/g, '')
const INTERNAL = /enroll\.|machine_quota_exceeded|sourceId|undefined|NaN|\[object|en_\w+/

beforeEach(() => { vi.useFakeTimers(); setActivePinia(createPinia()) })
afterEach(() => { vi.useRealTimers(); locale.value = 'zh' })

it('待同意、没批成可重试、已接入、已过期四种状态，中英文都说人话', async () => {
  const views: [string, DecisionView][] = [
    ['pending', card('pending')],
    ['retry', card('approving', {}, { code: 'machine_quota_exceeded' })],
    ['enrolled', card('enrolled', { status: 'answered' })],
    ['expired', card('expired', { status: 'expired' })],
  ]
  const text = (v: DecisionView) => {
    const w = mount(AccessDecisionCard, { props: { decision: v } })
    return { w, t: w.text(), buttons: w.findAll('.ac-foot button').map((b) => b.text()) }
  }
  const zh = Object.fromEntries(views.map(([k, v]) => [k, text(v)]))
  expect(zh.pending!.t).toContain('有一台电脑请求接入你的账号')
  expect(fact(zh.pending!.w, 'enroll-host')).toBe('studio-mini')
  expect(fact(zh.pending!.w, 'enroll-os')).toBe('darwin · arm64')
  expect(fact(zh.pending!.w, 'enroll-from')).toBe('接入工作室的 Mac')
  expect(zh.pending!.buttons).toEqual(['拒绝', '同意接入'])
  expect(zh.pending!.w.find('[data-testid="access-always"]').exists()).toBe(false)
  expect(zh.retry!.w.get('[data-testid="enroll-code"]').text()).toBe('可接入的电脑已达上限，增加名额后再试')
  expect(zh.retry!.buttons).toEqual(['拒绝', '重试'])
  expect(zh.enrolled!.w.get('[data-testid="access-outcome"]').text()).toBe('这台电脑已接入')
  expect(zh.enrolled!.buttons).toEqual(['知道了'])
  expect(zh.expired!.w.get('[data-testid="access-outcome"]').text()).toBe('请求已过期，这台电脑没有接入')
  for (const k of Object.keys(zh)) expect(zh[k]!.t).not.toMatch(INTERNAL)

  locale.value = 'en'
  await nextTick()
  const en = Object.fromEntries(views.map(([k, v]) => [k, text(v)]))
  expect(en.pending!.t).toContain('A computer is asking to join your account')
  expect(en.pending!.buttons).toEqual(['Reject', 'Allow'])
  expect(en.retry!.w.get('[data-testid="enroll-code"]').text()).toBe('You’ve reached your computer limit. Add more and try again')
  expect(en.retry!.buttons).toEqual(['Reject', 'Try again'])
  expect(en.enrolled!.w.get('[data-testid="access-outcome"]').text()).toBe('This computer is connected')
  expect(en.expired!.w.get('[data-testid="access-outcome"]').text()).toBe('This request expired. The computer was not connected')
  for (const k of Object.keys(en)) expect(en[k]!.t).not.toMatch(INTERNAL)
  expect(en.retry!.t).not.toMatch(/请求接入|同意接入|拒绝|重试/)
})

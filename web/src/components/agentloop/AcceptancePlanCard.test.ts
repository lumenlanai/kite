// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { installTestSession } from '../../test/auth.fixture'
import { useToasts } from '../../composables/useToast'
import { useDecisionsStore } from '../../stores/decisions'
import type { DecisionView } from '../../wire/events'

// 验收应用待确认的验收方案卡：只有本人在网页上能答；答复带上卡上看到的那一份（cardVersion + digest）与勾选的红线。
const api = vi.hoisted(() => ({ answerAcceptancePlanDecision: vi.fn(), listInbox: vi.fn() }))
vi.mock('../../api/decisions', async (orig) => ({ ...(await orig<typeof import('../../api/decisions')>()), ...api }))

function plan(digest: string, cardVersion: number, items: { id: string; statement: string; redline: boolean }[]): DecisionView {
  return {
    id: 'apc_pc_1', kind: 'acceptance_plan', status: 'pending', question: '', asker: { kind: 'agent', name: '' }, createdAt: new Date().toISOString(),
    expiresAt: new Date(Date.now() + 70 * 3_600_000).toISOString(),
    acceptancePlan: {
      confirmationId: 'pc_1', project: 'kite', projectName: '云鸢 Kite', version: 'v0.27.2', digest, cardVersion, round: 1,
      items: items.map((i) => ({ ...i, ownership: 'agent', verifyStage: 'pre_release' })),
    },
  }
}
const first = plan('dg_a', 3, [{ id: 'i1', statement: '派路缺关联项时被拦', redline: true }, { id: 'i2', statement: '交付落在已发布版本线上时被拦', redline: false }, { id: 'i3', statement: '结束时列出缺项', redline: true }])
const latest = plan('dg_b', 4, [{ id: 'i1', statement: '派路缺关联项时被拦', redline: false }, { id: 'i4', statement: '新增的一条验收项', redline: true }])

async function mountCard(d: DecisionView) {
  setActivePinia(createPinia())
  const store = useDecisionsStore()
  store.items = [d]
  const { default: DecisionCard } = await import('./DecisionCard.vue')
  return { store, w: mount(DecisionCard, { props: { decision: d } }) }
}

beforeEach(() => { locale.value = 'zh'; useToasts().items.value = [] })
afterEach(() => { vi.clearAllMocks() })

describe('验收方案卡', () => {
  it('逐条列出验收项与验法，答复带上卡上那一份的版本与勾选的红线', async () => {
    api.answerAcceptancePlanDecision.mockResolvedValue({ ...first, status: 'answered', answer: 'confirm' })
    const { w, store } = await mountCard({ ...first, webEntry: false })
    const session = installTestSession(true)
    await flushPromises()
    expect(w.findAll('.apc-btns button').map((b) => b.text())).toEqual(['重新登录后办理'])
    session.renew(false)
    await flushPromises()

    expect(w.find('[data-testid="apc-title"]').text()).toBe('确认验收方案 · 云鸢 Kite v0.27.2')
    expect(w.findAll('[data-testid="apc-statement"]').map((x) => x.text())).toEqual(['派路缺关联项时被拦', '交付落在已发布版本线上时被拦', '结束时列出缺项'])
    expect(w.find('[data-testid="apc-meta"]').text()).toBe('智能体 · 发布前')
    expect(w.find('[data-testid="apc-summary"]').text()).toBe('共 3 条 · 发布前 3 · 发布后 0 · 提议红线 2')
    const box = (id: string) => w.find<HTMLInputElement>(`[data-testid="apc-redline-${id}"]`)
    expect([box('i1'), box('i2'), box('i3')].map((b) => b.element.checked)).toEqual([true, false, true])

    await box('i1').setValue(false)
    await box('i2').setValue(true)
    expect(w.find('[data-testid="apc-summary"]').text()).toContain('提议红线 2')
    await w.find('[data-testid="apc-confirm"]').trigger('click')
    await flushPromises()

    expect(api.answerAcceptancePlanDecision).toHaveBeenCalledTimes(1)
    expect(api.answerAcceptancePlanDecision).toHaveBeenCalledWith('apc_pc_1', 'pc_1', { action: 'confirm', cardVersion: 3, digest: 'dg_a', redlines: ['i2', 'i3'] })
    // 答复落进仓储后，上层把最新的卡交回来
    await w.setProps({ decision: store.items.find((x) => x.id === 'apc_pc_1')! })
    expect(w.find('[data-testid="apc-note"]').text()).toBe('已按这份验')
    expect(w.text()).not.toMatch(/apc_|acceptance_plan|dg_a|pc_1/)
  })

  it('方案刚改过换成最新的并重拉，巡枝连不上说一句、按钮恢复可点', async () => {
    const { DecisionApiError } = await import('../../api/decisions')
    api.answerAcceptancePlanDecision
      .mockRejectedValueOnce(new DecisionApiError('acceptance_plan_changed', 409, '', latest))
      .mockRejectedValueOnce(new DecisionApiError('acceptance_plan_unavailable', 503))
    api.listInbox.mockResolvedValue({ decisions: [latest], viewsSupported: true, accessComplete: true, unavailableSources: [] })
    const { w, store } = await mountCard(first)

    await w.find('[data-testid="apc-confirm"]').trigger('click')
    await flushPromises()
    expect(api.listInbox).toHaveBeenCalled()
    expect(store.items[0].acceptancePlan?.digest).toBe('dg_b')
    await w.setProps({ decision: store.items[0] })
    expect(useToasts().items.value.map((x) => x.message)).toEqual(['方案刚改过，已换成最新的'])
    expect(w.find('[data-testid="apc-note"]').exists()).toBe(false)
    expect(w.findAll('[data-testid="apc-statement"]').map((x) => x.text())).toEqual(['派路缺关联项时被拦', '新增的一条验收项'])
    // 换了一份方案，红线按新方案里提议的重来。
    expect(w.findAll<HTMLInputElement>('input[type="checkbox"]').map((b) => b.element.checked)).toEqual([false, true])

    await w.find('[data-testid="apc-reject"]').trigger('click')
    await flushPromises()
    expect(api.answerAcceptancePlanDecision).toHaveBeenLastCalledWith('apc_pc_1', 'pc_1', { action: 'reject', cardVersion: 4, digest: 'dg_b', redlines: [] })
    expect(useToasts().items.value.map((x) => x.message)).toContain('验收应用暂时连不上，稍后再点，或去验收应用确认')
    expect(w.find('[data-testid="apc-note"]').exists()).toBe(false)
    expect(w.find<HTMLButtonElement>('[data-testid="apc-confirm"]').element.disabled).toBe(false)
    expect(w.find<HTMLButtonElement>('[data-testid="apc-reject"]').element.disabled).toBe(false)
  })
})

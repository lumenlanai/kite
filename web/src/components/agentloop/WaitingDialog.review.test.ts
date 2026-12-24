// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { ref } from 'vue'
import { locale } from '../../i18n'
import { useDecisionsStore } from '../../stores/decisions'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import type { DecisionView } from '../../wire/events'
import WaitingDialog from './WaitingDialog.vue'

let wrapper: VueWrapper | undefined
beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh' })
afterEach(() => { wrapper?.unmount(); wrapper = undefined; installPluginHooks([]); locale.value = 'zh'; document.body.innerHTML = ''; vi.restoreAllMocks() })

function view(id: string): DecisionView {
  return {
    id, kind: 'view', status: 'pending', question: '', asker: { kind: 'session', name: 'claude' },
    createdAt: id.endsWith('2') ? '2026-11-12T01:59:00Z' : '2026-11-12T02:00:00Z',
    view: { machineId: 'm1', machineLabel: '开发机', agent: 'claude', port: 5391, path: '/', title: id, revision: 1,
      note: '调试页预览', reviewFocus: { items: [{ text: '这一轮请重点看 1、2' }] } },
  } as DecisionView
}

async function open(cards: DecisionView[], down = false) {
  const store = useDecisionsStore()
  store.loaded = true
  vi.spyOn(store, 'reportShown').mockReturnValue(true)
  for (const card of cards) store.applyUpdate(card)
  store.unavailableSources = down ? ['flicker'] : []
  useRouteDialogsStore().open('waiting')
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', name: 'home', component: { template: '<div />' } }] })
  await router.push('/')
  await router.isReady()
  wrapper = mount(WaitingDialog, { attachTo: document.body, global: { plugins: [router], stubs: { Teleport: true } } })
  return wrapper
}

for (const lang of ['zh', 'en'] as const) {
  for (const [name, count, down] of [['single', 1, false], ['multiple', 2, false], ['unreachable', 1, true]] as const) {
    it(`${lang}/${name}: keeps the original heading, count and close while omitting banners`, async () => {
      locale.value = lang
      const w = await open(Array.from({ length: count }, (_, i) => view(`vw_${i + 1}`)), down)
      expect(w.get('.wd-title').text()).toContain(lang === 'zh' ? '想请你看一眼' : 'Pages to look at')
      expect(w.get('[data-testid="waiting-deck-position"]').text()).toBe(lang === 'zh' ? `第 1 张，共 ${count} 张` : `1 of ${count}`)
      expect(w.find('[data-testid="waiting-dialog-close"]').exists()).toBe(true)
      expect(w.find('.wd-note').exists()).toBe(false)
      expect(w.find('[data-testid="plans-unavailable"]').exists()).toBe(false)
      expect(w.find('[data-testid="view-ask-card"]').exists()).toBe(true)
      expect(w.get('[data-testid="view-card-note"]').text()).toBe('调试页预览')
      expect(w.get('[data-testid="view-card-focus"]').text()).toContain('这一轮请重点看 1、2')
      expect(w.get('[data-testid="view-ask-open"]').text()).toBe(lang === 'zh' ? '打开' : 'Open')
      if (count > 1) {
        await w.get('[data-testid="waiting-deck-next"]').trigger('click')
        expect(w.get('[data-testid="view-ask-card"]').attributes('data-view-id')).toBe('vw_2')
        expect(w.get('[data-testid="waiting-deck-position"]').text()).toBe(lang === 'zh' ? '第 2 张，共 2 张' : '2 of 2')
        await w.get('[data-testid="waiting-deck-prev"]').trigger('click')
        expect(w.get('[data-testid="view-ask-card"]').attributes('data-view-id')).toBe('vw_1')
      }
      await w.get('[data-testid="waiting-dialog-close"]').trigger('click')
      expect(useRouteDialogsStore().active).toBe(null)
    })
  }
}

it('keeps the existing decision heading when paging from a decision to a page card and back', async () => {
  const w = await open([{ id: 'dc_1', kind: 'ask', status: 'pending', question: '继续吗？', options: ['继续'], asker: { kind: 'agent', name: 'claude' }, createdAt: '2026-11-12T02:00:00Z' }, view('vw_1')])
  expect(w.find('.wd-head').exists()).toBe(true)
  await w.get('[data-testid="waiting-deck-next"]').trigger('click')
  expect(w.find('.wd-head').exists()).toBe(true)
  await w.get('[data-testid="waiting-deck-prev"]').trigger('click')
  expect(w.find('.wd-head').exists()).toBe(true)
})

it('opens with title focus inside the dialog without enabling a visible focus ring; keyboard navigation enables it', async () => {
  const w = await open([view('vw_1')])
  const title = w.get('.vc-title')
  ;(title.element as HTMLElement).focus()
  expect(document.activeElement).toBe(title.element)
  expect(w.get('dialog').classes()).not.toContain('wd-keyboard')
  await title.trigger('keydown', { key: 'Tab' })
  expect(w.get('dialog').classes()).toContain('wd-keyboard')
  await title.trigger('pointerdown')
  expect(w.get('dialog').classes()).not.toContain('wd-keyboard')
})

it('lets the edition fold several cards into one: only the deck shrinks, the waiting count stays, and unfolding stays on the same card', async () => {
  const folded = ref(true)
  installPluginHooks([{ id: 'fold', decisions: { useDeck: () => (cards) => (folded.value ? cards.filter((d) => d.id !== 'dc_2' && d.id !== 'dc_3') : cards) } }])
  const w = await open([1, 2, 3, 4].map((n) => ({ id: `dc_${n}`, kind: 'ask', status: 'pending', question: `第 ${n} 件`, asker: { kind: 'agent', name: 'claude' }, createdAt: `2026-11-12T02:0${n}:00Z` })))
  const top = () => [w.get('[data-decision-id]').attributes('data-decision-id'), w.get('[data-testid="waiting-deck-position"]').text()]
  expect(top()).toEqual(['dc_1', '第 1 张，共 2 张'])
  expect(w.findAll('.wd-back')).toHaveLength(1)
  expect(useDecisionsStore().count).toBe(4)
  await w.get('[data-testid="waiting-deck-next"]').trigger('click')
  expect(top()).toEqual(['dc_4', '第 2 张，共 2 张'])
  folded.value = false
  await flushPromises()
  expect(top()).toEqual(['dc_4', '第 4 张，共 4 张'])
})

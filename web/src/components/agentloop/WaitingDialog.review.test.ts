// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { effectScope, ref, watch } from 'vue'
import { config } from '../../api/config'
import * as decisionsApi from '../../api/decisions'
import { locale } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import { useInboxCount } from '../../composables/useWaitingCount'
import { useDecisionsStore } from '../../stores/decisions'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { installTestAuth } from '../../test/auth.fixture'
import type { DecisionView } from '../../wire/events'
import WaitingDialog from './WaitingDialog.vue'

let wrapper: VueWrapper | undefined
const wasMock = config.mock
beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh' })
afterEach(() => { wrapper?.unmount(); wrapper = undefined; installPluginHooks([]); config.mock = wasMock; locale.value = 'zh'; document.body.innerHTML = ''; vi.restoreAllMocks(); vi.unstubAllGlobals() })

function view(id: string): DecisionView {
  return {
    id, kind: 'view', status: 'pending', question: '', asker: { kind: 'session', name: 'claude' },
    createdAt: id.endsWith('2') ? '2026-11-12T01:59:00Z' : '2026-11-12T02:00:00Z',
    view: { machineId: 'm1', machineLabel: '开发机', agent: 'claude', port: 5391, path: '/', title: id, revision: 1,
      note: '调试页预览', reviewFocus: { items: [{ text: '这一轮请重点看 1、2' }] } },
  } as DecisionView
}

async function open(cards: DecisionView[], down = false, live = false) {
  const store = useDecisionsStore()
  store.loaded = true
  if (!live) vi.spyOn(store, 'load').mockResolvedValue(undefined)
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

it('follows what happened elsewhere while it was closed or open: a handled card leaves, a new one appears, the badge and the deck agree', async () => {
  installTestAuth()
  config.mock = false
  const ask = (n: number) => ({ id: `dc_${n}`, kind: 'ask', status: 'pending', question: `第 ${n} 件`, asker: { kind: 'agent', name: 'claude' }, createdAt: `2026-11-12T02:0${n}:00Z` }) as DecisionView
  let server = [ask(2), ask(3)]
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ decisions: server, kinds: ['ask', 'view'] }))))
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    const w = await open([ask(1), ask(2)], false, true)
    const waiting = effectScope().run(() => useInboxCount())!
    const seen = () => [useDecisionsStore().deckCards.map((d) => d.id), waiting.value, w.get('[data-testid="waiting-deck-position"]').text().split('共')[1]]
    await vi.waitFor(() => expect(seen()).toEqual([['dc_2', 'dc_3'], 2, ' 2 张']))
    server = [ask(3), ask(4), ask(5)]
    vi.advanceTimersByTime(10_000)
    await vi.waitFor(() => expect(seen()).toEqual([['dc_3', 'dc_4', 'dc_5'], 3, ' 3 张']))
  } finally { vi.useRealTimers() }
})

it('keeps a quote answered here in the deck until it is acknowledged, whichever of the reply and the closing frame lands first', async () => {
  installTestAuth()
  config.mock = false
  let reply!: (r: Response) => void
  vi.stubGlobal('fetch', vi.fn((_url: string, init?: RequestInit) => init?.method === 'POST' ? new Promise<Response>((done) => (reply = done)) : Promise.resolve(new Response(JSON.stringify({ decisions: [ask], kinds: ['ask', 'view'] })))))
  const at = { status: 'pending' as const, question: '', asker: { kind: 'agent' as const, name: 'a' } }
  const quote = { id: 'q1', kind: 'media_quote', createdAt: '2026-11-12T02:01:00Z', ...at, mediaQuote: { quoteId: 'm1', requestDigest: 'd1' } } as DecisionView
  const confirm = { id: 'q2', kind: 'create_confirm', createdAt: '2026-11-12T02:02:00Z', ...at, createConfirm: { ref: 'r2', cardVersion: 1, digest: 'd2', expiresAt: '' } } as DecisionView
  const ask = { id: 'q3', kind: 'ask', createdAt: '2026-11-12T02:03:00Z', ...at } as DecisionView
  for (const [card, answer] of [[quote, 'answerMediaQuote'], [confirm, 'answerCreateConfirm']] as const) {
    for (const order of ['frame-reply', 'reply-frame', 'frame-lost']) {
      setActivePinia(createPinia())
      const w = await open([card, ask])
      const store = useDecisionsStore()
      const decks: string[] = []
      watch(() => store.deckCards.map((d) => d.id).join(), (ids) => decks.push(ids), { flush: 'sync' })
      const sent = store[answer](card.id, 'reject' as never)
      await flushPromises()
      for (const step of order.split('-')) {
        if (step === 'frame') store.applyUpdate({ ...card, status: 'answered', answer: 'rejected' })
        else reply(new Response(JSON.stringify(step === 'lost' ? { error: 'x' } : { result: 'rejected' }), { status: step === 'lost' ? 503 : 200 }))
        await flushPromises()
      }
      await sent
      expect([decks, store.items.find((d) => d.id === card.id)?.status, w.get('[data-testid="waiting-deck-position"]').text()]).toEqual([[], 'answered', '第 1 张，共 2 张'])
      store.acknowledge(card.id)
      expect(decks).toEqual(['q3'])
      w.unmount()
    }
    setActivePinia(createPinia())
    await open([card, ask])
    useDecisionsStore().applyUpdate({ ...card, status: 'answered' })
    expect(useDecisionsStore().deckCards.map((d) => d.id)).toEqual(['q3'])
    wrapper!.unmount()
  }
  wrapper = undefined
})

for (const [lang, named, unnamed] of [['zh', '已答复，运维 会收到。', '已答复，应用 会收到。'], ['en', 'Answer sent to 运维.', 'Answer sent to An app.']] as const) {
  it(`${lang}: names the app, not an agent, after answering a card raised by an app`, async () => {
    locale.value = lang
    const { items } = useToasts()
    vi.spyOn(decisionsApi, 'answerDecision').mockResolvedValue(null)
    for (const [title, want] of [['运维', named], ['', unnamed]] as const) {
      const id = `ap_${title || 'none'}`
      const w = await open([{ id, kind: 'ask', status: 'pending', question: 'q', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'], asker: { kind: 'agent', name: '' }, createdAt: '2026-12-30T00:00:00Z',
        approval: { kind: 'app_action', variant: 'container_stop', actionId: '', running: 0, max: 0, app: { title, thirdParty: true } } } as DecisionView])
      await w.get('[data-testid="decision-approve"]').trigger('click')
      await flushPromises()
      expect(items.value.map((x) => x.message)).toContain(want)
      w.unmount()
      for (const x of [...items.value]) dismissToast(x.id)
    }
  })
}

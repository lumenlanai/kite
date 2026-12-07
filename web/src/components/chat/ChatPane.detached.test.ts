// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { convKey, useConvStore } from '../../stores/conv'
import { useDeliveriesStore } from '../../stores/deliveries'
import { useSessionStore } from '../../stores/session'
import { useUiModeStore } from '../../stores/uiMode'
import type { DeliveryRecord } from '../../util/deliveryModel'
import type { ConvItem, Frame } from '../../wire/events'
import type { Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'

// 对话和终端对不上了（会话 syncState=paused，或旧版电脑的 conversation_detached）：对话页顶部中性提示条 + 「重新载入」；在途消息不再写「未读」。
const STUBS = {
  ChatComposer: { name: 'ChatComposer', props: ['blocked', 'modelValue'], emits: ['send', 'update:modelValue'], template: '<div data-testid="stub-composer" />' },
  ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true,
}
const session = { id: 's1', machineId: 'm1', agent: 'codex', vendor: 'codex', kind: 'agent', tui: true, running: true } as unknown as Session
const user: ConvItem = { id: 'u1', seq: 1, kind: 'user', text: 'hi' } as ConvItem
const SYNC_ZH = '这里暂停更新了：分不清终端里正在进行的是哪个对话。可以重新载入这个对话再看看。'
const SYNC_EN = "Updates here are paused: we can't tell which conversation the terminal is on. You can reload this conversation and check again."

function seed(items: ConvItem[] = []) {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items, epoch: 'e1', rev: 0, lastSeq: items.length, live: null, olderSeq: 0,
    support: { vendor: 'codex', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
const sending = (): DeliveryRecord => ({
  sessionId: 's1', deliveryId: 'd1', text: '你好', source: 'web', state: 'inflight', outcome: 'waiting', reason: '', attempts: 0,
  createdAt: new Date().toISOString(), updatedAt: new Date().toISOString(),
}) as DeliveryRecord
const detach = () => useSessionStore().applyEvent({ type: 'session.error', payload: { sessionId: 's1', code: 'conversation_detached', message: 'x' } } as Frame)
const paused = { ...session, syncState: 'paused' } as unknown as Session
const mountPane = (s: Session = session) => mount(ChatPane, { props: { session: s }, global: { stubs: STUBS } })
const bubbleState = (w: ReturnType<typeof mountPane>) => w.find('[data-testid="chat-user-delivery"]').text()

beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh' })
afterEach(() => { vi.restoreAllMocks(); locale.value = 'zh' })

describe('对话和终端对不上了：对话页', () => {
  it('会话快照带 syncState=paused：显示中性提示条与「重新载入」，不露码、不冒全局红横幅；没暂停就没有', async () => {
    seed([user])
    const off = mountPane()
    await nextTick()
    expect(off.find('[data-testid="chat-sync"]').exists()).toBe(false)
    const w = mountPane(paused)
    await nextTick()
    const bar = w.get('[data-testid="chat-sync"]')
    expect(bar.text()).toContain(SYNC_ZH)
    expect(bar.text()).toContain('重新载入')
    expect(bar.text()).not.toMatch(/conversation_detached|syncState|paused/)
    expect(w.find('[data-testid="chat-detached"]').exists()).toBe(false)
    expect(useSessionStore().globalError).toBe('')
    // 历史回放里的旧码不算
    const h = mountPane()
    useSessionStore().applyEvent({ type: 'session.error', payload: { sessionId: 's1', code: 'conversation_detached', message: 'x' } } as Frame, true)
    await nextTick()
    expect(h.find('[data-testid="chat-sync"]').exists()).toBe(false)
  })

  it('旧版电脑上报 conversation_detached（实时帧）也出同一条提示；英文界面说英文', async () => {
    locale.value = 'en'
    seed([user])
    const w = mountPane()
    detach()
    await nextTick()
    const text = w.get('[data-testid="chat-sync"]').text()
    expect(text).toContain(SYNC_EN)
    expect(text).not.toMatch(/[一-鿿]|conversation_detached/)
  })

  it('在途的消息不再写「未读」，改说没能确认；没暂停时照常写未读', async () => {
    seed([user])
    useDeliveriesStore().list('s1').push(sending())
    const w = mountPane()
    await nextTick()
    expect(bubbleState(w)).toContain('未读')
    detach()
    await nextTick()
    expect(bubbleState(w)).not.toContain('未读')
    expect(bubbleState(w)).toContain('没确认')
  })

  it('会话重新启动（session.started）后提示消失', async () => {
    seed([user])
    const w = mountPane()
    detach()
    await nextTick()
    expect(w.find('[data-testid="chat-sync"]').exists()).toBe(true)
    useSessionStore().applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    await nextTick()
    expect(w.find('[data-testid="chat-sync"]').exists()).toBe(false)
  })

  it('实时旧码：点「重新载入」→ 对话与送达各重读一次、提示撤掉；连点只调一次', async () => {
    seed([user])
    const reload = vi.spyOn(useConvStore(), 'reload').mockResolvedValue('ok')
    const load = vi.spyOn(useDeliveriesStore(), 'load').mockResolvedValue(undefined as never)
    const w = mountPane()
    detach()
    await nextTick()
    const loaded = load.mock.calls.length // 挂载时对话页自己也读一次送达
    const btn = w.get('[data-testid="chat-sync-reload"]')
    await btn.trigger('click')
    await btn.trigger('click')
    await flushPromises()
    expect(reload).toHaveBeenCalledTimes(1)
    expect(load).toHaveBeenCalledTimes(loaded + 1)
    expect(useSessionStore().legacyDetachedOf('s1')).toBe(false)
    expect(w.find('[data-testid="chat-sync"]').exists()).toBe(false)
  })

  it('快照仍是 paused：重载成功给第二步「换成极客模式」；重载失败补一句并两个按钮都在；全程无红 toast', async () => {
    seed([user])
    const reload = vi.spyOn(useConvStore(), 'reload').mockResolvedValue('failed')
    vi.spyOn(useDeliveriesStore(), 'load').mockResolvedValue(undefined as never)
    const w = mountPane(paused)
    await nextTick()
    expect(w.find('[data-testid="chat-sync-geek"]').exists()).toBe(false)
    await w.get('[data-testid="chat-sync-reload"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-testid="chat-sync-failed"]').text()).toContain('没能重新载入')
    expect(w.get('[data-testid="chat-sync-reload"]').attributes('disabled')).toBeUndefined()
    expect(w.find('[data-testid="chat-sync-geek"]').exists()).toBe(true)
    reload.mockResolvedValue('ok')
    await w.get('[data-testid="chat-sync-reload"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-testid="chat-sync-text"]').text()).toContain('还是分不清')
    expect(w.find('[data-testid="chat-sync-failed"]').exists()).toBe(false)
    expect(w.find('[data-testid="chat-sync-geek"]').exists()).toBe(true)
    expect(w.find('[data-testid="chat-sync-reload"]').exists()).toBe(true)
    expect(document.body.textContent).not.toContain('没有保存成功')
  })

  it('换成极客模式没保存成功：出一句可重试的中性提示，没有红 toast；重试成功后提示撤掉', async () => {
    seed([user])
    const store = useUiModeStore()
    let fail = true
    let release: () => void = () => {}
    const choose = vi.spyOn(store, 'choose').mockImplementation(async () => {
      store.saveError = fail ? 'failed' : ''
      await new Promise<void>((r) => { release = r })
      return !fail
    })
    const w = mountPane()
    await nextTick()
    w.findComponent({ name: 'ChatView' }).vm.$emit('geek')
    await nextTick()
    release()
    await flushPromises()
    expect(w.get('[data-testid="chat-mode-note"]').text()).toContain('没有保存成功，请重试。')
    fail = false
    w.findComponent({ name: 'ChatView' }).vm.$emit('geek')
    await nextTick()
    release()
    await flushPromises()
    expect(choose).toHaveBeenCalledTimes(2)
    expect(w.find('[data-testid="chat-mode-note"]').exists()).toBe(false)
  })
})

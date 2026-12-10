// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installFakeLayout } from '../../test/fakeLayout'
import { locale } from '../../i18n'
import { convKey, useConvStore } from '../../stores/conv'
import type { SessionDelivery } from '../../api/session'
import { chatStagedMessages } from '../../i18n/chatStaged'
import { dismissToast, useToasts } from '../../composables/useToast'
import { useStagedStore } from '../../stores/staged'
import { useDeliveriesStore } from '../../stores/deliveries'
import type { ConvItem, StagedList } from '../../wire/events'
import type { Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'

// 进了智能体自己排队的消息（送达回执 written/native_queued）与钩子待取的消息（waiting_tool）：气泡都只说「未读」；
// 这两种消息才有强制送达：一次点击只发一个请求、带一个幂等键，两种并存时只挂最新那条；
// 发出之后界面不自己推进状态，气泡照旧「未读」直到服务端推来已读；服务端拒绝时用浮层提示，气泡与它下面那一行原地不动。
// 撤回（用户 2026-11-07 定）：排队里的全部退回待发送——一个按钮、挂在最后一条上，一次点击恰好一个请求，话不放回输入框；没成时如实说仍在排队。
const listMessages = vi.fn()
const forceQueue = vi.fn()
const sendMessage = vi.fn()
const postStaged = vi.fn()
const cancelMessage = vi.fn()
vi.mock('../../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../../api/convApi')>()),
  listMessages: (...a: unknown[]) => listMessages(...a),
  forceQueue: (...a: unknown[]) => forceQueue(...a),
  sendMessage: (...a: unknown[]) => sendMessage(...a),
  cancelMessage: (...a: unknown[]) => cancelMessage(...a),
  getDraft: async () => ({ text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }),
  putDraft: async (_s: string, d: { text: string }) => ({ text: d.text, rev: 1, deliveryId: '', clientId: '', updatedAt: '' }),
}))

vi.mock('../../api/stagedApi', async (orig) => ({
  ...(await orig<typeof import('../../api/stagedApi')>()),
  getStaged: async () => ({ ok: false, reason: 'unavailable' }),
  postStaged: (...a: unknown[]) => postStaged(...a),
}))

const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const session = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session
const items: ConvItem[] = [
  { id: 't1', seq: 1, kind: 'turn', state: 'running', startedAt: Date.now() - 60_000 },
  { id: 'u1', seq: 2, kind: 'user', turn: 't1', text: '跑一遍完整测试', source: 'kite', sender: { kind: 'user' } },
]
const queued = (deliveryId: string, text: string, ago: number, over: Partial<SessionDelivery> = {}): SessionDelivery => {
  const at = new Date(Date.now() - ago).toISOString()
  return { sessionId: 's1', deliveryId, text, source: 'web', state: 'done', outcome: 'written', reason: 'native_queued', queuedUntil: 'tool', attempts: 1, createdAt: at, updatedAt: at, ...over } as SessionDelivery
}

let layout: ReturnType<typeof installFakeLayout> | null = null
let w: VueWrapper
const idleItems: ConvItem[] = [{ id: 't0', seq: 1, kind: 'turn', state: 'done', startedAt: Date.now() - 90_000, endedAt: Date.now() - 60_000 }]
function seed(queue?: { count: number }, its: ConvItem[] = items) {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items: its, epoch: 'e1', rev: 0, lastSeq: 2, live: { turnId: 't1', actions: [], ...(queue ? { queue } : {}) }, olderSeq: 0,
    support: { vendor: 'claude-code', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
async function mountPane(activeSession = session, stubs = STUBS) {
  w = mount(ChatPane, { props: { session: activeSession }, global: { stubs }, attachTo: document.body })
  await flushPromises()
  await vi.advanceTimersByTimeAsync(0)
  await flushPromises()
}
const states = () => w.findAll('[data-testid="chat-user-delivery"]').map((x) => x.text())
const forceBtn = () => w.find('[data-testid="chat-user-force"]')
const withdrawBtn = () => w.find('[data-testid="chat-user-queue-withdraw"]')
const toasts = () => useToasts().items.value.map((x) => x.message)
const clearToasts = () => useToasts().items.value.slice().forEach((x) => dismissToast(x.id))

beforeEach(() => {
  vi.useFakeTimers()
  layout = installFakeLayout({ height: 600, width: 1280, gutterWidth: 200, rowHeight: () => 40 })
  setActivePinia(createPinia())
  locale.value = 'zh'
  listMessages.mockReset()
  forceQueue.mockReset()
  sendMessage.mockReset()
  postStaged.mockReset()
  cancelMessage.mockReset()
  clearToasts()
})
afterEach(() => {
  w?.unmount()
  layout?.restore()
  layout = null
  vi.useRealTimers()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('原生排队中的消息', () => {
  it('进了原生排队的消息都显示未读，撤回只有整组的一个', async () => {
    seed({ count: 2 })
    listMessages.mockResolvedValue({ items: [queued('d1', '先别跑测试', 5000), queued('d2', '看一下日志', 3000, { queuedUntil: 'turn_end' })], pendingDeliveryCount: 0 })
    await mountPane()
    expect(states()[0]).toBe('未读')
    expect(states()[1]!.startsWith('未读')).toBe(true)
    // 逐条的撤回没有：Claude 只能整体弹回排队。整组撤回一个按钮，挂在最后一条上。
    expect(w.find('[data-testid="chat-user-withdraw"]').exists()).toBe(false)
    expect(w.findAll('[data-testid="chat-user-queue-withdraw"]')).toHaveLength(1)
    expect(withdrawBtn().text()).toBe('全部撤回到待发送')
    // 强制送达挂在未读的最后一条上：一个按钮，说明是「让智能体马上处理这条消息」。
    expect(w.findAll('[data-testid="chat-user-force"]')).toHaveLength(1)
    expect(forceBtn().text()).toBe('强制送达')
    expect(w.text()).toContain('让智能体马上处理这条消息')
  })

  it('代管队列没有终端计数时也能单条撤回', async () => {
    seed()
    const first = queued('managed-a', '退回这条', 5000, { queuedUntil: 'turn_end' })
    const second = queued('managed-b', '保留这条', 3000, { queuedUntil: 'turn_end' })
    listMessages.mockResolvedValue({ items: [first, second], pendingDeliveryCount: 0 })
    cancelMessage.mockImplementation(async () => {
      listMessages.mockResolvedValue({ items: [
        { ...first, state: 'failed', outcome: 'failed', reason: 'withdrawn' }, second,
      ], pendingDeliveryCount: 0 })
      return {}
    })
    useStagedStore().apply({ sessionId: 's1', rev: 1, mode: 'auto', max: 10, busy: true,
      sendNow: true, sendNowMode: 'turn_end', items: [] })
    await mountPane({ ...session, agent: 'deepseek-harness', vendor: 'deepseek-harness' })
    const buttons = w.findAll('[data-testid="chat-user-queue-withdraw"]')
    expect(buttons).toHaveLength(2)
    expect(buttons.every((button) => button.text() === '撤回到待发送')).toBe(true)
    expect(buttons[0]!.attributes('title')).toBe('撤回到待发送')
    expect(forceBtn().element.closest('[data-testid="chat-user"]')?.textContent).toContain('退回这条')
    await buttons[0]!.trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(cancelMessage.mock.calls).toEqual([['s1', 'managed-a']])
    expect(w.text()).not.toContain('退回这条')
    expect(w.text()).toContain('保留这条')
    expect((w.get('[data-testid="chat-composer-input"]').element as HTMLTextAreaElement).value).toBe('')
  })

  it('撤回把排队里的全部退回待发送，不放回输入框；没成时如实说仍在排队', async () => {
    seed({ count: 2 })
    listMessages.mockResolvedValue({ items: [queued('d1', '先别跑测试', 5000), queued('d2', '看一下日志', 3000)], pendingDeliveryCount: 0 })
    let answer: (v: { returnedToStaged: number }) => void = () => {}
    cancelMessage.mockReturnValue(new Promise((r) => { answer = r }))
    await mountPane()
    await withdrawBtn().trigger('click')
    expect(withdrawBtn().text()).toBe('正在撤回…')
    // 撤回后服务端读回的形态：两条都结案为已撤回（relay 写 failed/withdrawn）。
    const withdrawn = { state: 'failed', outcome: 'failed', reason: 'withdrawn' } as Partial<SessionDelivery>
    listMessages.mockResolvedValue({ items: [queued('d1', '先别跑测试', 5000, withdrawn), queued('d2', '看一下日志', 3000, withdrawn)], pendingDeliveryCount: 0 })
    answer({ returnedToStaged: 2 })
    await flushPromises()
    expect(cancelMessage).toHaveBeenCalledTimes(1)
    expect(cancelMessage.mock.calls[0]).toEqual(['s1', 'd2'])
    // 话已经回到待发送：对话里不再画这两条，更不能说成「没送到」（之前那条已读的照常显示）。
    expect(w.text()).not.toContain('先别跑测试')
    expect(w.text()).not.toContain('看一下日志')
    expect(states().filter((s) => s.includes('没送到') || s.includes('未读'))).toEqual([])
    expect(forceQueue).not.toHaveBeenCalled()
    expect((w.get('[data-testid="chat-composer-input"]').element as HTMLTextAreaElement).value).toBe('')
    expect(toasts()).toEqual([])

    // 另一例：终端输入框里有字，服务端回 409 withdraw_input_busy——排队留在原处，按码说人话，界面上不出现码。
    w.unmount()
    setActivePinia(createPinia())
    seed({ count: 2 })
    cancelMessage.mockReset()
    listMessages.mockResolvedValue({ items: [queued('d1', '先别跑测试', 5000), queued('d2', '看一下日志', 3000)], pendingDeliveryCount: 0 })
    const { QueueWithdrawRefusedError } = await import('../../api/convApi')
    cancelMessage.mockRejectedValue(new QueueWithdrawRefusedError('withdraw_input_busy'))
    await mountPane()
    await withdrawBtn().trigger('click')
    await flushPromises()
    expect(cancelMessage).toHaveBeenCalledTimes(1)
    expect(toasts()).toEqual(['终端输入框里有没发出的文字，处理完再撤回。']) // 浮层提示，气泡下面不另起一行
    expect(w.find('[data-testid="chat-user-force-note"]').exists()).toBe(false)
    expect(states()[0]).toBe('未读')
    expect(withdrawBtn().attributes('disabled')).toBeUndefined()
    expect(w.text()).not.toContain('withdraw_input_busy')
  })

  it('强制送达只发一个请求、带一个幂等键；发出后气泡照旧未读，拒绝时浮层说明、气泡原地不动；钩子待取的消息同样有强制送达', async () => {
    seed({ count: 2 })
    listMessages.mockResolvedValue({ items: [queued('d1', '先别跑测试', 5000), queued('d2', '看一下日志', 3000)], pendingDeliveryCount: 0 })
    let answer: (v: { ok: true }) => void = () => {}
    forceQueue.mockReturnValue(new Promise((r) => { answer = r }))
    await mountPane()
    await forceBtn().trigger('click')
    expect(forceQueue).toHaveBeenCalledTimes(1)
    expect(forceQueue.mock.calls[0]![0]).toBe('s1')
    expect(typeof forceQueue.mock.calls[0]![1]).toBe('string')
    expect(forceQueue.mock.calls[0]![1]).not.toBe('')
    expect(forceBtn().text()).toBe('正在强制送达…')
    expect(forceBtn().attributes('disabled')).toBeDefined()
    // 请求在路上时再点不会再发请求。
    await forceBtn().trigger('click')
    expect(forceQueue).toHaveBeenCalledTimes(1)
    answer({ ok: true })
    await flushPromises()
    // 界面不自己假设这一轮已停：没有服务端推来的状态，气泡仍是未读，两条都还在，按钮恢复。
    expect(states()[0]).toBe('未读')
    expect(states()).toHaveLength(2)
    expect(forceBtn().text()).toBe('强制送达')
    expect(forceBtn().attributes('disabled')).toBeUndefined()
    expect(toasts()).toEqual([])
    expect(cancelMessage).not.toHaveBeenCalled()

    // 另一例：电脑不在线——排队仍在原处，按码说人话，界面上不出现码。
    w.unmount()
    setActivePinia(createPinia())
    seed({ count: 2 })
    forceQueue.mockReset()
    forceQueue.mockResolvedValue({ ok: false, code: 'machine_offline' })
    await mountPane()
    const before = w.html()
    await forceBtn().trigger('click')
    await flushPromises()
    expect(toasts()).toEqual(['电脑不在线，消息仍在排队。'])
    expect(w.html()).toBe(before) // 提示前后，气泡与它下面那一行的结构、位置都不变
    expect(states()[0]).toBe('未读')
    expect(forceBtn().attributes('disabled')).toBeUndefined()
    expect(w.text()).not.toContain('machine_offline')

    clearToasts()
    forceQueue.mockResolvedValue({ ok: false, code: 'claude_send_now_upgrade_required' })
    await forceBtn().trigger('click')
    await flushPromises()
    expect(toasts()).toEqual(['请把 Claude Code 升级到 2.1.275 版或以上后再试。'])
    expect(states()[0]).toBe('未读')

    // 终端排队里已经没有了（刚好送达）：不提示。
    clearToasts()
    forceQueue.mockReset()
    forceQueue.mockResolvedValue({ ok: false, code: 'nothing_queued' })
    await forceBtn().trigger('click')
    await flushPromises()
    expect(toasts()).toEqual([])
    expect(w.text()).not.toContain('nothing_queued')

    // 钩子待取的消息（unread + waiting_tool，原因经送达记录进来）也有强制送达；与排队里的并存时只挂最新那条，撤回排队仍只挂排队里的最后一条。
    w.unmount()
    setActivePinia(createPinia())
    seed({ count: 2 })
    listMessages.mockResolvedValue({ items: [queued('d1', '先别跑测试', 5000), queued('d2', '看一下日志', 3000), queued('d3', '钩子那条', 1000, { state: 'inflight', outcome: 'waiting', reason: 'waiting_tool', queuedUntil: undefined })], pendingDeliveryCount: 0 })
    forceQueue.mockReset()
    forceQueue.mockResolvedValue({ ok: true })
    await mountPane()
    const bubbleOf = (text: string) => w.findAll('[data-testid="chat-user"]').find((b) => b.text().includes(text))!
    expect(w.findAll('[data-testid="chat-user-force"]')).toHaveLength(1)
    expect(bubbleOf('钩子那条').find('[data-testid="chat-user-force"]').exists()).toBe(true)
    expect(bubbleOf('钩子那条').get('[data-testid="chat-user-delivery"]').text()).toContain('未读')
    expect(bubbleOf('看一下日志').find('[data-testid="chat-user-queue-withdraw"]').exists()).toBe(true)
    await forceBtn().trigger('click')
    await flushPromises()
    expect(forceQueue).toHaveBeenCalledTimes(1)

    w.unmount()
    setActivePinia(createPinia())
    // Claude 在同一轮写入原生排队条目，同时送达 API 返回已读。
    seed(undefined, [...items, { id: 'u2', seq: 3, kind: 'user', turn: 't1', text: '看一下日志', source: 'kite', deliveryId: 'd2', queued: true, sender: { kind: 'user' } }])
    listMessages.mockResolvedValue({ items: [queued('d2', '看一下日志', 3000, { outcome: 'delivered', receipt: 'delivered', reason: undefined, queuedUntil: undefined })], pendingDeliveryCount: 0 })
    await mountPane()
    expect(w.findAll('[data-testid="chat-user"]').filter((b) => b.text().includes('看一下日志'))).toHaveLength(1)
    expect(bubbleOf('看一下日志').get('[data-testid="chat-user-delivery"]').text()).toBe('已读')
    expect(forceBtn().exists()).toBe(false)
  })

  it('网页发送不看对话记录：对话记录没显示在跑也交给排队入口，排队条按服务端给的忙与否出话', async () => {
    seed(undefined, idleItems)
    const list = (rev: number, over: Partial<StagedList> = {}): StagedList => ({
      sessionId: 's1', rev, mode: 'auto', max: 20, busy: true, sendNow: true,
      items: [{ id: 'g1', text: '顺便看下 CI', at: Date.now() }], ...over,
    })
    listMessages.mockResolvedValue({ items: [], pendingDeliveryCount: 0 })
    postStaged.mockResolvedValue({ ok: true, result: 'staged', list: list(1) })
    const { ChatStaged: _stubbed, ...real } = STUBS // 排队条不打桩：要断言它画出来的按钮与说明
    w = mount(ChatPane, { props: { session }, global: { stubs: real }, attachTo: document.body })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    const el = w.get('textarea').element as HTMLTextAreaElement
    el.value = '顺便看下 CI'
    await w.get('textarea').trigger('input')
    await w.get('[data-testid="chat-send"]').trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    await flushPromises()
    // 一律请求排队入口，不再直接请求 /messages。
    expect(postStaged).toHaveBeenCalledTimes(1)
    expect(postStaged.mock.calls[0]![0]).toBe('s1')
    expect(sendMessage).not.toHaveBeenCalled()

    // 排队条：忙时每条是「立即发送」，没有「强制送达」（它只在气泡「排队中」上）。
    const bar = () => w.get('[data-testid="chat-staged"]')
    expect(bar().get('[data-testid="chat-staged-title"]').text()).toBe('排队中（1） · 这一轮结束后按顺序发送')
    expect(bar().get('[data-testid="chat-staged-insert"]').text()).toBe('立即发送')
    expect(bar().text()).not.toContain('强制送达')
    expect(bar().find('[data-testid="chat-staged-no-send-now"]').exists()).toBe(false)

    // 不忙：只叫「发送」。
    useStagedStore().apply(list(2, { busy: false }))
    await flushPromises()
    expect(bar().get('[data-testid="chat-staged-insert"]').text()).toBe('发送')

    // 这家一轮里收不了新消息：没有立即发送，说明一句人话。
    useStagedStore().apply(list(3, { sendNow: false }))
    await flushPromises()
    expect(bar().find('[data-testid="chat-staged-insert"]').exists()).toBe(false)
    expect(bar().get('[data-testid="chat-staged-no-send-now"]').text()).toBe('这个智能体一轮里收不了新消息，这一轮结束后按顺序发送')

    // 英文：同样的三种样子，键与中文一一对应。
    expect(Object.keys(chatStagedMessages.en).sort()).toEqual(Object.keys(chatStagedMessages.zh).sort())
    locale.value = 'en'
    await flushPromises()
    expect(bar().get('[data-testid="chat-staged-no-send-now"]').text()).toBe("This agent can't take messages mid-turn. They're sent in order when this turn ends")
    useStagedStore().apply(list(4))
    await flushPromises()
    expect(bar().get('[data-testid="chat-staged-title"]').text()).toBe('Queued (1) · Sent in order when this turn ends')
    expect(bar().get('[data-testid="chat-staged-insert"]').text()).toBe('Send now')
  })

  it('立即发送交出去的消息按交出的时刻排位：不回到排队时刻、旧行按受理时刻、连续几条按点击先后，智能体读到后只剩记录里的那一条', async () => {
    const now = Date.now()
    const ago = (ms: number) => new Date(now - ms).toISOString()
    const reply: ConvItem = { id: 'a1', seq: 3, kind: 'text', turn: 't1', text: '智能体的回复', at: now - 30_000 } as ConvItem
    // 都是 50 秒前进的排队条；d1 在 5 秒前点了立即发送，d2 / d3 的受理时刻与点击先后相反，d0 是升级前的旧行（没有 sentAt）。
    const rec = (id: string, sentAgo?: number, createdAgo = 50_000) => queued(id, `话-${id}`, createdAgo, sentAgo === undefined ? {} : { sentAt: ago(sentAgo) })
    listMessages.mockResolvedValue({ items: [rec('d3', 2000, 45_000), rec('d1', 5000), rec('d0'), rec('d2', 3000, 20_000)], pendingDeliveryCount: 0 })
    seed({ count: 4 }, [...items, reply])
    await mountPane()
    const order = () => w.findAll('[data-testid="chat-text"], [data-testid="chat-user-text"]').map((x) => x.text())
    expect(order()).toEqual(['跑一遍完整测试', '话-d0', '智能体的回复', '话-d1', '话-d2', '话-d3'])
    // 智能体读到了 d1：记录里带着同一个送达编号的用户条目接手，不再画第二个气泡。
    w.unmount()
    setActivePinia(createPinia())
    const native = { id: 'u2', seq: 4, kind: 'user', turn: 't1', text: '话-d1', source: 'kite', sender: { kind: 'user' }, deliveryId: 'd1', at: now - 20_000 } as ConvItem
    seed({ count: 3 }, [...items, reply, native])
    await mountPane()
    expect(order().filter((t) => t === '话-d1')).toHaveLength(1)
    expect(order()).toEqual(['跑一遍完整测试', '话-d0', '智能体的回复', '话-d1', '话-d2', '话-d3'])

    // 本机气泡从未读到已读：每条（不只最后一条）的状态行是同一个元素，只换字，气泡数量与顺序不变。
    w.unmount()
    setActivePinia(createPinia())
    const unread = (id: string, ago: number) => queued(id, `话-${id}`, ago, { state: 'inflight', outcome: 'waiting', reason: 'waiting_tool', queuedUntil: undefined })
    listMessages.mockResolvedValue({ items: [unread('a', 4000), unread('b', 2000)], pendingDeliveryCount: 0 })
    seed(undefined, [...items, reply])
    await mountPane()
    const lines = w.findAll('[data-testid="chat-user-delivery"]')
    expect(lines.map((x) => x.text().startsWith('未读'))).toEqual([true, true])
    for (const id of ['a', 'b']) useDeliveriesStore().applyDelivered({ sessionId: 's1', deliveryId: id, outcome: 'delivered' } as never)
    await flushPromises()
    const after = w.findAll('[data-testid="chat-user-delivery"]')
    expect(after.map((x) => x.text())).toEqual(['已读', '已读'])
    after.forEach((x, i) => expect(x.element).toBe(lines[i]!.element))
    expect(order()).toEqual(['跑一遍完整测试', '智能体的回复', '话-a', '话-b'])
  })
})


describe('切换结果提示', () => {
  const stubs = { ...STUBS, ChatStaged: false, SwitchStatusBar: false }
  const result = '[data-testid="switch-result"]'
  const note = '[data-testid="switch-result-note"]'
  const dismiss = '[data-testid="switch-dismiss"]'
  const retry = '[data-testid="switch-retry"]'

  function switched(id: string, state: 'applied' | 'failed' = 'applied'): Session {
    return {
      ...session,
      id,
      switchModel: { available: true },
      lastSwitch: {
        requestId: 'switch-1', state, target: { effort: 'high' },
        at: new Date().toISOString(), notes: { persistedReverted: true },
      },
    }
  }

  beforeEach(() => {
    seed(undefined, idleItems)
    listMessages.mockResolvedValue({ items: [], pendingDeliveryCount: 0 })
  })

  it('知道了会一并收起说明，重开同一对话仍收起，另一对话不受影响', async () => {
    const first = switched('switch-dismiss-first')
    await mountPane({ ...first, lastSwitch: undefined }, stubs)
    await w.setProps({ session: first })
    expect(w.find(note).exists()).toBe(true)
    await w.get(dismiss).trigger('click')
    expect(w.find(result).exists()).toBe(false)
    expect(w.find(note).exists()).toBe(false)

    w.unmount()
    await mountPane(first, stubs)
    expect(w.find(result).exists()).toBe(false)

    w.unmount()
    await mountPane(switched('switch-dismiss-other'), stubs)
    expect(w.find(result).exists()).toBe(true)
  })

  it('新页面读回浏览器里收起过的结果，每个对话只保留最近 20 条', async () => {
    const active = switched('switch-dismiss-persisted')
    const key = `kite:switch:dismissed:${active.id}`
    const previous = Array.from({ length: 20 }, (_, index) => `earlier-${index}:applied`)
    localStorage.setItem(key, JSON.stringify(previous))
    try {
      const persisted = { ...active, lastSwitch: { ...active.lastSwitch!, requestId: 'earlier-19' } }
      await mountPane(persisted, stubs)
      expect(w.find(result).exists()).toBe(false)

      await w.setProps({ session: active })
      await w.get(dismiss).trigger('click')
      expect(JSON.parse(localStorage.getItem(key)!)).toEqual([...previous.slice(1), 'switch-1:applied'])
    } finally {
      localStorage.removeItem(key)
    }
  })

  it('有排队消息就收起失败结果，仍显示带撤销的排队切换条', async () => {
    const active = switched('switch-dismiss-queued', 'failed')
    const staged: StagedList = {
      sessionId: active.id, rev: 1, mode: 'auto', max: 20, busy: true, sendNow: true,
      items: [{ id: 'g1', text: '顺便检查 CI', at: Date.now() }],
    }
    await mountPane(active, stubs)
    expect(w.find(retry).exists()).toBe(true)
    useStagedStore().apply(staged)
    await flushPromises()
    expect(w.get('[data-testid="chat-staged-title"]').text()).toContain('排队中（1）')
    expect(w.find(result).exists()).toBe(false)
    expect(w.find(note).exists()).toBe(false)

    await w.setProps({ session: {
      ...active,
      pendingSwitch: { requestId: 'switch-2', state: 'queued', target: { effort: 'low' }, at: new Date().toISOString() },
    } })
    expect(w.find('[data-testid="switch-strip"]').exists()).toBe(true)
    expect(w.find('[data-testid="switch-undo"]').exists()).toBe(true)

    await w.setProps({ session: active })
    useStagedStore().apply({ ...staged, rev: 2, items: [] })
    await flushPromises()
    expect(w.find(result).exists()).toBe(false)
  })

  it('浏览器存储读写抛错时，失败结果仍可收起并在本次打开期间记住', async () => {
    const get = Storage.prototype.getItem
    const set = Storage.prototype.setItem
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(function (this: Storage, key) {
      if (key.includes('switch')) throw new Error('storage denied')
      return get.call(this, key)
    })
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
      if (key.includes('switch')) throw new Error('storage denied')
      return set.call(this, key, value)
    })
    const active = switched('switch-dismiss-storage-error', 'failed')
    await mountPane(active, stubs)
    expect(w.find(retry).exists()).toBe(true)
    await w.get(dismiss).trigger('click')
    expect(w.find(result).exists()).toBe(false)

    w.unmount()
    await mountPane(active, stubs)
    expect(w.find(result).exists()).toBe(false)
  })
})

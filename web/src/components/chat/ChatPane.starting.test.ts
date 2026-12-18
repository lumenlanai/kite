// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { convKey, useConvStore } from '../../stores/conv'
import { useDeliveriesStore } from '../../stores/deliveries'
import { useStagedStore } from '../../stores/staged'
import { useSessionPhaseStore } from '../../stores/sessionPhase'
import { useSessionStore } from '../../stores/session'
import type { DeliveryRecord } from '../../util/deliveryModel'
import type { ConvItem, ConvSnapshot, SessionPhaseValue } from '../../wire/events'
import newEmptySnapshot from './__fixtures__/codex-new-empty-snapshot.json'
import type { Session } from '../../wire/view'
import { useAttachments } from '../../composables/useAttachments'
import { discardMessage, listMessages, sendMessage } from '../../api/convApi'
import { readFileContent } from '../../api/files'
import type { TermDelivered } from '../../wire/events'
import ChatPane from './ChatPane.vue'
import ChatComposer from './ChatComposer.vue'
import { deliveryStateText } from './chatDeliveryText'
import { withLocalDeliveries } from '../../util/chatModel'
import type { ChatEntry } from './chatTypes'

// 刚新建的对话还在启动：消息先收下、显示「等待启动」（不是没送到）；输入框上方一行说明；输入框不禁用但同一句话不重复入队；
// 启动没成时中间态换成失败说明与「重新打开」，已发的消息各自说明没送到。
// 送达接口换成可控的：发送回包、读回的列表、丢弃都由用例喂。
vi.mock('../../api/convApi', async (orig) => ({ ...(await orig<typeof import('../../api/convApi')>()), sendMessage: vi.fn(), listMessages: vi.fn(), discardMessage: vi.fn() }))
vi.mock('../../api/files', async (orig) => ({ ...(await orig<typeof import('../../api/files')>()), readFileContent: vi.fn() }))
const STUBS = {
  ChatComposer: { name: 'ChatComposer', props: ['blocked', 'modelValue'], emits: ['send', 'update:modelValue'], data: () => ({ restored: '' }), methods: { restore(t: string) { (this as unknown as { restored: string }).restored = t } }, template: '<div data-testid="stub-composer" :data-blocked="blocked || \'\'" />' },
  ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true,
}
const session = { id: 's1', machineId: 'm1', agent: 'codex', vendor: 'codex', kind: 'agent', tui: true, running: true } as unknown as Session
const user: ConvItem = { id: 'u1', seq: 1, kind: 'user', text: 'hi' } as ConvItem

function setPhase(phase: SessionPhaseValue, code?: string) {
  useSessionPhaseStore().phases.s1 = { sessionId: 's1', runId: 'r1', phase, waiting: false, at: Date.now(), ...(code ? { code } : {}) }
}
function seed(items: ConvItem[] = []) {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items, epoch: 'e1', rev: 0, lastSeq: items.length, live: null, olderSeq: 0,
    support: { vendor: 'codex', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
const rec = (over: Partial<DeliveryRecord> = {}): DeliveryRecord => ({
  sessionId: 's1', deliveryId: 'd1', text: '你好', source: 'web', state: 'pending', outcome: 'waiting', reason: 'waiting_start', attempts: 0,
  createdAt: new Date().toISOString(), updatedAt: new Date().toISOString(), ...over,
}) as DeliveryRecord
const mountPane = (over: Partial<Session> = {}) => mount(ChatPane, { props: { session: { ...session, ...over } as Session }, global: { stubs: STUBS } })
const ago = (ms: number) => new Date(Date.now() - ms).toISOString()

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  vi.mocked(listMessages).mockResolvedValue({ items: [], pendingDeliveryCount: 0 })
})
// 续接记号按会话编号放在模块里：上一个用例没卸掉的页面会替它清掉，所以每个用例结束都卸载。
enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())

describe('启动中发的消息', () => {
  it('气泡写「等待启动」，不是「正在送达」也不是没送到；服务端就绪后变已送达', () => {
    const wait = withLocalDeliveries([], [rec()], Date.now()).find((e): e is Extract<ChatEntry, { kind: 'user' }> => e.kind === 'user')!
    expect(wait.delivery).toBe('waiting_start')
    expect(deliveryStateText('zh', wait.delivery, {})).toBe('等待启动，启动后自动送出')
    expect(deliveryStateText('en', wait.delivery, {})).toBe('Waiting to start. It will be sent once ready')
    // 智能体还没启动就退出了：说清这条没送到、可以重发。
    expect(deliveryStateText('zh', 'failed', { reason: 'agent_exited' })).toBe('智能体还没启动就退出了，这条没送到，可以重发')
    expect(deliveryStateText('en', 'failed', { reason: 'agent_exited' })).toBe("The agent quit before it started. This message wasn't sent. You can resend it")
    // 等了很久也不翻成「还没回音 / 没送到」：它在等对话启动。
    const old = withLocalDeliveries([], [rec({ createdAt: new Date(Date.now() - 120_000).toISOString() })], Date.now()).find((e) => e.kind === 'user') as Extract<ChatEntry, { kind: 'user' }>
    expect(old.delivery).toBe('waiting_start')
    // 就绪后 relay 把它送出：记录变已写入 / 已送达。
    const sent = withLocalDeliveries([], [rec({ outcome: 'delivered', reason: '', state: 'done' })], Date.now()).find((e) => e.kind === 'user') as Extract<ChatEntry, { kind: 'user' }>
    expect(sent.delivery).toBe('delivered')
    // 排队中的作答（source=ask_reply）按用户自己的话显示，不标成「另一个对话发来」。
    const reply = withLocalDeliveries([], [rec({ source: 'ask_reply' })], Date.now()).find((e) => e.kind === 'user') as Extract<ChatEntry, { kind: 'user' }>
    expect(reply.sender?.kind).toBe('user')
    const other = withLocalDeliveries([], [rec({ source: 'mcp', fromName: '成员甲', fromRole: 'member' } as never)], Date.now()).find((e) => e.kind === 'user') as Extract<ChatEntry, { kind: 'user' }>
    expect(other.sender?.kind).toBe('session')
  })

  it('启动失败：这条各自写「对话没能启动，这条没送到，可以重发」，不出现原因码', () => {
    const failed = withLocalDeliveries([], [rec({ outcome: 'failed', state: 'failed', reason: 'start_failed' })], Date.now()).find((e) => e.kind === 'user') as Extract<ChatEntry, { kind: 'user' }>
    expect(failed.delivery).toBe('failed')
    const text = deliveryStateText('zh', failed.delivery, { reason: failed.deliveryReason })
    expect(text).toBe('对话没能启动，这条没送到，可以重发')
    expect(text).not.toMatch(/start_failed/)
    expect(deliveryStateText('en', 'failed', { reason: 'start_failed' })).toBe("The conversation couldn't start, so this message wasn't delivered. You can resend it")
  })
  it('首条带图：传到电脑前后都画同一张图片卡，不露路径；记录到了地址不变、不再向电脑取', async () => {
    const path = '/ws/.kite-uploads/0b50bca7-2572-4e1d-8c1a-6f3d9a1b2c3d-a.png'
    let made = 0 // 每次建出来的对象地址都不同：同一张截图前后地址相同，只能是复用了同一个
    Object.assign(URL, { createObjectURL: vi.fn(() => `blob:held-${++made}`), revokeObjectURL: () => {} })
    seed([user])
    setPhase('ready')
    const deliveries = useDeliveriesStore()
    deliveries.holdFirstFiles('s1', 'd1', [new File(['x'], 'a.png', { type: 'image/png' })])
    deliveries.adopt('s1', rec({ text: '看图' }))
    const w = mountPane()
    await nextTick()
    const srcs = () => w.findAll('[data-testid="attachment-thumb"] img').map((i) => i.attributes('src'))
    const cards = () => w.findAll('[data-testid="attachment-card"]').length
    // ① 截图还没传到那台电脑：本页留着的原图画成图片卡。
    expect(srcs()).toEqual(['blob:held-1'])
    expect(cards()).toBe(1)
    // ② 传到了、首条已送出（正文末尾追加整行 @路径），记录还没到：仍是同一张图，不露路径。
    Object.assign(deliveries.list('s1')[0]!, { text: `看图\n@${path}`, state: 'done', outcome: 'written', reason: '' })
    await nextTick()
    expect(srcs()).toEqual(['blob:held-1'])
    expect(cards()).toBe(1)
    expect(w.text()).not.toContain('.kite-uploads')
    expect(deliveries.list('s1')[0]!.text).toContain('.kite-uploads') // 送达记录本身原样保留
    // ③ 记录到达：本地气泡让位，同一张图、同一个地址。
    seed([user, { id: 'u2', seq: 2, kind: 'user', text: '看图', deliveryId: 'd1', attachments: [{ kind: 'image', path, name: 'a.png' }] } as ConvItem])
    await flushPromises()
    expect(srcs()).toEqual(['blob:held-1'])
    expect(w.findAll('[data-testid="chat-user-text"]').filter((t) => t.text() === '看图')).toHaveLength(1)
    expect(readFileContent).not.toHaveBeenCalled()
    // ④ 本页没有原图（刷新后）：本地气泡仍画图片卡，正文不露路径。
    w.unmount()
    setActivePinia(createPinia())
    seed([user])
    setPhase('ready')
    useDeliveriesStore().adopt('s1', rec({ text: `看图\n@${path}`, state: 'done', outcome: 'written', reason: '' }))
    const fresh = mountPane()
    await nextTick()
    expect(fresh.findAll('[data-testid="attachment-card"]')).toHaveLength(1)
    expect(fresh.text()).not.toContain('.kite-uploads')
  })
})

describe('没能确认的消息', () => {
  it('原文与图片一直在（过 60 秒、重新读回后仍在），可放回输入框、可再发一次', async () => {
    seed([user])
    setPhase('ready')
    const img = { kind: 'image' as const, path: '/w/.kite-uploads/a.png', name: 'a.png', mime: 'image/png', size: 9 }
    const stage = vi.spyOn(useStagedStore(), 'stage').mockImplementation(async (_s, b) => ({ ok: true, result: 'sent', delivery: rec({ deliveryId: b.id, text: '你好', state: 'pending', outcome: '', reason: undefined, attachments: [img] }) }) as never)
    const w = mountPane()
    await nextTick()
    const composer = w.findComponent(ChatComposer)
    composer.vm.$emit('update:modelValue', '你好')
    await nextTick()
    composer.vm.$emit('send')
    await vi.waitFor(() => expect(stage).toHaveBeenCalledTimes(1), { timeout: 3000 })
    const id = stage.mock.calls[0]![1].id
    // 回执说没确认；服务端读回的那一行不带正文（旧口径）：本机在发送回包里记下的原文不能丢。
    vi.mocked(listMessages).mockResolvedValue({ items: [rec({ deliveryId: id, text: '', state: 'done', outcome: 'not_confirmed', reason: 'echo_mismatch', updatedAt: new Date(Date.now() - 120_000).toISOString() /* 早过了已送达气泡的 60 秒 */ })], pendingDeliveryCount: 0 })
    useDeliveriesStore().applyDelivered({ sessionId: 's1', deliveryId: id, outcome: 'not_confirmed', reason: 'echo_mismatch' } as TermDelivered)
    await flushPromises()
    await useDeliveriesStore().load('s1')
    await flushPromises()
    // 页面上还有一条别的用户消息（hi）：只看没确认的这一个气泡。
    const bubble = () => w.find('[data-delivery="not_confirmed"]')
    expect(bubble().find('[data-testid="chat-user-text"]').text()).toBe('你好')
    expect(bubble().find('[data-testid="chat-user-attachments"]').exists()).toBe(true)
    expect(bubble().find('[data-testid="chat-user-delivery"]').text()).toContain('暂时没确认智能体读到')
    expect(bubble().find('[data-testid="chat-user-kept-hint"]').text()).toBe('原文留在这里，可以再发一次，或放回输入框改一改。')
    expect(bubble().find('[data-testid="chat-user-resend"]').text()).toBe('再发一次')
    expect(bubble().find('[data-testid="chat-user-put-back"]').text()).toBe('放回输入框')
    locale.value = 'en'
    await nextTick()
    expect(bubble().find('[data-testid="chat-user-kept-hint"]').text()).toBe('Your message is kept here. Send it again, or put it back in the message box to edit.')
    expect(bubble().find('[data-testid="chat-user-put-back"]').text()).toBe('Put back in message box')
    locale.value = 'zh'

    // 输入框里有没发的话：放回置灰并说明，不覆盖。
    composer.vm.$emit('update:modelValue', '另一句')
    await nextTick()
    expect(bubble().find('[data-testid="chat-user-put-back"]').attributes('disabled')).toBeDefined()
    expect(bubble().find('[data-testid="chat-user-put-back-needs-empty"]').text()).toBe('输入框里有没发的话，先发出或清空再放回。')
    composer.vm.$emit('update:modelValue', '')
    await nextTick()
    expect(bubble().find('[data-testid="chat-user-put-back"]').attributes('disabled')).toBeUndefined()
    vi.mocked(discardMessage).mockResolvedValue(undefined)
    await bubble().find('[data-testid="chat-user-put-back"]').trigger('click')
    await flushPromises()
    expect((composer.vm as unknown as { restored: string }).restored).toBe('你好')
    expect(discardMessage).toHaveBeenCalledWith('s1', id)
    expect(bubble().exists()).toBe(false)

    // 再发一次：新编号并带 replaces=旧编号，旧气泡让位。
    useDeliveriesStore().adopt('s1', rec({ deliveryId: 'd2', text: '第二句', state: 'done', outcome: 'not_confirmed', reason: 'echo_mismatch' }))
    vi.mocked(sendMessage).mockImplementation(async (sessionId, text, deliveryId) => rec({ sessionId, deliveryId, text, state: 'pending', outcome: '', reason: undefined }))
    await nextTick()
    await bubble().find('[data-testid="chat-user-resend"]').trigger('click')
    await flushPromises()
    const call = vi.mocked(sendMessage).mock.calls[0]!
    expect(call[1]).toBe('第二句')
    expect(call[2]).not.toBe('d2')
    expect(call[5]).toBe('d2')
    expect(useDeliveriesStore().find('s1', 'd2')).toBeUndefined()
    useAttachments({ session: () => 's1' }).clear('s1') // 放回输入框的附件记在页面级，别漏给下一个用例
  })
})

describe('启动中的对话页', () => {
  it('输入框上方一行说明，输入框不禁用；启动好后说明消失', async () => {
    seed([user])
    setPhase('preparing')
    const w = mountPane({ startedAt: ago(83_500) })
    await nextTick()
    expect(w.find('[data-testid="chat-starting"]').text()).toBe('正在启动 · 已等 1 分 23 秒，消息会在启动完成后自动发出')
    expect(w.findComponent(ChatComposer).attributes('data-blocked')).toBe('')
    // C6：换模式期间同一行只换文字，位置与高度不变。
    const line = () => w.get('[data-testid="chat-preparing"]')
    const box = JSON.stringify(line().element.getBoundingClientRect())
    useSessionStore().applyPermissionSwitch({ sessionId: 's1', switchId: 'k1', mode: 'auto', from: 'default', state: 'switching', at: 1 })
    await nextTick()
    expect(line().text()).toMatch(/^正在换成「.+」模式…$/)
    expect(JSON.stringify(line().element.getBoundingClientRect())).toBe(box)
    // 失败终态不在对话里留行；成功终态留一行切换分隔「已换成「档名」模式」。
    const sw = { sessionId: 's1', mode: 'auto', from: 'default' }
    useSessionStore().applyPermissionSwitch({ ...sw, switchId: 'k1', state: 'failed', code: 'switch_reverted', at: 2 })
    await nextTick()
    expect(w.find('[data-testid="chat-switched"]').exists()).toBe(false)
    useSessionStore().applyPermissionSwitch({ ...sw, switchId: 'k2', state: 'switched', at: 3 })
    await nextTick()
    expect(w.get('[data-testid="chat-switched"]').text()).toMatch(/^已换成「.+」模式$/)
    setPhase('ready')
    await nextTick()
    expect(w.find('[data-testid="chat-starting"]').exists()).toBe(false)
  })

  it('英文界面说英文', async () => {
    locale.value = 'en'
    seed([user])
    setPhase('preparing')
    const w = mountPane({ startedAt: ago(3 * 3600_000 + 5 * 60_000 + 500) })
    await nextTick()
    const t = w.find('[data-testid="chat-starting"]').text()
    expect(t).toBe("Starting · 3h 5m so far. Messages will be sent automatically once it's ready")
    expect(t).not.toMatch(/[一-鿿]/)
  })

  it('新建的空对话：启动中不取数，就绪后一次取到空态；被答「还在启动」不落失败；切走再切回结果相同', async () => {
    vi.useFakeTimers()
    try {
      vi.mocked(listMessages).mockResolvedValue({ items: [], pendingDeliveryCount: 0 })
      const conv = useConvStore()
      const sent: string[] = []
      conv.setTransport({ watch: () => {}, requestSnapshot: (_s, rid) => void sent.push(rid) })
      const reply = () => conv.onSnapshot({ ...(newEmptySnapshot as unknown as ConvSnapshot), sessionId: 's1', requestId: sent[sent.length - 1] })
      const tick = (ms = 10) => vi.advanceTimersByTimeAsync(ms)
      setPhase('preparing')
      let w = mountPane()
      await tick()
      expect(sent).toHaveLength(0)
      expect(w.get('[data-testid="chat-state"]').text()).toBe('正在读取对话…')
      // 阶段离开启动中：取一次；relay 那边仍答「还在启动」时不落失败、不自己反复重发，等下一次阶段变化。
      setPhase('ready')
      await tick()
      expect(sent).toHaveLength(1)
      conv.onSnapshotDenied({ sessionId: 's1', requestId: sent[0], reason: 'session_starting' })
      await tick(7000)
      expect(sent).toHaveLength(1)
      expect(w.find('[data-testid="chat-load-failed"]').exists()).toBe(false)
      expect(w.get('[data-testid="chat-state"]').text()).toBe('正在读取对话…')
      setPhase('preparing')
      await tick()
      setPhase('ready')
      await tick()
      expect(sent).toHaveLength(2)
      reply()
      await nextTick()
      const settled = () => [w.get('[data-testid="chat-empty"]').text(), w.find('[data-testid="chat-load-failed"]').exists(), w.text().includes('之前的内容暂时读不到')]
      expect(settled()).toEqual(['还没有对话，在下面说点什么吧。', false, false])
      // 切走再切回：同样只发一次请求，同样的空态。
      w.unmount()
      w = mountPane()
      await tick(1200) // 同一对话两次取数之间至少隔 1.1 秒
      expect(sent).toHaveLength(3)
      reply()
      await nextTick()
      expect(settled()).toEqual(['还没有对话，在下面说点什么吧。', false, false])
      w.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('启动中连点：同一句话已经在等待启动，不再入队第二份；换一句话照常发', async () => {
    seed([user])
    setPhase('preparing')
    const deliveries = useDeliveriesStore()
    deliveries.list('s1').push(rec({ text: '你好' }))
    // 网页发送一律走排队入口（服务端决定进排队条还是直送）：这里只看交给入口的正文。
    const send = vi.spyOn(useStagedStore(), 'stage').mockResolvedValue({ ok: false, reason: 'unavailable' })
    const w = mountPane()
    await nextTick()
    const composer = w.findComponent(ChatComposer)
    composer.vm.$emit('update:modelValue', '你好')
    await nextTick()
    composer.vm.$emit('send')
    await flushPromises()
    expect(send).not.toHaveBeenCalled()
    composer.vm.$emit('update:modelValue', '再说一句')
    await nextTick()
    composer.vm.$emit('send')
    await vi.waitFor(() => expect(send).toHaveBeenCalledTimes(1), { timeout: 3000 })
    expect(send.mock.calls[0]![1].text).toBe('再说一句')
  })

  it('启动没成：中间态换成失败说明与「重新打开对话」；启动中与正常对话都没有这一行', async () => {
    seed([])
    setPhase('ended', 'start_failed')
    const w = mountPane()
    await nextTick()
    const note = w.find('[data-testid="chat-start-failed"]')
    expect(note.exists()).toBe(true)
    expect(note.text()).toContain('对话没能启动，刚才发的消息没有送出。')
    expect(note.text()).toContain('重新打开对话')
    expect(note.text()).not.toMatch(/start_failed/)
    expect(w.find('[data-testid="chat-starting"]').exists()).toBe(false)

    // 对话已经跑过几轮后才结束：不是启动失败，不画这一行。
    setActivePinia(createPinia())
    seed([{ id: 't1', seq: 1, kind: 'turn', state: 'done' } as ConvItem, user])
    setPhase('ended', 'agent_process_exited')
    const w2 = mountPane()
    await nextTick()
    expect(w2.find('[data-testid="chat-start-failed"]').exists()).toBe(false)
  })
})

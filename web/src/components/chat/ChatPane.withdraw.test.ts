// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { convKey, useConvStore } from '../../stores/conv'
import { QueueWithdrawRefusedError, WithdrawTooLateError } from '../../api/convApi'
import type { SessionDelivery } from '../../api/session'
import type { Session } from '../../wire/view'
import { useAttachments } from '../../composables/useAttachments'
import { useSessionPhaseStore } from '../../stores/sessionPhase'
import { useAgentKeyStore } from '../../stores/agentKey'
import { useToasts } from '../../composables/useToast'
import type { SessionPhase } from '../../wire/events'
import ChatPane from './ChatPane.vue'

// 「正在送达」的消息撤回：读回确认已撤回后，正文与图片放回输入框（图片沿用已传好的那份），气泡消失；撤不回则什么也不放。
// 网页发的话一律走排队入口（/staged）：不忙时服务端直接送、回包带送达记录，页面随后读回送达表。
const postStaged = vi.fn()
const cancelMessage = vi.fn()
const sendMessage = vi.fn()
const listMessages = vi.fn()
const uploadSessionAttachment = vi.fn()
vi.mock('../../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../../api/convApi')>()),
  cancelMessage: (...a: unknown[]) => cancelMessage(...a),
  sendMessage: (...a: unknown[]) => sendMessage(...a),
  listMessages: (...a: unknown[]) => listMessages(...a),
  getDraft: async () => ({ text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }),
  putDraft: async (_s: string, d: { text: string }) => ({ text: d.text, rev: 1, deliveryId: '', clientId: '', updatedAt: '' }),
}))
vi.mock('../../api/stagedApi', async (orig) => ({
  ...(await orig<typeof import('../../api/stagedApi')>()),
  getStaged: async () => ({ ok: false, reason: 'unavailable' }),
  postStaged: (...a: unknown[]) => postStaged(...a),
}))
vi.mock('../../api/attachments', async (orig) => ({
  ...(await orig<typeof import('../../api/attachments')>()),
  uploadSessionAttachment: (...a: unknown[]) => uploadSessionAttachment(...a),
}))

const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const session = { id: 's1', machineId: 'm1', agent: 'codex', vendor: 'codex', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session

function seed(support: { vendor: string; version: string; supported: boolean; features?: string[] } = { vendor: 'codex', version: '1', supported: true }) {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items: [], epoch: 'e1', rev: 0, lastSeq: 0, live: null, olderSeq: 0,
    support, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
const server = (over: Partial<SessionDelivery> = {}): SessionDelivery =>
  ({ sessionId: 's1', deliveryId: 'x', text: '', source: 'web', state: 'inflight', outcome: '', attempts: 1, createdAt: new Date().toISOString(), updatedAt: new Date().toISOString(), ...over }) as SessionDelivery

let w: VueWrapper
const box = () => w.get('textarea').element as HTMLTextAreaElement
// 图片卡只画缩略图，文件名在卡的 title 上。
const trayNames = () => w.findAll('[data-testid="attachment-tray"] [data-testid="attachment-card"]').map((x) => x.attributes('title'))
async function type(text: string) {
  const el = box()
  el.value = text
  await w.get('textarea').trigger('input')
}
async function addFile(name: string) {
  const input = w.get('[data-testid="chat-composer-file"]')
  const file = new File(['png'], name, { type: 'image/png' })
  Object.defineProperty(input.element, 'files', { value: [file], configurable: true })
  await input.trigger('change')
  await flushPromises()
}
// 发一条带图的话，停在「正在送达」。
async function sendWithImage(text = '帮我看看这张图') {
  await type(text)
  await addFile('shot.png')
  await w.get('[data-testid="chat-send"]').trigger('click')
  await flushPromises()
  await vi.advanceTimersByTimeAsync(0)
  await flushPromises()
}
const withdrawBtn = () => w.find('[data-testid="chat-user-withdraw"]')
const bubbles = () => w.findAll('[data-testid="chat-user"]')

beforeEach(() => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
  locale.value = 'zh'
  postStaged.mockReset()
  cancelMessage.mockReset()
  listMessages.mockReset()
  uploadSessionAttachment.mockReset()
  uploadSessionAttachment.mockResolvedValue({ root: '/ws/proj', path: '.kite-uploads/shot.png', name: 'shot.png' })
  postStaged.mockImplementation(async (_s: string, body: { id: string; text: string; attachments?: SessionDelivery['attachments'] }) => {
    const delivery = server({ deliveryId: body.id, text: body.text, ...(body.attachments?.length ? { attachments: body.attachments } : {}) })
    listMessages.mockResolvedValue({ items: [delivery], pendingDeliveryCount: 0 })
    return { ok: true, result: 'sent', delivery }
  })
  listMessages.mockResolvedValue({ items: [], pendingDeliveryCount: 0 })
  Object.assign(URL, { createObjectURL: () => 'blob:x', revokeObjectURL: () => {} })
  seed()
})
afterEach(() => {
  w?.unmount()
  // 附件栏按会话存在模块里，跨用例会留着上一条放回来的附件：清掉。
  useAttachments({ session: () => 's1' }).clear('s1')
  vi.useRealTimers()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

async function mountPane() {
  w = mount(ChatPane, { props: { session }, global: { stubs: STUBS }, attachTo: document.body })
  await flushPromises()
  await vi.advanceTimersByTimeAsync(0)
}

describe('撤回「正在送达」的消息', () => {
  it('撤回成功：正文放回输入框、图片放回附件栏（沿用已传好的那份）、气泡消失；再发送不重新上传', async () => {
    await mountPane()
    await sendWithImage()
    expect(box().value).toBe('')
    expect(trayNames()).toEqual([])
    expect(bubbles()).toHaveLength(1)
    expect(withdrawBtn().exists()).toBe(true)
    expect(uploadSessionAttachment).toHaveBeenCalledTimes(1)
    const sentId = (postStaged.mock.calls[0]![1] as { id: string }).id
    const sentAtts = (postStaged.mock.calls[0]![1] as { attachments: { path: string; name: string }[] }).attachments

    cancelMessage.mockResolvedValue(undefined)
    listMessages.mockResolvedValue({ items: [server({ deliveryId: sentId, state: 'failed', outcome: 'failed', reason: 'canceled' })], pendingDeliveryCount: 0 })
    await withdrawBtn().trigger('click')
    expect(cancelMessage).toHaveBeenCalledWith('s1', sentId)
    // 读回之前不放回
    expect(box().value).toBe('')
    await vi.advanceTimersByTimeAsync(1000)
    await flushPromises()

    expect(box().value).toBe('帮我看看这张图')
    expect(trayNames()).toEqual(['shot.png'])
    expect(bubbles()).toHaveLength(0)

    // 再发：附件沿用同一份上传结果，不重新上传
    await w.get('[data-testid="chat-send"]').trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    expect(uploadSessionAttachment).toHaveBeenCalledTimes(1)
    const again = (postStaged.mock.calls[1]![1] as { attachments: { path: string }[] }).attachments
    expect(again.map((a) => a.path)).toEqual(sentAtts.map((a) => a.path))
  })

  it('输入框已有草稿：撤回的正文放在草稿前面，中间一个换行，光标停在撤回正文末尾', async () => {
    await mountPane()
    await sendWithImage('原来那句')
    const sentId = (postStaged.mock.calls[0]![1] as { id: string }).id
    await type('新写了一半')
    cancelMessage.mockResolvedValue(undefined)
    listMessages.mockResolvedValue({ items: [server({ deliveryId: sentId, state: 'failed', outcome: 'failed', reason: 'canceled' })], pendingDeliveryCount: 0 })
    await withdrawBtn().trigger('click')
    await vi.advanceTimersByTimeAsync(1000)
    await flushPromises()
    expect(box().value).toBe('原来那句\n新写了一半')
    expect(box().selectionStart).toBe('原来那句'.length)
    expect(trayNames()).toEqual(['shot.png'])
  })

  it('刷新后（本页没有任何发送记忆，记录里带附件）撤回：正文还原、附件按已上传条目放回，再发送不上传、路径与原记录一致', async () => {
    const path = '/ws/proj/.kite-uploads/shot.png'
    const rec = server({ deliveryId: 'd-old', text: '刷新前发的话', attachments: [{ kind: 'image', path, name: 'shot.png', mime: 'image/png', size: 3 }] })
    listMessages.mockResolvedValue({ items: [rec], pendingDeliveryCount: 0 })
    await mountPane()
    expect(bubbles()).toHaveLength(1)
    expect(withdrawBtn().exists()).toBe(true)

    cancelMessage.mockResolvedValue(undefined)
    listMessages.mockResolvedValue({ items: [{ ...rec, state: 'failed', outcome: 'failed', reason: 'canceled', attachments: undefined }], pendingDeliveryCount: 0 })
    await withdrawBtn().trigger('click')
    await vi.advanceTimersByTimeAsync(1000)
    await flushPromises()
    expect(box().value).toBe('刷新前发的话')
    expect(trayNames()).toEqual(['shot.png'])
    expect(bubbles()).toHaveLength(0)

    await w.get('[data-testid="chat-send"]').trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    expect(uploadSessionAttachment).toHaveBeenCalledTimes(0)
    const sent = (postStaged.mock.calls[0]![1] as { attachments: { path: string; name: string }[] }).attachments
    expect(sent.map((a) => a.path)).toEqual([path])
    expect(sent.map((a) => a.name)).toEqual(['shot.png'])
  })

  it('409 来不及：输入框与附件栏不变，气泡说「它已经读到，撤不回了」且不再有撤回按钮', async () => {
    await mountPane()
    await sendWithImage()
    const sentId = (postStaged.mock.calls[0]![1] as { id: string }).id
    // 撤回结果没确认：浮层说一句，气泡与撤回按钮原样。
    cancelMessage.mockRejectedValueOnce(new QueueWithdrawRefusedError('withdraw_unconfirmed'))
    await withdrawBtn().trigger('click')
    await flushPromises()
    expect(useToasts().items.value.at(-1)?.message).toBe('撤回结果还没确认。')
    expect(withdrawBtn().exists()).toBe(true)
    cancelMessage.mockRejectedValue(new WithdrawTooLateError())
    await withdrawBtn().trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(1000)
    await flushPromises()
    expect(cancelMessage).toHaveBeenCalledWith('s1', sentId)
    expect(box().value).toBe('')
    expect(trayNames()).toEqual([])
    expect(bubbles()).toHaveLength(1)
    expect(w.get('[data-testid="chat-user-delivery"]').text()).toContain('它已经读到，撤不回了')
    expect(withdrawBtn().exists()).toBe(false)
  })

  it('读回它已经送达：同样撤不回，不放回输入框', async () => {
    await mountPane()
    await sendWithImage()
    const sentId = (postStaged.mock.calls[0]![1] as { id: string }).id
    cancelMessage.mockResolvedValue(undefined)
    listMessages.mockResolvedValue({ items: [server({ deliveryId: sentId, state: 'done', outcome: 'delivered' })], pendingDeliveryCount: 0 })
    await withdrawBtn().trigger('click')
    await vi.advanceTimersByTimeAsync(1000)
    await flushPromises()
    expect(box().value).toBe('')
    expect(trayNames()).toEqual([])
  })
})

// 输入框里直接运行命令（判据 C10）：对话声明支持（features 含 conv.shell.v1）时，! 开头进命令模式——小签、附件置灰、
// Shift+Enter 不换行、多行发不出去；发出的正文原样就是 `!git status`，发出后对话里是命令块。不支持的对话没有命令模式，
// 这句照普通消息原样发出，并在输入框下面如实说一句。
describe('输入框里运行命令', () => {
  const claude = { ...session, agent: 'claude', vendor: 'claude-code' } as Session
  async function mountClaude(features: string[]) {
    seed({ vendor: 'claude-code', version: '1', supported: true, features })
    w = mount(ChatPane, { props: { session: claude }, global: { stubs: STUBS }, attachTo: document.body })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
  }
  const sentTexts = () => postStaged.mock.calls.map((c) => (c[1] as { text: string }).text)

  it('支持时进命令模式并原样发送；多行不能发；不支持时照普通消息发并提示一句', async () => {
    await mountClaude(['conv.nav.v1', 'conv.shell.v1'])
    expect(w.find('[data-testid="chat-composer-shell-mode"]').exists()).toBe(false)
    await type('!git status')
    expect(w.get('[data-testid="chat-composer-shell-mode"]').text()).toContain('命令')
    expect(w.get('[data-testid="chat-composer-shell-mode"]').text()).toContain('在这台电脑上运行，结果会显示在对话里')
    expect(w.get('[data-testid="chat-composer-attach"]').attributes('disabled')).toBeDefined()
    expect(w.find('[data-testid="chat-composer-shell-unsupported"]').exists()).toBe(false)

    // 命令只有一行：Shift+Enter 不换行（事件被拦下）。
    const shiftEnter = new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true, cancelable: true })
    box().dispatchEvent(shiftEnter)
    expect(shiftEnter.defaultPrevented).toBe(true)

    // 多行：说清只能一行，发送不可用。
    await type('!git status\ngit log')
    expect(w.get('[data-testid="chat-composer-shell-one-line"]').text()).toBe('命令只能写一行')
    expect(w.get('[data-testid="chat-send"]').attributes('disabled')).toBeDefined()

    // 单行：发送的正文恰好是 !git status，对话里画成命令块。
    await type('!git status')
    expect(w.get('[data-testid="chat-send"]').attributes('disabled')).toBeUndefined()
    await w.get('[data-testid="chat-send"]').trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    await flushPromises()
    expect(sentTexts()).toEqual(['!git status'])
    expect(w.get('[data-testid="chat-shell-command"]').text()).toBe('! git status')

    // 不支持的对话：没有命令模式；这句仍原样发出，并在输入框下面说一句。
    w.unmount()
    postStaged.mockClear()
    seed({ vendor: 'claude-code', version: '1', supported: true, features: ['conv.nav.v1'] })
    w = mount(ChatPane, { props: { session: claude }, global: { stubs: STUBS }, attachTo: document.body })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    await type('!git status')
    expect(w.find('[data-testid="chat-composer-shell-mode"]').exists()).toBe(false)
    expect(w.get('[data-testid="chat-composer-shell-unsupported"]').text()).toBe('这个智能体不能在对话里直接运行命令，这句会作为普通消息发送')
    await w.get('[data-testid="chat-send"]').trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    expect(sentTexts()).toEqual(['!git status'])
    expect(w.find('[data-testid="chat-shell"]').exists()).toBe(false)
  })
})

describe('缺密钥这一轮失败后', () => {
  it('气泡写失败、失败卡在、输入框是空的；填好密钥后一步重发（原消息只重发一次）', async () => {
    const pane = { ...session, agent: 'deepseek', vendor: 'deepseek' } as Session
    const T0 = Date.now() - 60_000
    useConvStore().entries[convKey('s1', 'live')]!.items = [
      { id: 't1', seq: 1, kind: 'turn', state: 'done', startedAt: T0 },
      { id: 'u1', seq: 2, kind: 'user', turn: 't1', text: 'hi', deliveryId: 'd1', at: T0 },
    ]
    useSessionPhaseStore().applyPhase({ sessionId: 's1', runId: 'r1', phase: 'turn_failed', waiting: false, code: 'key_missing', at: 1 } as SessionPhase)
    listMessages.mockResolvedValue({ items: [server({ deliveryId: 'd1', text: 'hi', state: 'failed', outcome: 'failed', reason: 'key_missing', createdAt: new Date(T0).toISOString() })], pendingDeliveryCount: 0 })
    w = mount(ChatPane, { props: { session: pane }, global: { stubs: STUBS }, attachTo: document.body })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    expect(w.get('[data-testid="chat-user"]').attributes('data-delivery')).toBe('failed')
    expect(w.find('[data-testid="chat-turn-failure"]').exists()).toBe(true)
    expect(box().value).toBe('')
    // 密钥还没填好：「再发一次」置灰并说明。
    expect(w.get('[data-testid="chat-user-retry"]').attributes('disabled')).toBeDefined()
    expect(w.get('[data-testid="chat-user-resend-needs-key"]').text()).toBe('填好密钥后再发')
    // 失败卡「去填写密钥」→ 保存成功 → 提示里「再发一次刚才那条」。
    await w.get('[data-testid="chat-turn-failure-action"]').trigger('click')
    const keys = useAgentKeyStore()
    expect(keys.dialog).toEqual({ agent: 'deepseek', intent: 'setup', expected: null, silent: true })
    await keys.onDialogDone()
    const saved = useToasts().items.value.at(-1)
    expect(saved?.action?.label).toBe('再发一次刚才那条')
    sendMessage.mockImplementation(async (_s: string, text: string, id: string) => server({ deliveryId: id, text }))
    saved!.action!.run()
    await flushPromises()
    expect(sendMessage).toHaveBeenCalledTimes(1)
    expect(sendMessage.mock.calls[0]!.slice(1, 2)).toEqual(['hi'])
    expect(sendMessage.mock.calls[0]![5]).toBe('d1')
  })
})

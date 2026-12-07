// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { convKey, useConvStore, type ConvSource } from '../../stores/conv'
import type { ConvItem, ConvSnapshot, ConvSupport } from '../../wire/events'
import type { Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'
import ChatComposer from './ChatComposer.vue'
import ChatStaged from './ChatStaged.vue'
import ChatRecordBar from '../history/ChatRecordBar.vue'
import { useSessionPhaseStore } from '../../stores/sessionPhase'
import { clearResume, markResumeStarted } from '../../composables/useConvPageState'
import { getDraft, putDraft } from '../../api/convApi'
import { fetchContinue } from '../../api/history'
import { listStoredAttachments } from '../../util/attachmentIdb'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { gunzipSync } from 'node:zlib'
const emptyRecord = JSON.parse(gunzipSync(readFileSync(resolve('src/components/chat/__fixtures__/codex-new-empty-record.json.gz'))).toString('utf8'))
const emptyRecordSnapshot = { ...newEmptySnapshot, items: emptyRecord.items, record: emptyRecord }
import newEmptySnapshot from './__fixtures__/codex-new-empty-snapshot.json'

const resumeMock = vi.hoisted(() => vi.fn())
vi.mock('../../api/convApi', async (orig) => ({ ...(await orig<typeof import('../../api/convApi')>()), getDraft: vi.fn(), putDraft: vi.fn(), listMessages: vi.fn(async () => ({ items: [], pendingDeliveryCount: 0 })) }))
vi.mock('../../api/history', async (orig) => ({ ...(await orig<typeof import('../../api/history')>()), fetchContinue: vi.fn() }))
vi.mock('../../util/attachmentIdb', async (orig) => ({ ...(await orig<typeof import('../../util/attachmentIdb')>()), listStoredAttachments: vi.fn(async () => []) }))
vi.mock('../../composables/useSessionActions', () => ({ useSessionActions: () => ({ resume: resumeMock }) }))

// 历史回看：source=record 的对话页只读。没有输入框 / 暂存条 / 停止键 / 子任务条，原来输入框的位置是记录栏；
// 提问卡只有终态、没有可点的选项；记录不完整时顶部有一句说明。续接后原生历史读不到时，直播页也有一句说明、不当成空白对话。
const STUBS = {
  ChatComposer: { name: 'ChatComposer', template: '<div data-testid="stub-composer" />' },
  ChatStaged: { name: 'ChatStaged', template: '<div data-testid="stub-staged" />' },
  ChatRecordBar: { name: 'ChatRecordBar', template: '<div data-testid="stub-record-bar" />' },
  SwitchModelPop: true,
  SwitchStatusBar: true,
  DraftConflictDialog: true,
  ConfirmDialog: true,
}

const session = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true } as unknown as Session

const user: ConvItem = { id: 'u1', seq: 1, kind: 'user', text: '帮我整理发布说明' } as ConvItem
const question: ConvItem = {
  id: 'q1', seq: 2, kind: 'waiting', waitKind: 'question', state: 'ended',
  questions: [{ text: '用哪个方案？', options: [{ label: '方案甲' }, { label: '方案乙' }] }],
} as ConvItem
const subtask: ConvItem = {
  id: 'a1', seq: 3, kind: 'action', actionKind: 'agent', tool: 'Agent', state: 'done',
  subtask: { title: '整理发布说明', state: 'running', startedAt: Date.now() - 5000 },
} as ConvItem

function seed(source: ConvSource, over: { record?: object | null; support?: ConvSupport | null; items?: ConvItem[] } = {}, id = 's1') {
  const conv = useConvStore()
  // 取快照要走连接：这里直接把已取到的样子放进去。
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey(id, source)] = {
    items: over.items ?? [user, question, subtask],
    epoch: 'e1', rev: 0, lastSeq: 3, live: null, olderSeq: 0,
    support: over.support === undefined ? { vendor: 'claude-code', version: '1', supported: true } : over.support,
    hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1,
    record: over.record === undefined ? null : (over.record as never),
    recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
const meta = (o: object = {}) => ({ version: 1, source: 'native', complete: true, startedAt: 1, endedAt: 2, outcome: {}, counts: { messages: 1, actions: 1, questions: 1, textBytes: 10 }, ...o })
const mountPane = (source: ConvSource) => {
  const pane = mount(ChatPane, { props: { session, source }, global: { stubs: STUBS } })
  return pane
}

const blankDraft = { text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }
beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  clearResume('s1')
  vi.mocked(getDraft).mockResolvedValue(blankDraft)
})
// 续接记号按会话编号放在模块里：上一个用例没卸掉的页面会替它清掉，所以每个用例结束都卸载。
enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())

describe('回看（source=record）', () => {
  it('没有输入框、暂存条；没有子任务条、子任务在正文有一行；输入框的位置是记录栏', async () => {
    seed('record', { record: meta() })
    const w = mountPane('record')
    await nextTick()
    expect(w.findComponent(ChatComposer).exists()).toBe(false)
    expect(w.findComponent(ChatStaged).exists()).toBe(false)
    expect(w.findComponent(ChatRecordBar).exists()).toBe(true)
    expect(w.find('[data-testid="chat-subtask-bar"]').exists()).toBe(false)
    expect(w.find('[data-testid="chat-stop"]').exists()).toBe(false)
    // 对话正文照常画（只读）：用户那句话在，子任务在派出的位置有一行。
    expect(w.text()).toContain('帮我整理发布说明')
    expect(w.find('[data-testid="chat-rows"] [data-testid="chat-subtask-line"]').exists()).toBe(true)
    // 点开子任务：对话已结束，只说一句「不在进行」，头部照常显示。
    await w.get('[data-testid="chat-rows"] [data-testid="chat-subtask-line"]').trigger('click')
    await flushPromises()
    expect(document.querySelector('[data-testid="subtask-dialog-why"]')?.textContent).toContain('这段对话不在进行')
    expect(document.querySelector('[data-testid="subtask-dialog-title"]')?.textContent).toBe('整理发布说明')
    w.unmount()
  })

  it('提问卡只有终态：没有可点的选项，也没有提交键', async () => {
    seed('record', { record: meta() })
    const w = mountPane('record')
    await nextTick()
    expect(w.find('[data-testid="chat-question-submit"]').exists()).toBe(false)
    expect(w.findAll('.cqc-opt').filter((b) => !(b.element as HTMLButtonElement).disabled)).toHaveLength(0)
  })

  it('记录不完整 / 只有终端文字：顶部各一句说明；完整的没有', async () => {
    seed('record', { record: meta({ complete: false }) })
    expect(mountPane('record').find('[data-testid="chat-record-note"]').attributes('data-note')).toBe('partial')
    setActivePinia(createPinia())
    seed('record', { record: meta({ source: 'legacy_text' }) })
    expect(mountPane('record').find('[data-testid="chat-record-note"]').attributes('data-note')).toBe('textOnly')
    setActivePinia(createPinia())
    seed('record', { record: meta() })
    expect(mountPane('record').find('[data-testid="chat-record-note"]').exists()).toBe(false)
  })

  it('对照：直播页有输入框，没有记录栏', async () => {
    seed('live')
    const w = mountPane('live')
    await nextTick()
    expect(w.findComponent(ChatComposer).exists()).toBe(true)
    expect(w.findComponent(ChatRecordBar).exists()).toBe(false)
    expect(w.find('[data-testid="chat-subtask-bar"]').exists()).toBe(true)
  })

  it('没说过话的对话回看显示还没有内容，不显示读不出来；真读不出来仍是失败并给重试', async () => {
    const snap = emptyRecordSnapshot as unknown as { items: ConvItem[]; support: ConvSupport; record: object }
    seed('record', { items: snap.items, support: snap.support, record: snap.record })
    const w = mountPane('record')
    await nextTick()
    expect(w.get('[data-testid="chat-empty"]').text()).toBe('这个对话还没有内容。')
    expect(w.find('[data-testid="chat-record-retry"]').exists()).toBe(false)
    expect(w.find('[data-testid="chat-record-blocked"]').exists()).toBe(false)
    w.unmount()
    seed('record', { record: meta() })
    const conv = useConvStore()
    const key = convKey('s1', 'record')
    conv.entries[key] = { ...conv.entries[key]!, hydrated: false, items: [], unavailable: 'record_failed' }
    const failed = mountPane('record')
    await nextTick()
    expect(failed.get('[data-testid="chat-record-blocked"]').text()).toContain('这段记录无法还原。')
    expect(failed.find('[data-testid="chat-record-retry"]').exists()).toBe(true)
  })

  it('结束时没发出去的内容在记录页可见，继续后回到输入框', async () => {
    const stored = { text: '', rev: 0 }
    vi.mocked(putDraft).mockImplementation(async (_s, d) => ({ ...blankDraft, text: (stored.text = d.text), rev: ++stored.rev }))
    vi.mocked(getDraft).mockImplementation(async () => ({ ...blankDraft, text: stored.text, rev: stored.rev }))
    vi.mocked(listStoredAttachments).mockResolvedValue([{ sessionId: 'sd', id: 'a1', order: 0, savedAt: Date.now(), file: new File(['x'], 'plan.png', { type: 'image/png' }) }])
    const composerStub = { name: 'ChatComposer', props: ['modelValue', 'att'], emits: ['update:modelValue'], template: '<div data-testid="stub-composer" />' }
    const stubs = { ...STUBS, ChatComposer: composerStub }
    // 在跑的对话（没有 running 就是已结束）；用单独的会话编号：附件回填只做一次，别的用例已经把 s1 回填过了。
    const liveSession = { ...session, id: 'sd', running: true } as unknown as Session
    const recordSession = { ...session, id: 'sd' } as unknown as Session
    // 直播页：用户打了一句没发，对话结束的那一刻（不等 800ms 的停顿保存）就存到服务端，只存一次。
    seed('live', { items: [user] }, 'sd')
    useSessionPhaseStore().phases.sd = { sessionId: 'sd', runId: 'r1', phase: 'ready', waiting: false, at: Date.now() }
    const live = mount(ChatPane, { props: { session: liveSession }, global: { stubs } })
    await flushPromises()
    live.findComponent(ChatComposer).vm.$emit('update:modelValue', '没发完的话')
    await nextTick()
    useSessionPhaseStore().phases.sd = { sessionId: 'sd', runId: 'r1', phase: 'ended', waiting: false, at: Date.now() }
    await flushPromises()
    expect(putDraft).toHaveBeenCalledTimes(1)
    expect(vi.mocked(putDraft).mock.calls[0]![1].text).toBe('没发完的话')
    live.unmount()
    expect(putDraft).toHaveBeenCalledTimes(1)
    // 记录页：标题、原文、附件名；能继续时说明 A，接不上时说明 B；英文界面全英文（原文是用户自己的话，不算）。
    const openRecord = async () => {
      setActivePinia(createPinia())
      seed('record', { record: meta() }, 'sd')
      const w = mount(ChatPane, { props: { session: recordSession, source: 'record' }, global: { stubs: { ...STUBS, ChatRecordBar: false } } })
      await flushPromises()
      return w
    }
    vi.mocked(fetchContinue).mockResolvedValue({ available: true })
    const can = await openRecord()
    expect(can.get('[data-testid="record-draft-title"]').text()).toBe('没发出去的内容')
    expect(can.get('[data-testid="record-draft-text"]').text()).toBe('没发完的话')
    expect(can.get('[data-testid="record-draft-files"]').text()).toBe('plan.png')
    expect(can.get('[data-testid="record-draft-hint"]').text()).toBe('继续这段对话后，会放回输入框')
    locale.value = 'en'
    await nextTick()
    const en = ['record-draft-title', 'record-draft-copy', 'record-draft-hint'].map((id) => can.get(`[data-testid="${id}"]`).text())
    expect(en).toEqual(['Not sent yet', 'Copy', 'It goes back into the message box when you continue this conversation'])
    can.unmount()
    locale.value = 'zh'
    vi.mocked(fetchContinue).mockResolvedValue({ available: false, reason: 'native_missing' })
    const cantContinue = await openRecord()
    expect(cantContinue.get('[data-testid="record-draft-hint"]').text()).toBe('这段对话接不上了，可以复制下来发到新对话里')
    cantContinue.unmount()
    // 续上：回到直播页，输入框原样放回原文，附件回填。
    setActivePinia(createPinia())
    seed('live', { items: [user] }, 'sd')
    useSessionPhaseStore().phases.sd = { sessionId: 'sd', runId: 'r1', phase: 'ready', waiting: false, at: Date.now() }
    const back = mount(ChatPane, { props: { session: liveSession }, global: { stubs } })
    await flushPromises()
    const composer = back.findComponent(ChatComposer)
    expect(composer.props('modelValue')).toBe('没发完的话')
    expect((composer.props('att') as { items: { value: unknown[] } }).items.value).toHaveLength(1)
  })
})

describe('续接后原生历史还读不到', () => {
  it('直播页不当成空白对话：写「正在恢复对话…」；读到内容后消失；记录页不出现', async () => {
    seed('live', { items: [], support: { vendor: 'codex', version: '1', supported: true, reason: 'native_history_unavailable' } })
    const w = mountPane('live')
    await nextTick()
    expect(w.get('[data-testid="chat-state"]').text()).toBe('正在恢复对话…')
    expect(w.find('[data-testid="chat-empty"]').exists()).toBe(false)
    expect(w.text()).not.toMatch(/native|history_unavailable/)

    clearResume('s1')
    setActivePinia(createPinia())
    seed('live', { items: [user], support: { vendor: 'codex', version: '1', supported: true } })
    expect(mountPane('live').find('[data-testid="chat-state"]').exists()).toBe(false)

    setActivePinia(createPinia())
    seed('record', { record: meta(), support: { vendor: 'codex', version: '1', supported: true, reason: 'native_history_unavailable' } })
    expect(mountPane('record').find('[data-testid="chat-state"]').exists()).toBe(false)
  })

  it('英文界面说英文，不混中文', async () => {
    locale.value = 'en'
    seed('live', { items: [], support: { vendor: 'codex', version: '1', supported: true, reason: 'native_history_unavailable' } })
    const w = mountPane('live')
    await nextTick()
    const text = w.get('[data-testid="chat-state"]').text()
    expect(text).toBe('Restoring this conversation…')
    expect(text).not.toMatch(/[一-鿿]/)
  })

  it('从点继续到首屏可读一直有字：恢复中→10 秒起带时长→60 秒超时；失败给原因和再试一次', async () => {
    vi.useFakeTimers()
    try {
      const conv = useConvStore()
      const sent: string[] = []
      conv.setTransport({ watch: () => {}, requestSnapshot: (_s, rid) => void sent.push(rid) })
      const tick = (ms = 10) => vi.advanceTimersByTimeAsync(ms)
      const phase = (p: 'preparing' | 'ready') => (useSessionPhaseStore().phases.s1 = { sessionId: 's1', runId: 'r1', phase: p, waiting: false, at: Date.now() })
      // 记录页点「继续」→ 页面换成直播页，对话启动中。
      vi.mocked(fetchContinue).mockResolvedValue({ available: true })
      resumeMock.mockResolvedValue(undefined)
      seed('record', { record: meta() })
      const bar = mount(ChatPane, { props: { session, source: 'record' }, global: { stubs: { ...STUBS, ChatRecordBar: false } } })
      await tick()
      await bar.get('[data-testid="chat-record-continue"]').trigger('click')
      bar.unmount()
      setActivePinia(createPinia())
      useConvStore().setTransport({ watch: () => {}, requestSnapshot: (_s, rid) => void sent.push(rid) })
      phase('preparing')
      const w = mount(ChatPane, { props: { session }, global: { stubs: STUBS } })
      await tick()
      const text = () => w.get('[data-testid="chat-state"]').text()
      expect(text()).toBe('正在恢复对话…')
      await tick(10_000)
      expect(text()).toBe('正在恢复对话… 已等 10 秒')
      await tick(50_000)
      expect(w.get('[data-testid="chat-resume-slow"]').text()).toContain('已等 60 秒')
      expect(w.get('[data-testid="chat-resume-slow"]').text()).toContain('恢复用的时间比平时长。可以继续等，也可以在终端里看看它现在的样子。')
      expect(w.get('[data-testid="chat-resume-terminal"]').text()).toBe('在终端里查看')
      // 就绪后第一批条目到了：恢复结束，回到普通对话，任何时刻对话区都不是空白。
      phase('ready')
      await tick()
      expect(sent.length).toBeGreaterThan(0)
      useConvStore().onSnapshot({ ...(newEmptySnapshot as unknown as ConvSnapshot), sessionId: 's1', requestId: sent[sent.length - 1], items: [user] })
      await nextTick()
      expect(w.find('[data-testid="chat-state"]').exists()).toBe(false)
      expect(w.find('[data-testid="chat-resume-slow"]').exists()).toBe(false)
      expect(w.text()).toContain('帮我整理发布说明')
      w.unmount()

      // 失败：relay 带回原因码，页面说原因并给「再试一次」，点它再发一次续接。
      setActivePinia(createPinia())
      seed('record', { record: meta(), items: [] })
      markResumeStarted('s1')
      const failedSession = { ...session, resumeFailure: 'native_missing' } as unknown as Session
      const f = mount(ChatPane, { props: { session: failedSession, source: 'record' }, global: { stubs: STUBS } })
      await tick()
      expect(f.get('[data-testid="chat-resume-failed"]').text()).toContain('没能恢复这段对话。那台电脑上已经没有这段对话的记录，接不上了。')
      expect(f.get('[data-testid="chat-resume-retry"]').text()).toBe('再试一次')
      expect(f.find('[data-testid="chat-empty"]').exists()).toBe(false) // 恢复失败时不再写「还没有内容 / 说点什么吧」
      locale.value = 'en'
      await nextTick()
      expect(f.get('[data-testid="chat-resume-failed"]').text()).not.toMatch(/[一-鿿]/)
      locale.value = 'zh'
      await f.get('[data-testid="chat-resume-retry"]').trigger('click')
      expect(resumeMock).toHaveBeenCalledTimes(2)
      expect(f.find('[data-testid="chat-resume-failed"]').exists()).toBe(false)
    } finally {
      vi.useRealTimers()
    }
  })
})


describe('旧记录整理失败', () => {
  it.each([['zh', '这段记录无法还原。'], ['en', 'This record cannot be restored.']] as const)('失败和删除分开显示（%s）', async (lang, expected) => {
    locale.value = lang
    seed('record', { items: [] })
    const e = useConvStore().entries[convKey('s1', 'record')]!
    e.unavailable = 'record_failed'
    const w = mountPane('record')
    await nextTick()
    const blocked = w.get('[data-testid="chat-record-blocked"]')
    expect(blocked.attributes('data-state')).toBe('failed')
    expect(blocked.text()).toContain(expected)
    expect(blocked.text()).not.toMatch(/已经删除|has been deleted/)
    const store = useConvStore()
    const key = convKey('s1', 'record')
    store.entries[key] = { ...store.entries[key]!, unavailable: 'record_missing' }
    await nextTick()
    expect(blocked.attributes('data-state')).toBe('gone')
    expect(blocked.text()).toContain(lang === 'zh' ? '这条记录已经删除了。' : 'This record has been deleted.')
  })
})

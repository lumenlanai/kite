// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installFakeLayout } from '../../test/fakeLayout'
import { locale } from '../../i18n'
import { convKey, useConvStore, type SnapshotWindow } from '../../stores/conv'
import { useSessionPhaseStore } from '../../stores/sessionPhase'
import { agentWorkStatus } from '../../stores/agentWork'
import ChatView from './ChatView.vue'
import type { ConvItem } from '../../wire/events'
import type { ModelStopView, Session } from '../../wire/view'
import { kite } from '../../api/ws'
import { setAgentDisplays } from '../../util/agentDisplay'
import { useFleetStore } from '../../stores/fleet'
import { fixtureMachine } from '../../test/fleetFixture'
import ChatPane from './ChatPane.vue'
import brandMarkSrc from '../../../shared/kite-mark.svg'
import shellFrames from './testdata/claude-background-shells-frames.json'

// 压缩上下文的提示走帧入口：对话快照里这一轮（或空闲时的对话）带 compacting，底部那一行改写成「正在压缩上下文」；
// 原生结束的增量帧把标记撤掉，那一行回到「正在工作」，对话流里多一条「上下文已压缩」。
const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const session = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session
const since = () => new Date(Date.now() - 12_000).toISOString()
const turnItem = (over: Partial<ConvItem> = {}): ConvItem => ({ id: 't1', seq: 1, kind: 'turn', state: 'running', startedAt: Date.now() - 60_000, ...over })
const items = (turn: ConvItem): ConvItem[] => [
  turn,
  { id: 'u1', seq: 2, kind: 'user', turn: 't1', text: '整理一下登录流程', source: 'kite', sender: { kind: 'user' } },
  { id: 'a1', seq: 3, kind: 'text', turn: 't1', text: '好的，我先读一遍。' },
]

let layout: ReturnType<typeof installFakeLayout> | null = null
let w: VueWrapper
function seed(list: ConvItem[], compacting?: { since: string; source: 'hook' }, sid = 's1') {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey(sid, 'live')] = {
    items: list, epoch: 'e1', rev: 0, lastSeq: list.length, live: null, ...(compacting ? { compacting } : {}), olderSeq: 0,
    support: { vendor: 'claude-code', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
  return conv
}
const working = () => w.find('[data-testid="chat-working"]')
async function mountPane(id = 's1') {
  w = mount(ChatPane, { props: { session: { ...session, id } }, global: { stubs: STUBS }, attachTo: document.body })
  await flushPromises()
}

beforeEach(() => {
  layout = installFakeLayout({ height: 600, width: 1280, gutterWidth: 200, rowHeight: () => 40 })
  setActivePinia(createPinia())
  locale.value = 'zh'
})
afterEach(() => {
  w?.unmount()
  layout?.restore()
  layout = null
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('压缩上下文的提示', () => {
  it('压缩中的帧把底部那一行改成正在压缩，原生结束后换成已压缩备注', async () => {
    const conv = seed(items(turnItem({ compacting: { since: since(), source: 'hook' } })))
    await mountPane()
    expect(working().exists()).toBe(true)
    expect(working().text()).toMatch(/^正在压缩上下文 · /)
    expect(working().attributes('data-compacting')).toBe('true')
    // 压缩中的标记是状态行里同一只风筝换了姿态（身子 + 尾巴两张品牌 mark，括线在附件层），不是另一个组件。
    const kite = working().find('[data-testid="chat-status-kite"]')
    expect(kite.attributes('data-state')).toBe('compacting')
    expect(kite.attributes('aria-hidden')).toBe('true')
    expect(kite.findAll('img').map((i) => i.attributes('src'))).toEqual([brandMarkSrc, brandMarkSrc])
    const first = kite.element
    expect(working().find('.chv-pulse').exists()).toBe(false)

    // 原生结束：这一轮的压缩标记撤掉，随后对话流里多一条备注。
    conv.onEvent({ sessionId: 's1', epoch: 'e1', rev: 1, op: 'upsert', item: turnItem() })
    conv.onEvent({ sessionId: 's1', epoch: 'e1', rev: 2, op: 'upsert', item: { id: 'n1', seq: 4, kind: 'note', noteKind: 'compacted', turn: 't1' } })
    await flushPromises()
    expect(working().text()).toMatch(/^正在工作 · /)
    expect(working().attributes('data-compacting')).toBeUndefined()
    expect(working().find('[data-testid="chat-status-kite"]').attributes('data-state')).toBe('working')
    expect(working().find('[data-testid="chat-status-kite"]').element).toBe(first) // 换姿态，不重挂
    expect(working().find('.chv-pulse').exists()).toBe(false)
    expect(w.text()).toContain('上下文已压缩')

    // 空闲时手动压缩（没有一轮开着）也有这一行，压缩结束的增量帧把它撤掉。
    w.unmount()
    setActivePinia(createPinia())
    const idle = seed(items(turnItem({ state: 'done', endedAt: Date.now() - 30_000, durationMs: 30_000 })), { since: since(), source: 'hook' })
    await mountPane()
    expect(working().text()).toMatch(/^正在压缩上下文 · /)
    expect(working().attributes('data-compacting')).toBe('true')

    idle.onEvent({ sessionId: 's1', epoch: 'e1', rev: 1, op: 'compacting' })
    await flushPromises()
    expect(working().exists()).toBe(false)
  })
})

it('一轮停在等你时状态行的风筝停稳，答完回到飞行（同一只）', async () => {
  const ask: ConvItem = { id: 'q1', seq: 4, kind: 'waiting', turn: 't1', waitKind: 'question', state: 'open', menuId: 'q1', prompt: '', questions: [{ header: '', text: '用哪个库？', options: [{ index: 0, label: 'A' }, { index: 1, label: 'B' }] }] }
  const conv = seed([...items(turnItem()), ask])
  await mountPane()
  expect(working().text()).toMatch(/^在等你选择/)
  const kite = () => working().find('[data-testid="chat-status-kite"]')
  expect(kite().attributes('data-state')).toBe('waiting')
  const first = kite().element
  expect(working().find('.chv-pulse').exists()).toBe(false)

  // 等待项答完：回到「正在工作」，还是同一只风筝。
  conv.onEvent({ sessionId: 's1', epoch: 'e1', rev: 1, op: 'upsert', item: { ...ask, state: 'answered' } })
  await flushPromises()
  expect(working().text()).toMatch(/^正在工作 · /)
  expect(kite().attributes('data-state')).toBe('working')
  expect(kite().element).toBe(first)
  expect(working().find('.chv-pulse').exists()).toBe(false)
})

it('答完后后台还在跑：relay 推来的阶段帧（录制）把最近一轮的结尾改成后台任务数，全部结束后回原样', async () => {
  const sid = shellFrames.frames[0]!.payload.sessionId
  const done = turnItem({ state: 'done', endedAt: Date.now() - 30_000, durationMs: 6000 })
  seed([turnItem({ id: 't0', seq: 0, state: 'done', endedAt: Date.now() - 90_000, durationMs: 6000 }), ...items(done)], undefined, sid)
  await mountPane(sid)
  const ends = () => w.findAll('[data-testid="chat-turn-end"]')
  const before = ends().map((e) => e.text())
  expect(before).toHaveLength(2)
  expect(before[1]).toMatch(/ · 用时 6 秒$/)
  const ended = (tail: string) => before[1]!.replace('用时 6 秒', tail) // 结束时间照旧在前面，只换后半句
  const relay = async (i: number) => {
    ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify(shellFrames.frames[i]))
    await flushPromises()
  }
  await relay(0)
  expect(ends()[1]!.text()).toBe(ended('答完了，还有 2 个后台任务在跑'))
  expect(ends()[1]!.find('.chv-pulse').exists()).toBe(true)
  expect(ends()[0]!.text()).toBe(before[0])
  await relay(1)
  expect(ends()[1]!.text()).toBe(ended('答完了，还有 1 个后台任务在跑'))
  locale.value = 'en'
  await flushPromises()
  expect(ends()[1]!.text()).toMatch(/ · Replied · 1 background task still running$/)
  locale.value = 'zh'
  await relay(2)
  expect(ends().map((e) => e.text())).toEqual(before)
  expect(w.find('[data-testid="chat-turn-end"] .chv-pulse').exists()).toBe(false)
  // 成员在等观察：最近一轮的结尾原位改说在等观察结果（行数不变）；清空后回原样。
  const push = async (rev: number, watches: object[], pendingWakes = 0) => {
    ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'session.watchlist', payload: { sessionId: sid, rev, watches, timers: [], pendingWakes } }))
    await flushPromises()
  }
  await push(1, [{ id: 'w_1', label: '构建', state: 'running', deadlineAt: new Date().setHours(9, 5, 0, 0) }])
  expect(ends()).toHaveLength(2)
  expect(ends()[1]!.text()).toBe(ended('这一轮答完了，在等观察结果（最晚 09:05）'))
  const mark = () => ends()[1]!.element.querySelector('[data-testid="hold-mark"]')?.getAttribute('data-hold')
  expect(mark()).toBe('watching')
  // 后台又有任务在跑、同时还在等：照样是等待图标，不是原来的点。
  const last = shellFrames.frames[2]!.payload
  const shells = async (n: number, after: number) => {
    ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'session.phase', payload: { ...last, backgroundShells: n, at: last.at + after } }))
    await flushPromises()
  }
  await shells(1, 1)
  expect([mark(), ends()[1]!.find('.chv-pulse').exists()]).toEqual(['watching', false])
  await shells(0, 2)
  await push(2, [{ id: 'w_1', label: '构建', state: 'paused', paused: true, deadlineAt: 1 }])
  expect([mark(), ends()[1]!.text()]).toEqual(['paused', ended('这一轮答完了，观察停住了，等它决定')])
  await push(3, [], 1)
  expect([mark(), ends()[1]!.text()]).toEqual(['handoff', ended('这一轮答完了，观察有结果了，等它接手')])
  expect(ends()[0]!.find('[data-testid="hold-mark"]').exists()).toBe(false)
  await push(4, [])
  expect(ends().map((e) => e.text())).toEqual(before)
})

it('登录失效停下：状态行不再写正在工作，停下那一轮写原因和登录入口', async () => {
  seed(items(turnItem({ state: 'done', endedAt: Date.now() - 5000, durationMs: 55_000, endReason: 'model_error' })))
  setAgentDisplays([{ name: 'claude', vendor: 'claude-code', display: 'Claude Code' }])
  useFleetStore().machines = [fixtureMachine()]
  const stop: ModelStopView = { at: new Date().toISOString(), vendor: 'claude-code', class: 'general', code: 'login' }
  const stopped = (modelStop: ModelStopView) => ({ ...session, modelStop })
  // relay 对带 ModelStop 的 turn.done 给的阶段是 turn_failed + completed。
  useSessionPhaseStore().applyPhase({ sessionId: 's1', runId: 'r1', phase: 'turn_failed', code: 'completed', waiting: false, at: 1 })
  w = mount(ChatPane, { props: { session: stopped(stop) }, global: { stubs: STUBS }, attachTo: document.body })
  await flushPromises()
  expect(working().exists()).toBe(false)
  expect(w.find('[data-testid="chat-turn-failure"]').exists()).toBe(false)
  // 名字与登录方式都来自后台：显示名登记表里的 Claude Code，加这一家上报的 login（tui + /login）。
  expect(w.find('[data-testid="model-stop-reason"]').text()).toBe('这台电脑上的 Claude Code 需要重新登录，这一轮停下了。\n打开终端，输入 /login 按提示登录，登录好后再发一条消息就能继续。')
  expect(agentWorkStatus(stopped(stop))).toBe('stopped')
  await w.find('[data-testid="model-stop-terminal"]').trigger('click')
  expect(w.findComponent(ChatView).emitted('geek')).toHaveLength(1)

  await w.setProps({ session: stopped({ ...stop, code: 'quota', limit: 'usage', resumeAt: new Date(Date.now() + 3 * 3_600_000).toISOString() }) })
  expect(w.find('[data-testid="model-stop-reason"]').text()).toMatch(/用量到上限了，预计 .+ 恢复/)
  expect(w.find('[data-testid="model-stop-terminal"]').exists()).toBe(false)

  // 下一轮已经开跑：阶段帧（更新）说 turn_running，侧栏不再写「停下了」，快照里的 modelStop 还在；没有 modelStop、帧说 turn_failed 就是出错。
  const phases = useSessionPhaseStore()
  phases.applyPhase({ sessionId: 's1', runId: 'r1', phase: 'turn_running', waiting: false, at: 2 })
  expect(agentWorkStatus(stopped(stop))).toBe('working')
  phases.applyPhase({ sessionId: 's1', runId: 'r1', phase: 'turn_failed', code: 'completed', waiting: false, at: 3 })
  expect(agentWorkStatus(session)).toBe('failed')
})

it('尾巴没到时，阶段在跑就有状态行；补齐中有同步浮层，补不上给重试', async () => {
  vi.useFakeTimers()
  try {
    // store 用真的，传输用假的：首屏回库里读出的一份（最后一条是上一轮的结束线），电脑上的尾巴一直不回。
    const conv = useConvStore()
    const requests: { requestId: string; window?: SnapshotWindow }[] = []
    conv.setTransport({ watch: () => {}, requestSnapshot: (_sid, requestId, window) => void requests.push({ requestId, window }) })
    w = mount(ChatPane, { props: { session }, global: { stubs: STUBS }, attachTo: document.body })
    await vi.advanceTimersByTimeAsync(10)
    const done = turnItem({ state: 'done', endedAt: Date.now() - 30_000, durationMs: 30_000 })
    conv.onSnapshot({ requestId: requests[0]!.requestId, sessionId: 's1', epoch: 'e1', rev: 1, lastSeq: 3, support: { vendor: 'claude-code', version: '1', supported: true }, items: items(done), stored: true, storedThrough: 3, compacting: null })
    await nextTick()
    const pill = () => w.find('[data-testid="chat-sync-pill"]')
    const tails = () => requests.filter((r) => r.window?.tail)
    expect(working().exists()).toBe(false)
    expect(pill().exists()).toBe(false)

    // 1. 阶段推成「进行中」，这一轮的条目还没到：状态行就在，只说「正在工作」。
    useSessionPhaseStore().applyPhase({ sessionId: 's1', runId: 'r1', phase: 'turn_running', waiting: false, at: 1 })
    await nextTick()
    expect(working().exists()).toBe(true)
    expect(working().text()).toBe('正在工作')

    // 2. 补齐满 400ms：同步浮层出现。
    await vi.advanceTimersByTimeAsync(300)
    expect(pill().exists()).toBe(false)
    await vi.advanceTimersByTimeAsync(150)
    expect(pill().attributes('data-state')).toBe('pending')
    expect(pill().text()).toBe('正在加载最新内容…')

    // 3. 尾巴三次都没有回音：落成补不上，给「重试」；点了再要一次尾巴。
    await vi.advanceTimersByTimeAsync(80_000)
    expect(tails()).toHaveLength(3)
    expect(pill().attributes('data-state')).toBe('failed')
    expect(pill().text()).toContain('最新内容没加载出来')
    const retry = w.find('[data-testid="chat-sync-retry"]')
    expect(retry.text()).toBe('重试')
    await retry.trigger('click')
    await vi.advanceTimersByTimeAsync(10)
    expect(tails()).toHaveLength(4)

    // 4. 离开尾部（detached）时没有浮层。
    await vi.advanceTimersByTimeAsync(500)
    expect(pill().exists()).toBe(true)
    conv.entries[convKey('s1', 'live')] = { ...conv.entries[convKey('s1', 'live')]!, detached: true, newerSeq: 3 }
    await nextTick()
    expect(pill().exists()).toBe(false)
  } finally {
    vi.useRealTimers()
  }
})

// @vitest-environment jsdom
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { expect, it, vi } from 'vitest'
import { kite } from '../../api/ws'
import SessionStage from '../SessionStage.vue'
import { locale } from '../../i18n'
import { useFleetStore } from '../../stores/fleet'
import { useSessionStore } from '../../stores/session'
import { useUiModeStore } from '../../stores/uiMode'
import type { Session } from '../../wire/view'
import CompanionTaskPanel from './CompanionTaskPanel.vue'
import shellFrames from '../chat/testdata/claude-background-shells-frames.json'
import memberSessions from './testdata/member-sessions.json'
import TaskConversationList from './TaskConversationList.vue'
import CompanionHead from './CompanionHead.vue'
import WatchHoldsChip from './WatchHoldsChip.vue'
import { useToasts } from '../../composables/useToast'
import MemberAlertsRow from './MemberAlertsRow.vue'
import * as memberEvents from '../../api/memberEvents'
import { getActionGrant } from '../../api/actionGrant'
import { useAgentWorkStore } from '../../stores/agentWork'

vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
// 派活授权只在这条用例里用真实组件，读取走计数桩；别的用例里它仍被整体替换。
vi.mock('../../api/actionGrant', async (orig) => ({ ...(await orig<object>()), getActionGrant: vi.fn(async () => null) }))

// 经网页连接的真实帧入口收一帧 relay 推来的帧。
async function relay(frame: unknown) {
  ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify(frame))
  await flushPromises()
}

// 成员对话的「关闭对话」在页头：对话模式与极客模式同一处入口，舞台上不再重复；确认后只关这一路。
const TerminalStub = { name: 'TerminalView', template: '<div />', setup: (_: unknown, { expose }: { expose: (o: object) => void }) => expose({ refit: () => {}, focus: () => {} }) }
const STUBS = {
  TerminalView: TerminalStub, AttachPip: true, TermInputRecovery: true, DeliveryNotice: true, LoginHelpDialog: true, PopupMenu: true,
  ChatPane: true, SessionAside: true, AnchoredPopover: true, AgentQuotaChip: true, ActionGrantChip: true, ActionConcurrencyChip: true,
}
const base = { machineId: 'm1', agent: 'codex', vendor: 'codex', workspace: '/w/kite', kind: 'agent', tui: true, startedAt: '2026-11-09T00:00:00Z', updatedAt: '2026-11-09T00:00:00Z' }
function mk(id: string, role: 'main' | 'member', extra: object = {}): Session {
  return { ...base, id, running: true, task: { id: 'tk_1', role, codename: 'KD', lane: id }, ...extra } as unknown as Session
}
function setup(sessions: Session[], sessionId: string) {
  setActivePinia(createPinia())
  locale.value = 'zh'
  vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
  const kill = vi.spyOn(kite, 'killSession').mockImplementation(() => 'r1')
  useFleetStore().sessions = sessions
  const w = mount(CompanionTaskPanel, { props: { groupKey: 'task:tk_1', sessionId }, global: { stubs: STUBS } })
  return { w, kill }
}
const closeBtns = (w: ReturnType<typeof setup>['w']) => w.findAll('[data-testid="companion-close"]')

it('成员代号在侧栏、页头和动态中独立显示，已结束成员仍显示，主持与单独对话不加代号', async () => {
  const sessions = memberSessions.sessions as unknown as Session[]
  const [active, ended, plain, host] = sessions as [Session, Session, Session, Session]
  const { w } = setup(sessions, active.id)
  const group = useAgentWorkStore().groups.find((g) => g.taskId === active.task!.id)!
  const list = mount(TaskConversationList, { props: { group, selectedId: ended.id } })
  const row = list.find(`[data-session-row="${active.id}"]`)
  expect(row.find('[data-testid="session-lane"] [data-tag]').text()).toBe('[P271]')
  expect(row.find('.tt-row-name').text()).toBe(active.title)
  expect(list.find(`[data-session-row="${ended.id}"] [data-testid="session-lane"] [data-tag]`).text()).toBe('[YDX]')
  expect(list.find('[data-testid="task-main"] [data-testid="session-lane"]').exists()).toBe(false)
  for (const lang of ['zh', 'en'] as const) {
    locale.value = lang
    for (const s of sessions) {
      const head = mount(CompanionHead, { props: { group, session: s, role: s.task?.role === 'member' ? 'member' : 'main' }, global: { stubs: STUBS } })
      const tag = head.find('[data-testid="companion-head-title"] [data-testid="session-lane"] [data-tag]')
      expect(tag.exists()).toBe(s === active || s === ended)
      if (tag.exists()) expect(tag.text()).toBe(`[${s.task!.lane}]`)
      head.unmount()
    }
  }
  vi.spyOn(memberEvents, 'getMemberEvents').mockResolvedValue({ prefs: { taskId: group.taskId!, events: [], intervalSeconds: 60, stalledSeconds: 600 }, cursor: '1', hasMore: false, pending: [], events: [
    { cursor: '1', sessionId: active.id, kind: 'session.stalled_by_model', at: active.updatedAt, detail: { title: active.title } },
    { cursor: '2', sessionId: ended.id, kind: 'session.stalled_by_model', at: ended.updatedAt, detail: { title: ended.title } },
    { cursor: '3', sessionId: plain.id, kind: 'session.stalled_by_model', at: plain.updatedAt, detail: { title: plain.title } },
  ] })
  const alerts = mount(MemberAlertsRow, { props: { taskId: group.taskId!, writable: false } })
  await flushPromises()
  const stops = alerts.findAll('[data-testid="aov-member-stop"]')
  expect(stops[0]!.find('[data-testid="session-lane"]').exists()).toBe(false)
  expect(stops[1]!.find('[data-testid="session-lane"] [data-tag]').text()).toBe('[YDX]')
  expect(stops[2]!.find('[data-testid="session-lane"] [data-tag]').text()).toBe('[P271]')
  expect(stops[2]!.find('[data-testid="aov-member-stop-name"]').text()).toBe(active.title)
  expect(host.task!.role).toBe('main')
  alerts.unmount(); list.unmount(); w.unmount(); vi.restoreAllMocks(); locale.value = 'zh'
})

it('两种模式下关闭入口只有页头一个，各状态的显示与可用符合约定', async () => {
  const live = [mk('host', 'main'), mk('m1', 'member'), mk('m-off', 'member', { running: false, suspendedAt: '2026-11-09T01:00:00Z' }), mk('m-end', 'member', { running: false, endedAt: '2026-11-09T01:00:00Z' })]
  const { w } = setup(live, 'm1')
  for (const mode of ['easy', 'geek'] as const) {
    useUiModeStore().mode = mode
    await flushPromises()
    expect(closeBtns(w)).toHaveLength(1)
    expect(w.find('[data-testid="session-kill-action"]').exists()).toBe(false)
    expect(closeBtns(w)[0]!.text()).toBe('关闭对话')
    expect(closeBtns(w)[0]!.attributes('disabled')).toBeUndefined()
  }
  // 额度与上下文：成员和主持一样显示；没报上下文就不写；交接只属主持；已结束的、命令行会话不显示。
  const group = useAgentWorkStore().groups.find((g) => g.taskId === 'tk_1')!
  const headOf = (session: Session, role: 'main' | 'member' | 'former') => {
    const head = mount(CompanionHead, { props: { group, session, role }, global: { stubs: STUBS } })
    const got = [head.find('agent-quota-chip-stub').exists(), head.find('[data-testid="companion-context"]').exists() ? head.get('.ch-ctx-full').text() : '', head.find('[data-testid="companion-handoff"]').exists()]
    head.unmount()
    return got
  }
  const context = { used: 92_000, window: 200_000, at: '2026-11-09T00:00:00Z' }
  expect(headOf(mk('host', 'main', { context }), 'main')).toEqual([true, '上下文 46%', true])
  expect(headOf(mk('m1', 'member', { context }), 'member')).toEqual([true, '上下文 46%', false])
  expect(headOf(mk('m1', 'member'), 'member')).toEqual([true, '', false])
  expect(headOf(mk('m-end', 'member', { context, running: false, endedAt: '2026-11-09T01:00:00Z' }), 'member')).toEqual([false, '', false])
  expect(headOf(mk('m-sh', 'member', { context, kind: 'shell' }), 'member')).toEqual([false, '', false])
  expect(headOf(mk('old', 'main', { context }), 'former')[0]).toBe(false)
  // FX5：对话模式页头有「换成极客模式」（与极客模式同一个切换函数）；没有终端的 DeepSeek 结构化对话不给。
  const choose = vi.spyOn(useUiModeStore(), 'choose').mockResolvedValue(true)
  const machineWith = (terminal: boolean) => [{ id: 'm1', online: true, agents: [{ name: 'codex', conversation: { supported: true, features: ['conv.page.v1'] }, terminal }] }] as never
  useFleetStore().machines = machineWith(true)
  useUiModeStore().mode = 'easy'
  await flushPromises()
  expect(w.get('[data-testid="head-to-geek"]').text()).toBe('换成极客模式')
  await w.get('[data-testid="head-to-geek"]').trigger('click')
  expect(choose).toHaveBeenCalledWith('geek')
  useFleetStore().machines = machineWith(false)
  await flushPromises()
  expect(w.find('[data-testid="head-to-geek"]').exists()).toBe(false)
  useFleetStore().machines = []
  useUiModeStore().mode = 'geek'
  await flushPromises()
  // 舞台自己的页头也没有「关闭对话」。
  expect(mount(SessionStage, { props: { session: live[1]! }, global: { stubs: STUBS } }).find('[data-testid="session-kill-action"]').exists()).toBe(false)

  const store = useSessionStore()
  const phases = [['waiting', '等待终端确认…', true], ['unconfirmed', '结果未确认', false], ['failed', '关闭失败，重试', false]] as const
  for (const [phase, text, disabled] of phases) {
    store.killStates.m1 = { requestId: 'r1', phase, message: '没关成' }
    await flushPromises()
    expect(closeBtns(w)[0]!.text()).toBe(text)
    expect(closeBtns(w)[0]!.attributes('disabled') !== undefined).toBe(disabled)
  }
  expect(closeBtns(w)[0]!.attributes('title')).toBe('没关成')
  delete store.killStates.m1

  await w.setProps({ sessionId: 'm-off' })
  expect(closeBtns(w)[0]!.attributes('disabled')).toBeDefined()
  expect(closeBtns(w)[0]!.attributes('title')).toBe('这台电脑现在不在线，连上后才能关闭')
  await w.setProps({ sessionId: 'm-end' })
  expect(closeBtns(w)).toHaveLength(0)
  await w.setProps({ sessionId: 'host' })
  expect(closeBtns(w)).toHaveLength(0)

  // 成员在等观察：页头元信息行多一枚「等待中 n」胶囊（行内小标，浮层另测）；清空帧到了就没有。
  const shown = w.props('sessionId') as string
  const hold = (rev: number, watches: object[]) => relay({ type: 'session.watchlist', payload: { sessionId: shown, rev, watches, timers: [], pendingWakes: 0 } })
  expect(w.find('[data-testid="watch-holds-chip"]').exists()).toBe(false)
  await hold(1, [{ id: 'w_1', label: 'a', state: 'running', deadlineAt: 1 }])
  expect(w.get('[data-testid="watch-holds-chip"]').text()).toBe('等待中 1')
  await hold(2, [])
  expect(w.find('[data-testid="watch-holds-chip"]').exists()).toBe(false)

  // 答完了、终端里后台还有任务在跑（C17）：relay 推来的阶段帧（录制）2 → 1 → 0。状态签写「后台在跑」，等你优先，数变 0 回「已完成这一轮」；
  // 会话快照里没有这个数，读到的是帧里的；中英各一遍。
  const sid = shellFrames.frames[0]!.payload.sessionId
  const answered = (extra: object = {}) => [mk('host', 'main'), mk('m1', 'member'), mk(sid, 'member', { phase: 'ready', phaseAt: 1, ...extra })]
  useFleetStore().sessions = answered()
  await w.setProps({ sessionId: sid })
  const tag = () => w.find('[data-testid="companion-head-status"]').attributes('aria-label')
  const mark = () => w.get('[data-testid="companion-head-status"]').element.querySelector('[data-testid="hold-mark"]')?.getAttribute('data-hold')
  expect(tag()).toBe('已完成这一轮')
  await relay(shellFrames.frames[0])
  expect([mark(), tag()]).toEqual(['background', '后台在跑'])
  useFleetStore().sessions = answered({ blocked: true })
  await flushPromises()
  expect(tag()).toBe('等你')
  useFleetStore().sessions = answered()
  await relay(shellFrames.frames[1])
  expect(tag()).toBe('后台在跑')
  locale.value = 'en'
  await flushPromises()
  expect(tag()).toBe('Running in background')
  locale.value = 'zh'
  await relay(shellFrames.frames[2])
  expect([mark(), tag()]).toEqual([undefined, '已完成这一轮'])
  // 页头的点原位换成等待图标，读屏说出在等什么；直接切到结果已到的对话不弹，回来还是原来那一种。
  const pops: unknown[] = []
  Object.defineProperty(Element.prototype, 'animate', { configurable: true, value(this: HTMLElement) { if (this.dataset.hold) pops.push(this); return new EventTarget() } })
  const wait = (sessionId: string, rev: number, watches: object[], pendingWakes: number) => relay({ type: 'session.watchlist', payload: { sessionId, rev, watches, timers: [], pendingWakes } })
  await relay({ type: 'session.phase', payload: { sessionId: 'm1', runId: 'r1', phase: 'ready', waiting: false, at: 1 } })
  await wait('m1', 9, [], 1)
  await wait(sid, 1, [{ id: 'w_1', label: 'a', state: 'running', deadlineAt: 1 }], 0)
  expect([mark(), tag()]).toEqual(['watching', '已完成这一轮 · 等观察结果'])
  await relay(shellFrames.frames[0]) // 后台还在跑、同时在等：图标照旧
  expect([mark(), tag()]).toEqual(['watching', '后台在跑 · 等观察结果'])
  await relay(shellFrames.frames[2])
  await w.setProps({ sessionId: 'm1' })
  expect([mark(), pops.length]).toEqual(['handoff', 0])
  await w.setProps({ sessionId: sid })
  await wait(sid, 2, [], 1)
  expect([mark(), pops.length]).toEqual(['handoff', 1])
  await wait(sid, 3, [], 0)
  expect([mark(), tag()]).toEqual([undefined, '已完成这一轮'])
  delete (Element.prototype as { animate?: unknown }).animate
  // 这一轮出错：阶段帧 turn_failed → 页头写「这一轮出错了」
  await relay({ type: 'session.phase', payload: { ...shellFrames.frames[2]!.payload, phase: 'turn_failed', at: shellFrames.frames[2]!.payload.at + 1 } })
  expect(tag()).toBe('这一轮出错了')
  locale.value = 'zh'
  w.unmount()
})

it('确认后只关这一路：取消不发请求，确认只对这个成员发一次', async () => {
  const { w, kill } = setup([mk('host', 'main'), mk('m1', 'member'), mk('m2', 'member')], 'm1')
  await closeBtns(w)[0]!.trigger('click')
  expect(document.body.textContent).toContain('关闭这个成员的对话？')
  document.querySelector<HTMLButtonElement>('.cd-cancel')!.click()
  await flushPromises()
  expect(kill).not.toHaveBeenCalled()

  await closeBtns(w)[0]!.trigger('click')
  document.querySelector<HTMLButtonElement>('.cd-confirm')!.click()
  await flushPromises()
  expect(kill).toHaveBeenCalledTimes(1)
  expect(kill).toHaveBeenCalledWith('m1')

  locale.value = 'en'
  await flushPromises()
  expect(closeBtns(w)[0]!.text()).toBe('Close conversation')
  w.unmount()
  vi.restoreAllMocks()
  locale.value = 'zh'
})

it('派活授权隐藏时不读，回到前台补读一次，成员数变化仍立即读', async () => {
  vi.useFakeTimers()
  const hide = (v: boolean) => {
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => v })
    document.dispatchEvent(new Event('visibilitychange'))
  }
  setActivePinia(createPinia())
  locale.value = 'zh'
  vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
  vi.mocked(getActionGrant).mockClear()
  const fleet = useFleetStore()
  fleet.sessions = [mk('s1', 'main')]
  const w = mount(CompanionTaskPanel, { props: { groupKey: 'task:tk_1', sessionId: 's1' }, global: { stubs: { ...STUBS, ActionGrantChip: false } } })
  try {
    await flushPromises()
    expect(getActionGrant).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(60_000)
    expect(getActionGrant).toHaveBeenCalledTimes(2)
    hide(true)
    await vi.advanceTimersByTimeAsync(180_000)
    expect(getActionGrant).toHaveBeenCalledTimes(2)
    hide(false)
    await flushPromises()
    expect(getActionGrant).toHaveBeenCalledTimes(3)
    fleet.sessions = [mk('s1', 'main'), mk('s3', 'member')]
    await flushPromises()
    expect(getActionGrant).toHaveBeenCalledTimes(4)
  } finally {
    w.unmount()
    hide(false)
    vi.useRealTimers()
  }
})

// 页头「等待中 n」胶囊：浮层一行一项、超过 5 行在浮层里翻页；停止 / 取消走网页入口，成败都只弹顶部提示；文字一律当纯文本。
it('等待中胶囊：浮层逐行列出并翻页，停止观察与取消定时成败各一种提示', async () => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  const urls: string[] = []
  let ok = true
  vi.stubGlobal('fetch', vi.fn(async (url: string) => (urls.push(url), { ok, status: ok ? 200 : 503, json: async () => (ok ? {} : { error: 'request_unavailable' }) })))
  const at = new Date().setHours(9, 5, 0, 0)
  const watches = [1, 2, 3, 4].map((i) => ({ id: `w_${i}`, label: i === 1 ? '<img src=x onerror=alert(1)>' : `构建 ${i}`, state: 'running', deadlineAt: at, step: { k: 1, n: 2, label: 'a' }, progress: '40%' }))
  const timers = [1, 2, 3].map((i) => ({ id: `tm_${i}`, note: `看 ${i}`, nextAt: at, maxWakes: 3, fired: 1 }))
  const w = mount(WatchHoldsChip, { props: { sessionId: 's1', watchlist: { sessionId: 's1', rev: 1, watches, timers, pendingWakes: 0 } }, attachTo: document.body })
  expect(w.text()).toBe('等待中 7')
  await w.get('[data-testid="watch-holds-chip"]').trigger('click')
  await flushPromises()
  const rows = () => Array.from(document.querySelectorAll('[data-testid="watch-holds-row"]'))
  const click = async (sel: string) => { (document.querySelector(sel) as HTMLElement).click(); await flushPromises() }
  expect(rows()).toHaveLength(5)
  expect(rows()[0]!.textContent).toContain('<img src=x onerror=alert(1)>')
  expect(rows()[0]!.textContent).toContain('第 1/2 步 · 40% · 最晚 09:05')
  expect(document.querySelector('img')).toBeNull()
  expect(document.querySelector('[data-testid="watch-holds-pager"]')!.textContent).toContain('1 / 2')
  await click('[data-testid="watch-holds-stop"]')
  expect(urls[0]).toMatch(/\/watches\/w_1\/cancel$/)
  expect(useToasts().items.value.map((i) => i.message)).toContain('已停止观察')
  await click('[data-testid="watch-holds-next"]')
  expect(rows()).toHaveLength(2)
  ok = false
  await click('[data-testid="watch-holds-stop"]')
  expect(urls[1]).toMatch(/\/timers\/tm_2\/cancel$/)
  expect(useToasts().items.value.map((i) => i.message)).toContain('没能停止，请稍后再试')
  w.unmount()
  vi.unstubAllGlobals()
})

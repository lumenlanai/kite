// @vitest-environment jsdom
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { kite } from '../../api/ws'
import { resetSupportedAgents } from '../../api/supportedAgents'
import { locale } from '../../i18n'
import { resetAgentDisplays, resetAgentLooks, setAgentDisplays } from '../../util/agentDisplay'
import { useAgentWorkStore } from '../../stores/agentWork'
import { useFleetStore } from '../../stores/fleet'
import { taskDot } from '../../views/actionCenter/labels'
import type { Session } from '../../wire/view'
import memberSessions from './testdata/member-sessions.json'
import TaskConversationList from './TaskConversationList.vue'

vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))

// 夹具：重抓的真实会话（带 phase）。[0] Claude 成员、[1] Codex 成员（已结束）、[2] 另一个单独对话、[3] 主对话。
const fixture = () => structuredClone(memberSessions.sessions) as unknown as Session[]
let list: VueWrapper | undefined
let reply: (agents: unknown[]) => void = () => {}

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  resetAgentDisplays()
  resetAgentLooks()
  resetSupportedAgents()
  // /agents/supported 由测试决定何时返回；默认一直没返回，行首先用通用图标。
  vi.stubGlobal('fetch', vi.fn(() => new Promise((resolve) => { reply = (agents) => resolve({ ok: true, json: async () => ({ agents }) }) })))
})
afterEach(() => {
  list?.unmount()
  list = undefined
  vi.unstubAllGlobals()
})

const groupOf = (taskId: string) => useAgentWorkStore().groups.find((g) => g.taskId === taskId)!
// 把（改过的）会话放进机群仓库、重新挂载 / 刷新列表，返回成员行。
async function show(edit: (all: Session[]) => void = () => {}) {
  const all = fixture()
  edit(all)
  useFleetStore().sessions = all
  const group = groupOf(all[0]!.task!.id)
  if (list) await list.setProps({ group })
  else list = mount(TaskConversationList, { props: { group, selectedId: '' }, attachTo: document.body })
  await flushPromises()
  return { all, row: (id: string) => list!.find(`[data-session-row="${id}"]`) }
}
async function relay(payload: object) {
  ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'session.phase', payload }))
  await flushPromises()
}

it('成员这一轮答完就显示已完成，不看它有没有自己报告', async () => {
  setAgentDisplays([{ name: 'claude', display: 'Claude Code' }])
  const { all, row } = await show(([a]) => Object.assign(a!, { phase: 'ready', model: 'claude-opus-4-8', runtimeOptions: { source: 'startup', at: '', model: 'claude-opus-4-8', modelLabel: 'Opus 4.8' } }))
  const r = row(all[0]!.id)
  expect(r.attributes('data-status')).toBe('roundDone')
  expect(r.get('[data-testid="hold-mark"]').attributes('data-hold')).toBe('rest')
  expect(r.find('.tt-chip').exists()).toBe(false)
  expect(r.find('.sr').text()).toBe('已完成这一轮')
  // 悬停提示：名称 · 状态 · 智能体名 · 模型显示名 · 电脑；没有模型就不写这一段；收起中写收起文案。
  expect(r.attributes('title')).toContain(' · 已完成这一轮 · Claude Code · Opus 4.8 · ')
  expect(r.attributes('title')).not.toContain('claude-opus-4-8')
  await show(([a]) => Object.assign(a!, { phase: 'ready' }))
  expect(row(all[0]!.id).attributes('title')).toMatch(/ · 已完成这一轮 · Claude Code · (?!claude-opus)/)
  await show(([a]) => Object.assign(a!, { phase: 'ready', task: { ...a!.task, tidy: 'tidying' } }))
  expect(row(all[0]!.id).attributes('title')).toContain(' · 正在收起 · Claude Code · ')
  // 答完一轮后在等观察 / 定时器：行尾不写字，宽度留给名字；悬停与读屏写明在等什么、步数、进度、截止与剩余次数；英文照样；清空帧到了就没有。
  const wl = (rev: number, extra: object = {}) => ({ sessionId: all[0]!.id, rev, watches: [], timers: [], pendingWakes: 0, ...extra })
  const at = new Date().setHours(9, 5, 0, 0)
  const w1 = { id: 'w_1', label: '构建', state: 'running', deadlineAt: at, step: { k: 2, n: 3, label: '测试' }, progress: '已跑 40%' }
  const timer = { id: 'tm_1', note: '回头看', nextAt: at, maxWakes: 3, fired: 1 }
  for (const [extra, text] of [[{ watches: [w1] }, '等观察结果'], [{ watches: [{ ...w1, paused: true }] }, '等它决定'], [{ pendingWakes: 1 }, '观察已结束，待它接手'], [{ timers: [timer] }, '定时：回头看 · 下次 09:05 · 还剩 2 次']] as [object, string][]) {
    await show(([a]) => Object.assign(a!, { phase: 'ready', watchlist: wl(1, extra) }))
    expect(row(all[0]!.id).find('.tt-chip').exists()).toBe(false)
    expect(row(all[0]!.id).attributes('title')).toContain(` · ${text} · `)
    expect(row(all[0]!.id).find('.sr').text()).toContain(` · ${text}`)
  }
  expect(row(all[0]!.id).attributes('title')).toContain(' · 定时：回头看 · 下次 09:05 · 还剩 2 次')
  await show(([a]) => Object.assign(a!, { phase: 'ready', watchlist: wl(1, { watches: [w1] }) }))
  expect(row(all[0]!.id).attributes('title')).toContain(' · 观察：构建 · 第 2/3 步 · 已跑 40% · 最晚 09:05 结束')
  locale.value = 'en'
  await flushPromises()
  expect(row(all[0]!.id).attributes('title')).toContain(' · Watching a command · Watching: 构建 · ')
  locale.value = 'zh'
  for (const [rev, extra] of [[2, {}], [1, { watches: [w1] }]] as [number, object][]) { // 清空帧；之后迟到的旧帧不能把它找回来
    ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'session.watchlist', payload: wl(rev, extra) }))
    await flushPromises()
    expect(row(all[0]!.id).attributes('title')).not.toContain('观察')
  }
})

it('行首的等待图标：按优先级只显示一种，忙着或出错时不显示，取消后变回；结果到的那一刻才弹一下', async () => {
  const pops: string[] = []
  let reduce = false
  vi.stubGlobal('matchMedia', () => ({ matches: reduce }))
  Object.defineProperty(Element.prototype, 'animate', { configurable: true, value(this: HTMLElement) { if (this.dataset.hold) pops.push(this.dataset.hold); return new EventTarget() } })
  try {
    const day = new Date()
    day.setDate(day.getDate() + 1)
    const tomorrow = day.setHours(14, 30, 0, 0)
    const watching = { id: 'w_1', label: '构建', state: 'running', deadlineAt: tomorrow }
    const paused = { ...watching, id: 'w_2', state: 'paused', paused: true }
    const timers = [{ id: 'tm_1', note: '回头看', nextAt: tomorrow, maxWakes: 3, fired: 1 }]
    const wl = (sessionId: string, rev: number, extra: object) => ({ sessionId, rev, watches: [], timers: [], pendingWakes: 0, ...extra })
    // 打开页面时结果就已经到了：直接是最终样子，不弹。主对话那一行用同一个图标。
    const ids = fixture().map((s) => s.id)
    const { row } = await show((all) => {
      Object.assign(all[0]!, { phase: 'ready', phaseAt: 1, watchlist: wl(ids[0]!, 1, { pendingWakes: 1 }) })
      Object.assign(all[3]!, { phase: 'ready', phaseAt: 1, running: true, endedAt: undefined, watchlist: wl(ids[3]!, 1, { timers }) })
    })
    const kind = (i = 0) => row(ids[i]!).element.querySelector('[data-testid="hold-mark"]')?.getAttribute('data-hold')
    const spoken = () => row(ids[0]!).find('.sr').text()
    expect([kind(), kind(3)]).toEqual(['handoff', 'timer'])
    expect(row(ids[0]!).attributes('title')).toContain(' · 观察已结束，待它接手 · ')
    let rev = 1
    const push = async (extra: object) => {
      ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'session.watchlist', payload: wl(ids[0]!, ++rev, extra) }))
      await flushPromises()
    }
    const clock = `${day.getMonth() + 1}/${day.getDate()} 14:30`
    for (const [extra, want, text, popped] of [
      [{ watches: [paused, watching], pendingWakes: 1, timers }, 'watching', `等观察结果 · 观察：构建 · 最晚 ${clock} 结束`, 0],
      [{ watches: [paused], pendingWakes: 1, timers }, 'paused', '等它决定', 0],
      [{ pendingWakes: 1, timers }, 'handoff', '观察已结束，待它接手', 1],
      [{ pendingWakes: 2, timers }, 'handoff', '观察已结束，待它接手', 1],
      [{ timers }, 'timer', `定时：回头看 · 下次 ${clock} · 还剩 2 次`, 1],
      [{ pendingWakes: 1 }, 'handoff', '观察已结束，待它接手', 1],
      [{ watches: [watching] }, 'watching', '等观察结果', 1],
    ] as [object, string, string, number][]) {
      await push(extra)
      expect([kind(), pops.length]).toEqual([want, popped])
      expect(spoken()).toContain(`已完成这一轮 · ${text}`)
    }
    reduce = true
    await push({ pendingWakes: 1 })
    expect([kind(), pops.length]).toEqual(['handoff', 1])
    await push({ timers })
    locale.value = 'en'
    await flushPromises()
    expect(spoken()).toContain(` · next ${day.toLocaleDateString('en-US', { month: 'short', day: 'numeric' })} 14:30 · `)
    locale.value = 'zh'
    await flushPromises()
    // 又忙起来、等你回答、出错：图标让位给原来的样子，「等你」小标照旧。
    const phase = { sessionId: ids[0]!, runId: 'r1', waiting: false }
    for (const [i, extra] of [{ phase: 'turn_running' }, { phase: 'turn_failed' }, { phase: 'turn_running', waiting: true }].entries()) {
      await relay({ ...phase, ...extra, at: 100 + i })
      expect(kind()).toBeUndefined()
      expect(spoken()).not.toContain('定时')
    }
    const chip = () => row(ids[0]!).element.querySelector('.tt-chip')?.textContent
    expect(chip()).toBe('等你')
    // 后台还有任务在跑、同时在等定时：行尾不写字，行首有图标；等待没了换成后台的图标，行尾仍不写字。
    await relay({ ...phase, phase: 'ready', backgroundShells: 2, at: 200 })
    expect([kind(), chip()]).toEqual(['timer', undefined])
    await push({})
    expect([kind(), chip(), spoken()]).toEqual(['background', undefined, '这一轮答完了，后台任务还在跑'])
    await relay({ ...phase, phase: 'ready', backgroundShells: 0, at: 300 })
    expect([kind(), spoken()]).toEqual(['rest', '已完成这一轮'])
  } finally {
    delete (Element.prototype as { animate?: unknown }).animate
  }
})

it('较新的帧先到、较旧的快照后到，仍按较新的显示；重连后的新快照为准', async () => {
  const phased = (phase: string, phaseAt: number, extra: object = {}) => ([a]: Session[]) => Object.assign(a!, { phase, phaseAt, ...extra })
  const { all, row } = await show(phased('turn_running', 100))
  const id = all[0]!.id
  const frame = { sessionId: id, runId: 'r1', waiting: false }
  const status = () => row(id).attributes('data-status')
  expect(status()).toBe('working')
  await relay({ ...frame, phase: 'ready', at: 200 })
  expect(status()).toBe('roundDone')
  await show(phased('turn_running', 100)) // 旧快照（phaseAt=100）晚到
  expect(status()).toBe('roundDone')
  await relay({ ...frame, phase: 'ready', backgroundShells: 2, at: 300 })
  expect(status()).toBe('background')
  await show(phased('ready', 400, { backgroundShells: 0 })) // 漏掉「2→0」的帧后重连：快照更新，以快照为准
  expect(status()).toBe('roundDone')
  // 智能体自己开的一轮：阶段仍是 ready，对话记录里正在跑，按「工作中」显示；跑完回到「已完成这一轮」。
  await show(phased('ready', 500, { turnOpen: true }))
  expect(status()).toBe('working')
  await relay({ ...frame, phase: 'ready', backgroundShells: 1, turnOpen: true, at: 550 }) // 这一轮里后台命令数变了
  expect(status()).toBe('working')
  await show(phased('ready', 600, { turnOpen: false }))
  expect(status()).toBe('roundDone')
})

it('待批准的成员行显示等你，牌堆和行动行只认卡在原生提示的', async () => {
  const { all, row } = await show(([a]) => Object.assign(a!, { phase: 'turn_running', phaseWaiting: true }))
  const id = all[0]!.id
  const store = useAgentWorkStore()
  expect(row(id).attributes('data-status')).toBe('waiting')
  // 图标不再套金框（样式见 AgentMark.test.ts）；行里的可见表达靠这枚「等你」小标。
  expect(row(id).find('[data-testid="agent-mark"]').attributes('data-status')).toBe('waiting')
  expect(row(id).find('.tt-chip').text()).toBe('等你')
  expect(store.waitingSessions.map((s) => s.id)).not.toContain(id)
  expect(groupOf(all[0]!.task!.id).waiting).toBe(0)
  expect(taskDot(groupOf(all[0]!.task!.id))).toBe('running')
  await show(([a]) => Object.assign(a!, { phase: 'turn_running', phaseWaiting: true, blocked: true }))
  expect(store.waitingSessions.map((s) => s.id)).toContain(id)
  expect(groupOf(all[0]!.task!.id).waiting).toBe(1)
  expect(taskDot(groupOf(all[0]!.task!.id))).toBe('waiting')
})

it('行首图标按登记表取，接口返回后更新，查不到用通用图标', async () => {
  // 让 Codex 成员也在跑，Claude 成员不在登记表里。
  const { all, row } = await show(([, c]) => Object.assign(c!, { running: true, phase: 'ready', endedAt: undefined }))
  const codex = () => row(all[1]!.id).find('[data-testid="agent-mark"]')
  expect(codex().attributes('data-mo')).toBe('hop')
  expect(codex().attributes('data-src')).toBe('/icons/wb/agent.svg')
  reply([{ name: 'codex', vendor: 'codex', display: 'Codex', icon: 'codex', iconMono: true, motion: 'bloom' }])
  await flushPromises()
  expect(codex().attributes('data-mo')).toBe('bloom')
  expect(codex().attributes('data-src')).toContain('/icons/agents/codex.svg')
  const other = row(all[0]!.id).find('[data-testid="agent-mark"]')
  expect(other.attributes('data-src')).toBe('/icons/wb/agent.svg')
  expect(other.attributes('data-mo')).toBe('hop')
})

// 成员列表里的「主」与分路标签只是标识：点在标签上也要切到那一行的对话，不能被标签吞掉。
it('点主持行的「主」标签与成员行的分路标签都切换到对应对话', async () => {
  const sessions = fixture()
  const [member, , , host] = sessions as [Session, Session, Session, Session]
  useFleetStore().sessions = sessions
  const group = groupOf(member.task!.id)
  list = mount(TaskConversationList, { props: { group, selectedId: '' }, attachTo: document.body })

  await list.find('[data-testid="task-main"] .tt-main-tag').trigger('click')
  await list.find(`[data-session-row="${member.id}"] [data-testid="session-lane"] [data-tag]`).trigger('click')
  const selected = (list.emitted('select') ?? []).map(([s]) => (s as Session).id)
  expect(selected).toEqual([host.id, member.id])
})

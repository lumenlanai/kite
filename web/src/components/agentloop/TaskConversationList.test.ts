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
  expect(r.find('.zz').exists()).toBe(true)
  expect(r.find('.tt-chip').exists()).toBe(false)
  expect(r.find('.sr').text()).toBe('已完成这一轮')
  // 悬停提示：名称 · 状态 · 智能体名 · 模型显示名 · 电脑；没有模型就不写这一段；收起中写收起文案。
  expect(r.attributes('title')).toContain(' · 已完成这一轮 · Claude Code · Opus 4.8 · ')
  expect(r.attributes('title')).not.toContain('claude-opus-4-8')
  await show(([a]) => Object.assign(a!, { phase: 'ready' }))
  expect(row(all[0]!.id).attributes('title')).toMatch(/ · 已完成这一轮 · Claude Code · (?!claude-opus)/)
  await show(([a]) => Object.assign(a!, { phase: 'ready', task: { ...a!.task, tidy: 'tidying' } }))
  expect(row(all[0]!.id).attributes('title')).toContain(' · 正在收起 · Claude Code · ')
  // 答完一轮后在等观察 / 定时器：原来「后台在跑」那一格改说它在等什么；悬停写明步数、进度、截止与剩余次数；英文照样；清空帧到了就收起。
  const wl = (rev: number, extra: object = {}) => ({ sessionId: all[0]!.id, rev, watches: [], timers: [], pendingWakes: 0, ...extra })
  const at = new Date(2026, 11, 20, 9, 5).getTime()
  const w1 = { id: 'w_1', label: '构建', state: 'running', deadlineAt: at, step: { k: 2, n: 3, label: '测试' }, progress: '已跑 40%' }
  const timer = { id: 'tm_1', note: '回头看', nextAt: at, maxWakes: 3, fired: 1 }
  for (const [extra, chip] of [[{ watches: [w1] }, '等观察结果'], [{ watches: [{ ...w1, paused: true }] }, '等它决定'], [{ pendingWakes: 1 }, '观察已结束，待它接手'], [{ timers: [timer] }, '定时 09:05']] as [object, string][]) {
    await show(([a]) => Object.assign(a!, { phase: 'ready', watchlist: wl(1, extra) }))
    expect(row(all[0]!.id).find('.tt-chip').text()).toBe(chip)
  }
  expect(row(all[0]!.id).attributes('title')).toContain(' · 定时：回头看 · 下次 09:05 · 还剩 2 次')
  await show(([a]) => Object.assign(a!, { phase: 'ready', watchlist: wl(1, { watches: [w1] }) }))
  expect(row(all[0]!.id).attributes('title')).toContain(' · 观察：构建 · 第 2/3 步 · 已跑 40% · 最晚 09:05 结束')
  locale.value = 'en'
  await flushPromises()
  expect(row(all[0]!.id).find('.tt-chip').text()).toBe('Watching a command')
  locale.value = 'zh'
  for (const [rev, extra] of [[2, {}], [1, { watches: [w1] }]] as [number, object][]) { // 清空帧；之后迟到的旧帧不能把它找回来
    ;(kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'session.watchlist', payload: wl(rev, extra) }))
    await flushPromises()
    expect(row(all[0]!.id).find('.tt-chip').exists()).toBe(false)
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

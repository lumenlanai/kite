// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick, ref } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { chatRows, type ActionEntry, type ChatEntry } from './chatTypes'
import { chatEntriesOf } from '../../util/chatModel'
import killed from '../../api/chatFixtures/claude-subtask-killed.json'
import type { ConvItem, ConvSubtask, ConvSubtaskProcess } from '../../wire/events'
import ChatSubtaskLine from './ChatSubtaskLine.vue'
import ChatSubtaskDialog from './ChatSubtaskDialog.vue'
import ChatSubtaskBar from './ChatSubtaskBar.vue'
import ChatView from './ChatView.vue'
import { chatClockKey } from './chatClock'
import { chatModelLabelsKey } from './chatModelLabels'

// 子任务行、弹窗和任务条的行为测试。
const T0 = Date.parse('2026-11-05T00:00:00Z')
// 秒级时钟由 ChatView 提供；单独挂载子组件时在这里给一个。
const clockAt = (now: number) => ref(now)
// 模型显示名由对话页从后台的名字表提供；这里给一张，子任务行才有名字可写。
const modelLabels = ref({ 'claude-opus-5-5': 'Opus 5.5' })
const withClock = (c: ReturnType<typeof clockAt>) => ({ global: { provide: { [chatClockKey as symbol]: c, [chatModelLabelsKey as symbol]: modelLabels } } })
const st = (over: Partial<ConvSubtask>): ConvSubtask => ({ title: '整理发布说明', state: 'running', startedAt: T0, ...over })
let n = 0
const action = (sub: ConvSubtask | undefined, over: Partial<ActionEntry> = {}): ActionEntry =>
  ({ kind: 'action', id: `a${++n}`, seq: n, turn: 1, tool: 'Agent', actionKind: 'agent', summary: {}, status: 'done', subtask: sub, ...over }) as ActionEntry

beforeEach(() => { locale.value = 'zh' })
afterEach(() => {
  locale.value = 'zh'
  document.body.innerHTML = ''
})
const noop = async (id: string): Promise<ConvSubtaskProcess> => ({ sessionId: 's', actionId: id, ok: true, epoch: 'e', rev: 1, items: [] })
const chatView = (entries: ChatEntry[]) => {
  setActivePinia(createPinia())
  return mount(ChatView, { attachTo: document.body, props: { entries, agent: 'Claude Code', load: 'ready', loadDiff: async () => '', loadEditDiff: async () => '', loadSubtask: noop }, global: { stubs: { RouterLink: true } } })
}

describe('子任务进消息流', () => {
  it('S1：外层「派出」动作已完成，子任务仍在跑 → 画成子任务卡，不并进普通动作组', () => {
    const rows = chatRows([action(st({ state: 'running' }), { status: 'done' }), action(undefined, { actionKind: 'agent', tool: 'Task' })])
    expect(rows.map((r) => r.type)).toEqual(['subtask', 'actions'])
  })

  it('正文在派出位置画子任务行，点开同一弹窗', async () => {
    const entries = chatEntriesOf(killed.items as unknown as ConvItem[]) // 真实记录生成的夹具：被停掉的后台子任务
    const sub = entries.find((e): e is ActionEntry => e.kind === 'action' && !!e.subtask)!
    const w = chatView(entries)
    const lines = w.get('[data-testid="chat-rows"]').findAll('[data-testid="chat-subtask-line"]')
    expect(lines).toHaveLength(1)
    expect(lines[0]!.element.closest('[data-row-key]')!.getAttribute('data-row-key')).toBe(`st:${sub.id}`)
    expect(lines[0]!.text()).toMatch(new RegExp(`${sub.subtask!.title}.*已停止`))
    expect(w.find('[data-testid="chat-subtask-bar"]').exists()).toBe(false)
    await lines[0]!.trigger('click')
    await flushPromises()
    expect(document.querySelector('[data-testid="subtask-dialog-title"]')?.textContent).toBe(sub.subtask!.title)
    w.unmount()
  })

  it('外层动作还在跑也不进「在跑」那一行', () => {
    const rows = chatRows([action(st({}), { status: 'running' })])
    expect(rows.map((r) => r.type)).toEqual(['subtask'])
  })

  it('统一消息里的 subtask 原样带到条目上', () => {
    const items: ConvItem[] = [{ id: 'x1', seq: 1, kind: 'action', actionKind: 'agent', tool: 'Agent', state: 'done', subtask: st({ tokens: 1, tokenBasis: 'claude' }) }]
    const e = chatEntriesOf(items).find((x) => x.kind === 'action') as ActionEntry
    expect(e.subtask?.title).toBe('整理发布说明')
  })
})

describe('子任务行', () => {
  const lines = (actions: ActionEntry[], now = T0 + 192_000) => actions.map((a) => mount(ChatSubtaskLine, { props: { action: a }, ...withClock(clockAt(now)) }))
  const q = (w: ReturnType<typeof lines>[number], id: string) => w.find(`[data-testid="${id}"]`)

  it('四态的状态点与现状文字；未知终态值按已停止，不当成完成（S7）', () => {
    const ws = lines([
      action(st({ state: 'running' })),
      action(st({ state: 'done', endedAt: T0 + 60_000 })),
      action(st({ state: 'failed', endedAt: T0 + 60_000, failure: 'thread_limit' })),
      action(st({ state: 'bogus' as never, endedAt: T0 + 60_000 })),
    ])
    expect(ws.map((w) => q(w, 'chat-subtask-state').text())).toEqual(['正在做', '已完成', '没成功', '已停止'])
    expect(ws.map((w) => w.get('[data-testid="chat-subtask-line"]').attributes('data-state'))).toEqual(['running', 'done', 'failed', 'stopped'])
  })

  it('用时：在跑的随当前时间走，结束的用结束时刻；步数与用量只在上报时出现', () => {
    const [run, done, bare] = lines([action(st({ state: 'running', steps: 7, tokens: 263_000, tokenBasis: 'claude', model: 'claude-opus-5-5', effort: 'high' })), action(st({ state: 'done', startedAt: T0, endedAt: T0 + 45_000 })), action(st({ effort: 'high' }))])
    expect(q(run!, 'chat-subtask-time').text()).toBe('3 分 12 秒')
    expect(q(run!, 'chat-subtask-steps').text()).toBe('7 步')
    expect(q(run!, 'chat-subtask-usage').text()).toBe('26.3 万词元')
    expect(q(done!, 'chat-subtask-time').text()).toBe('45 秒')
    expect(q(done!, 'chat-subtask-steps').exists()).toBe(false)
    expect(q(done!, 'chat-subtask-usage').exists()).toBe(false)
    // D9：模型与深度同一种写法；子任务自己没有模型就不显示，深度单独不成话
    expect(q(run!, 'chat-subtask-model').text()).toBe('Opus 5.5 · 高')
    expect(q(done!, 'chat-subtask-model').exists()).toBe(false)
    expect(q(bare!, 'chat-subtask-model').exists()).toBe(false)
  })

  it('S2：Codex 累计口径的用量不显示；英文写 Usage 263k，不出现 token', () => {
    expect(q(lines([action(st({ tokens: 263_000, tokenBasis: 'codex_cumulative' }))])[0]!, 'chat-subtask-usage').exists()).toBe(false)
    locale.value = 'en'
    const w = lines([action(st({ tokens: 263_400, tokenBasis: 'claude', model: 'claude-opus-5-5', effort: 'high' }))])[0]!
    expect(q(w, 'chat-subtask-usage').text()).toBe('Usage 263k')
    expect(q(w, 'chat-subtask-model').text()).toBe('Opus 5.5 · High')
    expect(w.text()).not.toMatch(/token/i)
  })

  it('续派的显示「第 N 轮」（rounds≥2 才写）', () => {
    const ws = lines([action(st({ rounds: 2 })), action(st({ rounds: 1 }))])
    expect(ws.map((w) => q(w, 'chat-subtask-state').text())).toEqual(['正在做 · 第 2 轮', '正在做'])
  })

  it('S6：角色、后台标记、原始码、编号不出现在行上', () => {
    const w = lines([action(st({ role: 'general-purpose', background: true, state: 'failed', failure: 'thread_limit', model: 'claude-opus-5-5', effort: 'high' }), { id: 'toolu_01ABC' })])[0]!
    expect(w.text()).not.toMatch(/general-purpose|thread_limit|toolu_|agentId|background|claude-opus|\bhigh\b/)
  })

  it('从条上逐个打开子任务，正文不滚', async () => {
    const scrollIntoView = vi.fn()
    Element.prototype.scrollIntoView = scrollIntoView
    const run = action(st({ title: '跑着的', startedAt: Date.now() - 200_000 }))
    const done = action(st({ title: '做完的', state: 'done', startedAt: Date.now() - 300_000, endedAt: Date.now() - 100_000 }))
    const another = action(st({ title: '另一个在跑', startedAt: Date.now() - 100_000 }))
    const w = chatView([run, done, another])
    const top = (w.get('[data-testid="chat-scroll"]').element as HTMLElement).scrollTop
    const title = () => document.querySelector('[data-testid="subtask-dialog-title"]')?.textContent
    const esc = async () => (document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })), await flushPromises())
    await w.get('[data-testid="chat-subtask-bar"]').trigger('click')
    const list = () => w.find('[data-testid="chat-subtask-list"]')
    // 已完成的行要先点组头展开，才能点开。
    const lines = () => w.findAll('[data-testid="chat-subtask-list"] [data-testid="chat-subtask-line"]') // 正文里也有同样的行，这里只数列表里的
    expect(lines().filter((l) => !l.element.closest('[inert]'))).toHaveLength(2)
    await w.get('.stb-gbtn').trigger('click')
    expect(lines().filter((l) => !l.element.closest('[inert]'))).toHaveLength(3)
    for (const t of ['跑着的', '另一个在跑', '做完的']) {
      await lines().find((l) => l.text().includes(t))!.trigger('click')
      await flushPromises()
      expect(title()).toBe(t)
      await esc() // 先关弹窗，列表还在
      await vi.waitFor(() => expect(document.querySelector('[data-testid="subtask-dialog-title"]')).toBeNull(), { timeout: 2000 }) // 收回动画走完才摘
      expect(list().exists()).toBe(true)
    }
    await esc() // 再按一次收起列表
    expect(list().exists()).toBe(false)
    expect((w.get('[data-testid="chat-scroll"]').element as HTMLElement).scrollTop).toBe(top)
    expect(scrollIntoView).not.toHaveBeenCalled()
    w.unmount()
  })
})

describe('子任务弹窗', () => {
  const cmd = (seq: number): ConvItem => ({ id: `c${seq}`, seq, kind: 'action', turn: 't', state: 'done', actionKind: 'command', tool: 'Bash', summary: { command: `cmd ${seq}` } })
  const read = (seq: number): ConvItem => ({ id: `r${seq}`, seq, kind: 'action', turn: 't', state: 'done', actionKind: 'read', tool: 'Read', summary: { path: `/w/f${seq}.md` } })
  const items: ConvItem[] = [{ id: 'u', seq: 1, kind: 'user', turn: 't', text: '整理发布说明', source: 'kite', sender: { kind: 'user' } }, read(2), read(3), { id: 'x', seq: 4, kind: 'text', turn: 't', text: '先看模板。' }, cmd(5), cmd(6), cmd(7)]
  const ok = (over: Partial<ConvSubtaskProcess> = {}) => async (id: string): Promise<ConvSubtaskProcess> => ({ sessionId: 's', actionId: id, ok: true, epoch: 'e', rev: 1, items, ...over })
  const clock = clockAt(T0 + 5000)
  const dialog = (a: ActionEntry, load: (id: string, q: object) => Promise<ConvSubtaskProcess>) => mount(ChatSubtaskDialog, { attachTo: document.body, props: { action: a, load }, ...withClock(clock) })
  const $ = (id: string) => document.querySelector(`[data-testid="${id}"]`) as HTMLElement | null

  it('弹窗里的过程按主对话规则折叠，可展开', async () => {
    const w = dialog(action(st({ state: 'done', endedAt: T0 + 9000, result: '结论', model: 'claude-opus-5-5', effort: 'high' })), ok())
    await flushPromises()
    expect($('subtask-dialog-model')?.textContent).toBe('Opus 5.5 · 高')
    const heads = [...document.querySelectorAll('[data-testid="chat-action-row"] .car-title')].map((e) => e.textContent)
    expect(heads).toEqual([interpolate(chatMessages.zh.actReadN, { n: 2 }), interpolate(chatMessages.zh.actCommandN, { n: 3 })])
    expect($('subtask-dialog-text')?.textContent).toContain('先看模板')
    ;(document.querySelectorAll('[data-testid="chat-action-row"] .car-head')[1] as HTMLElement).click()
    await flushPromises()
    expect(document.querySelectorAll('[data-testid="chat-action-row"][data-kind="command"] .car-item')).toHaveLength(3)
    w.unmount()
  })

  it('运行中：父条目步数变了才取增量，同时只有一个请求', async () => {
    const calls: object[] = []
    const gates: Array<(r: ConvSubtaskProcess) => void> = []
    const load = (_id: string, q: object) => (calls.push(q), new Promise<ConvSubtaskProcess>((res) => gates.push(res)))
    const reply = (rev: number, delta: boolean): ConvSubtaskProcess => ({ sessionId: 's', actionId: 'a', ok: true, epoch: 'e', rev, delta, items: [] })
    const w = dialog(action(st({ steps: 1 }), { id: 'a' }), load)
    gates[0]!(reply(1, false))
    await flushPromises()
    clock.value = T0 + 9000 // 时间走不触发取数
    await nextTick()
    await w.setProps({ action: action(st({ steps: 2 }), { id: 'a' }) })
    expect(calls[1]).toEqual({ sinceRev: 1, epoch: 'e' })
    await w.setProps({ action: action(st({ steps: 3 }), { id: 'a' }) })
    await w.setProps({ action: action(st({ steps: 4 }), { id: 'a' }) })
    expect(calls).toHaveLength(2) // 在途期间只记一次，不叠加
    gates[1]!(reply(2, true))
    await flushPromises()
    expect(calls).toHaveLength(3)
    expect(calls[2]).toEqual({ sinceRev: 2, epoch: 'e' })
    gates[2]!(reply(3, true))
    await flushPromises()
    expect(calls).toHaveLength(3)
    w.unmount()
  })

  it('运行中打开时还找不到过程：父条目一变就再取，取到即显示', async () => {
    let found = false
    const w = dialog(action(st({}), { id: 'a' }), async (id) => (found ? ok()(id) : { sessionId: 's', actionId: id, ok: false, reason: 'not_found' }))
    await flushPromises()
    found = true
    await w.setProps({ action: action(st({ steps: 1 }), { id: 'a' }) })
    await flushPromises()
    expect($('subtask-dialog-why')).toBeNull()
    expect($('subtask-dialog-text')?.textContent).toContain('先看模板')
    w.unmount()
  })

  it('取不到过程时按码给一句话，认不出写兜底，结论照常显示', async () => {
    const say: Array<[string, string, boolean]> = [
      ['not_found', '找不到这个子任务的过程', false],
      ['unavailable', '这台电脑现在连不上，过程暂时看不到', true],
      ['outdated', '更新这台电脑上的云鸢后，就能看子任务的过程', false],
      ['ended', '这段对话不在进行，看不到子任务的过程', false],
      ['brand_new_code', '过程暂时看不到', true],
    ]
    for (const [reason, zh, retry] of say) {
      const w = dialog(action(st({ state: 'done', result: '**可以发布**' })), async (id) => ({ sessionId: 's', actionId: id, ok: false, reason }))
      await flushPromises()
      expect($('subtask-dialog-why')?.textContent?.trim()).toContain(zh)
      expect($('subtask-dialog-retry') !== null).toBe(retry)
      expect($('subtask-dialog-result')?.textContent).toContain('可以发布')
      expect($('subtask-dialog-panel')?.textContent).not.toMatch(/not_found|unavailable|outdated|brand_new_code/)
      w.unmount()
    }
    locale.value = 'en'
    const w = dialog(action(st({ title: 'Tidy notes', state: 'failed', failure: 'killed' }), {}), async (id) => ({ sessionId: 's', actionId: id, ok: false, reason: 'unavailable' }))
    await flushPromises()
    expect($('subtask-dialog-panel')?.textContent).not.toMatch(/[\u3400-\u9fff]/)
    expect($('subtask-dialog-why')?.textContent).toContain("Can't reach this computer")
    w.unmount()
  })
})

describe('子任务条（假时钟）', () => {
  const bar = (entries: ChatEntry[], now: number) => mount(ChatSubtaskBar, { props: { entries }, ...withClock(clockAt(now)) })

  it('收起态写在跑与已结束的个数；只有 1 个时点条直开它', async () => {
    const w = bar([action(st({ startedAt: T0 })), action(st({ startedAt: T0 + 100_000 })), action(st({ state: 'done', endedAt: T0 + 50_000 }))], T0 + 192_000)
    expect(w.get('[data-testid="chat-subtask-bar-text"]').text()).toBe('2 个子任务在跑 · 1 个已结束')
    expect(w.text()).not.toMatch(/最久那个|去看看/)
    const one = action(st({ title: '只有它' }))
    const solo = bar([one], T0 + 192_000)
    expect(solo.get('[data-testid="chat-subtask-bar"]').text()).toContain('只有它')
    await solo.get('[data-testid="chat-subtask-bar"]').trigger('click')
    expect(solo.emitted('open')![0]![0]).toBe(one.id)
    expect(solo.find('[data-testid="chat-subtask-list"]').exists()).toBe(false)
  })

  it('最后一个结束 → 条立即不在；回看页没有条', async () => {
    const sub = action(st({}))
    const w = bar([sub], T0 + 5000)
    expect(w.get('[data-testid="chat-subtask-bar"]').attributes('data-state')).toBe('running')
    await w.setProps({ entries: [{ ...sub, subtask: st({ state: 'stopped', endedAt: T0 + 6000 }) }] })
    expect(w.find('[data-testid="chat-subtask-bar"]').exists()).toBe(false)
    expect(mount(ChatSubtaskBar, { props: { entries: [action(st({}))], record: true }, ...withClock(clockAt(T0 + 5000)) }).find('[data-testid="chat-subtask-bar"]').exists()).toBe(false)
  })

  it('正在进行整组列出，已完成、已关闭默认只露组头，点组头在它下方展开；指针在列表上时不换组，移开后才换', async () => {
    const r1 = action(st({ title: 'R1', model: 'claude-opus-5-5', effort: 'high' }))
    const entries = [r1, action(st({ title: 'R2' })), action(st({ title: 'D1', state: 'done', endedAt: T0 + 9000 })), action(st({ title: 'F1', state: 'failed', endedAt: T0 + 9000, model: 'claude-opus-5-5', effort: 'high' }), { turn: 0 }), action(st({ title: 'B1', state: 'bogus' as never, endedAt: T0 + 9000 }))]
    const w = bar(entries, T0 + 20_000)
    const toggle = () => w.get('[data-testid="chat-subtask-bar"]').trigger('click')
    const heads = () => w.findAll('.stb-gbtn')
    const running = () => w.findAll('.stb-list > li[data-group="running"]')
    await toggle()
    expect(running()).toHaveLength(2)
    expect(running()[0]!.find('[data-testid="chat-subtask-model"]').exists()).toBe(true)
    expect(heads().map((h) => h.text())).toEqual(['已完成 1', '已关闭 2'])
    expect(heads().map((h) => h.attributes('aria-expanded'))).toEqual(['false', 'false'])
    expect(w.findAll('.stb-grows').map((g) => [g.attributes('data-open'), g.attributes('inert') !== undefined])).toEqual([['false', true], ['false', true]])
    await heads()[1]!.trigger('click')
    const closed = w.findAll('.stb-grows')[1]!
    expect(heads()[1]!.attributes('aria-expanded')).toBe('true')
    expect(heads()[1]!.element.nextElementSibling).toBe(closed.element)
    expect([closed.attributes('data-open'), closed.attributes('inert')]).toEqual(['true', undefined])
    expect(closed.findAll('.stb-row').map((r) => r.text().slice(0, 2))).toEqual(['F1', 'B1'])
    expect(closed.findAll('[data-testid="chat-subtask-when"]')).toHaveLength(1)
    expect(closed.find('[data-testid="chat-subtask-model"]').exists()).toBe(false) // D9：二级行不写模型
    await w.get('.stb-list').trigger('pointerenter')
    await w.setProps({ entries: [action(st({ title: 'R1', state: 'done', endedAt: T0 + 15_000 }), { id: r1.id, seq: r1.seq }), ...entries.slice(1)] })
    expect(running()).toHaveLength(2)
    expect(heads()[0]!.text()).toBe('已完成 1')
    await w.get('.stb-list').trigger('pointerleave')
    expect(heads()[0]!.text()).toBe('已完成 2')
    expect(running()).toHaveLength(1)
    await toggle()
    await toggle()
    expect(heads().map((h) => h.attributes('aria-expanded'))).toEqual(['false', 'false'])
  })

  it('英文单复数分开写；没有子任务就不出现', () => {
    locale.value = 'en'
    expect(bar([action(st({})), action(st({ state: 'done', endedAt: T0 }))], T0 + 5000).text()).toContain('1 subtask running · 1 finished')
    expect(bar([action(st({})), action(st({})), action(st({ state: 'done', endedAt: T0 }))], T0 + 5000).text()).toContain('2 subtasks running · 1 finished')
    expect(bar([action(undefined)], T0).find('[data-testid="chat-subtask-bar"]').exists()).toBe(false)
  })
})

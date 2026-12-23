// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, disposePinia, setActivePinia, type Pinia } from 'pinia'
import { h } from 'vue'
import { config } from '../../api/config'
import { KiteSocket } from '../../api/ws'
import { dismissToast, useToasts } from '../../composables/useToast'
import { locale } from '../../i18n'
import { useAuthStore } from '../../stores/auth'
import { convKey, useConvStore } from '../../stores/conv'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import { installTestAuth } from '../../test/auth.fixture'
import { installFakeLayout } from '../../test/fakeLayout'
import fixture from '../../test/fixtures/fleetFrames.relay.json'
import type { ConvItem, Frame } from '../../wire/events'
import type { FleetSnapshot, Machine, Session } from '../../wire/view'
import DecisionCard from '../agentloop/DecisionCard.vue'
import ChatPane from './ChatPane.vue'

const SID = 'fleet-session-19'
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
let pinia: Pinia
let pane: VueWrapper | undefined
let layout: ReturnType<typeof installFakeLayout>
let socket: { pinia: Pinia; dispatch: (raw: string) => void }
let posts: { path: string; body: unknown }[]
let replies: Response[]

// relay 真实产出的机群快照，只改这一个对话与它所在的电脑。
function snapshot(control: object | undefined, over: Partial<Session> = {}, machine: Partial<Machine> = {}) {
  const frame = structuredClone(fixture.legacy) as unknown as Frame & { payload: FleetSnapshot }
  const s = frame.payload.sessions.find((x) => x.id === SID)!
  const runtimeOptions = { source: 'startup', at: '', permission: 'auto', permissionSource: 'machine', permissionLive: 'auto', permissionTracked: true }
  Object.assign(s, { tui: true, runtimeOptions, permissionControl: control }, over)
  Object.assign(frame.payload.machines.find((m) => m.id === s.machineId)!, machine)
  socket.dispatch(JSON.stringify(frame))
  return flushPromises()
}
const chip = () => pane!.find('[data-testid="chat-permission"]')
const shown = () => [chip().attributes('data-state'), chip().text(), chip().element.tagName]
const $ = (id: string) => document.querySelector<HTMLElement>(`[data-testid="${id}"]`)
const click = async (el: Element | null | undefined) => { (el as HTMLElement).click(); await flushPromises() }
const option = (mode: string) => document.querySelector<HTMLButtonElement>(`[data-testid="permission-option"][data-mode="${mode}"]`)
const toasts = () => useToasts().items.value.map((x) => x.message)

beforeEach(() => {
  installTestAuth()
  pinia = createPinia(); setActivePinia(pinia)
  socket = new KiteSocket() as unknown as typeof socket
  socket.pinia = pinia
  layout = installFakeLayout({ height: 800, width: 1440, gutterWidth: 200, rowHeight: () => 40 })
  locale.value = 'zh'; config.mock = false; posts = []; replies = []
  useAuthStore().user = { id: 'userA' } as never
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (init?.method === 'POST' && /permission-switch|\/answer$/.test(path)) {
      posts.push({ path: path.slice(path.indexOf('/sessions/')), body: JSON.parse(String(init.body)) })
      return replies.shift() ?? json({ error: 'unexpected' }, 500)
    }
    return json({ items: [], decisions: [], rev: 0, text: '', support: { supported: true, vendor: 'claude-code', version: '1' } })
  }))
})
afterEach(() => {
  pane?.unmount(); pane = undefined
  for (const x of useToasts().items.value) dismissToast(x.id)
  disposePinia(pinia); layout.restore(); vi.restoreAllMocks(); vi.unstubAllGlobals(); document.body.innerHTML = ''
})

it('输入框旁的权限：各状态与可点性、确认后重提、撤销、结果只说一次、申请卡带回 snapshot', async () => {
  const ready = { approved: 'auto', available: true }
  const request = { requestId: 'pr_1', mode: 'plan', from: 'auto', when: 'after_turn', state: 'queued', at: '' }
  const old = { ...request, requestId: 'pr_old', state: 'applied' }
  await snapshot({ ...ready, last: old })
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey(SID, 'live')] = { items: [] as ConvItem[], epoch: 'e', rev: 0, lastSeq: 0, live: null, olderSeq: 0, support: { vendor: 'claude-code', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0 } as never
  const fleet = useFleetStore()
  pane = mount({ render: () => h(ChatPane, { session: fleet.sessions.find((s) => s.id === SID)! }) }, { attachTo: document.body, global: { plugins: [pinia], stubs: { ChatStaged: true, ChatRecordBar: true, SwitchStatusBar: true, DraftConflictDialog: true, RouterLink: true } } })
  await flushPromises()
  expect(toasts()).toEqual([]) // 打开时不补说旧结果

  // 各状态：文字与可点性。
  const untracked = (permission: string) => ({ runtimeOptions: { source: 'startup', at: '', permission, permissionSource: 'machine' } }) as Partial<Session>
  const custom = { runtimeOptions: { source: 'startup', at: '', permission: 'auto', permissionLive: 'custom', permissionTracked: true } } as Partial<Session>
  const rows: [object | undefined, Partial<Session>, Partial<Machine>, string[]][] = [
    [ready, {}, {}, ['ready', '自动判断', 'BUTTON']],
    [{ ...ready, approved: 'default' }, {}, {}, ['ready', '默认（自动）', 'BUTTON']],
    [ready, custom, {}, ['ready', '自定义', 'BUTTON']],
    [{ ...ready, approved: 'plan' }, untracked('plan'), {}, ['start', '开始时：只做计划', 'BUTTON']],
    [{ ...ready, last: { ...old, state: 'unconfirmed' } }, {}, {}, ['start', '开始时：自动判断', 'BUTTON']],
    [{ ...ready, pending: request }, {}, {}, ['queued', '自动判断', 'BUTTON']],
    [{ ...ready, blocked: 'machine_offline' }, {}, {}, ['blocked', '自动判断', 'BUTTON']],
    [{ ...ready, available: false }, {}, {}, ['blocked', '自动判断', 'BUTTON']],
    [ready, {}, { owned: false }, ['readonly', '自动判断', 'SPAN']],
    [ready, { startedBy: 'userB' }, {}, ['readonly', '自动判断', 'SPAN']],
    [undefined, untracked('auto'), {}, ['readonly', '开始时：自动判断', 'SPAN']], // 旧服务端
  ]
  for (const [control, over, machine, want] of rows) {
    await snapshot(control, over, machine)
    expect(shown(), JSON.stringify([control, over, machine])).toEqual(want)
  }
  for (const over of [{ kind: 'shell' }, { runtimeOptions: undefined }] as Partial<Session>[]) {
    await snapshot(undefined, over)
    expect(chip().exists()).toBe(false)
  }
  await snapshot({ ...ready, blocked: 'machine_offline' })
  await click(chip().element)
  expect([$('permission-note')!.textContent, option('plan')!.disabled]).toEqual(['这台电脑离线了，连上后才能换。', true])
  await click(chip().element)

  // 空闲时直接换；服务端要确认就逐条列，后果变了按新的再问，取消就不再提。
  await snapshot(ready)
  await click(chip().element)
  expect($('permission-when-now')).toBeNull()
  replies = [
    json({ error: 'acknowledgement_required', needs: [{ kind: 'background', count: 2 }] }, 409),
    json({ error: 'acknowledgement_required', needs: [{ kind: 'interrupt' }, { kind: 'background', count: 3 }] }, 409),
  ]
  await click(option('plan'))
  const lines = () => [...document.querySelectorAll('.cd-lines li')].map((x) => x.textContent!.trim())
  expect(lines()).toEqual(['后台还有 2 个任务在跑，换的时候会停掉。'])
  await click(document.querySelector('.cd-confirm'))
  expect(lines()).toEqual(['Claude Code 正在做的这一步会被停掉，换好后接着原来的对话继续。', '后台还有 3 个任务在跑，换的时候会停掉。'])
  await click(document.querySelector('.cd-cancel'))
  expect(lines()).toEqual([])
  const base = `/sessions/${SID}/permission-switch`
  expect(posts.splice(0)).toEqual([
    { path: base, body: { mode: 'plan', when: 'now' } },
    { path: base, body: { mode: 'plan', when: 'now', acknowledge: ['background'] } },
  ])

  // 正在回答：默认答完再换，排着时可以不换了。
  conv.entries[convKey(SID, 'live')] = { ...conv.entries[convKey(SID, 'live')]!, items: [{ id: 't1', seq: 1, kind: 'turn', at: Date.now(), startedAt: Date.now(), state: 'running' }] }
  await flushPromises()
  await click(chip().element)
  replies = [json({ request, merged: false }), json({ request: { ...request, state: 'cancelled' } })]
  await click(option('plan'))
  expect(chip().attributes('data-state')).toBe('queued')
  await click(chip().element)
  expect($('permission-note')!.textContent).toContain('这一轮答完后换成「只做计划」')
  await click($('permission-undo'))
  expect(posts.splice(0)).toEqual([{ path: base, body: { mode: 'plan', when: 'after_turn' } }, { path: `${base}/pr_1/cancel`, body: {} }])
  expect(chip().attributes('data-state')).toBe('ready')

  // 结果：看着它换的才说，快照再来几次也只说一次。
  const second = { ...request, requestId: 'pr_2', state: 'applying' }
  await snapshot({ ...ready, pending: second })
  expect(shown()).toEqual(['applying', '只做计划', 'BUTTON'])
  const done = { ...ready, approved: 'plan', last: { ...second, state: 'applied' } }
  for (let i = 0; i < 3; i++) await snapshot(done)
  expect(toasts()).toEqual(['已换成「只做计划」'])
  await snapshot({ ...ready, pending: { ...second, requestId: 'pr_3' } })
  await snapshot({ ...ready, last: { ...second, requestId: 'pr_3', state: 'failed', reason: 'switch_reverted' } })
  expect(toasts().at(-1)).toBe('没换成，已回到「自动判断」。新的设置没能启动。')

  // 智能体的申请卡：内容取自卡的 context，答复带回 snapshot；被刷新时留在原位并请再看一眼。
  const card = (snap: string, count: number) => ({ id: 'ps_1', kind: 'permission_switch', status: 'pending', question: '', options: ['approve', 'decline'], sessionId: SID, sessionTitle: '登录页文案', asker: { kind: 'session', name: '主持' }, createdAt: '2026-01-01T00:00:00Z', context: JSON.stringify({ from: 'auto', mode: 'acceptEdits', when: 'now', needs: [{ kind: 'background', count }], reason: '文件多', snapshot: snap }) })
  const decisions = useDecisionsStore()
  const push = async (snap: string, count: number) => { socket.dispatch(JSON.stringify({ type: 'decision.updated', payload: card(snap, count) })); await flushPromises() }
  await push('h1', 1)
  const deck = mount({ render: () => decisions.items.map((d) => h(DecisionCard, { key: d.id, decision: d })) }, { global: { plugins: [pinia] } })
  expect(deck.get('[data-testid="psc-title"]').text()).toBe('主持想把「登录页文案」的权限换成「自动接受改动」')
  expect(deck.findAll('[data-testid="psc-line"]').map((x) => x.text())).toEqual(['现在是「自动判断」。', '换了之后，改文件不问你，其他操作仍会问。', '理由：文件多', '同意后马上换，对话内容都在。', '后台还有 1 个任务在跑，换的时候会停掉。'])
  // 目标对话自己设过定时：多写一句；对话取不到时不写。
  const timers = '它自己设的定时，换了以后可能不再触发'
  expect(deck.text()).not.toContain(timers)
  await snapshot({ ...ready, ownTimers: true })
  expect(deck.findAll('[data-testid="psc-line"]').at(-1)!.text()).toContain(timers)
  replies = [json({ error: 'acknowledgement_required', decision: card('h2', 2) }, 409), json({ decision: { ...card('h2', 2), status: 'answered' } })]
  await deck.get('[data-testid="psc-yes"]').trigger('click')
  await flushPromises()
  expect(toasts().at(-1)).toBe('情况有变，卡片已更新，请再看一眼。')
  expect(deck.text()).toContain('后台还有 2 个任务')
  await deck.get('[data-testid="psc-yes"]').trigger('click')
  await flushPromises()
  expect(posts.map((p) => p.body)).toEqual([{ answer: 'approve', snapshot: 'h1' }, { answer: 'approve', snapshot: 'h2' }])
  expect(deck.find('[data-testid="decision-card"]').exists()).toBe(false)
  deck.unmount()
})

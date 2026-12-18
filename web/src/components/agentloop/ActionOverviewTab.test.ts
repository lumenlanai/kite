import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { defineComponent, h, nextTick } from 'vue'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import type { DossierView } from '../../api/actionDossier'
import { locale } from '../../i18n'
import { useWaitingCount } from '../../composables/useWaitingCount'
import { useAgentWorkStore } from '../../stores/agentWork'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import type { DecisionView } from '../../wire/events'
import type { Session } from '../../wire/view'
import office from '../../assets/scene/px/office.json'
import sheet from '../../assets/scene/px/sheet.json'
import ActionOverviewTab from './ActionOverviewTab.vue'
import { idlePose, poseOf } from './scene/sceneCanvas'
import { stageScale } from './scene/sceneSprites'
import { boardPaper, critArea, criteriaCardRect, deskCutouts, deskSetOf, goalTextRect, intersects, layoutFor, tagRects, waitSign } from './scene/sceneLayout'
import { setAgentLooks } from '../../util/agentDisplay'
import { getActionConcurrency, setActionConcurrency } from '../../api/actionConcurrency'
import { resetActionConcurrencyCache } from '../../composables/useActionConcurrency'
import ActionConcurrencyChip from './ActionConcurrencyChip.vue'
import KSelect from '../ui/KSelect.vue'

vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
vi.mock('../../api/memberEvents', async (orig) => ({
  ...(await orig<object>()),
  getMemberEvents: async () => ({ prefs: { taskId: 't_qx', events: [], intervalSeconds: 60, stalledSeconds: 600 }, events: [], cursor: '', hasMore: false, pending: [] }),
}))
// 并发上限：服务端换成内存里的 limits（徽标与场景读的是同一个接口）。
const cap = vi.hoisted(() => ({ limits: new Map<string, number>() }))
vi.mock('../../api/actionConcurrency', async (orig) => {
  const view = (id: string) => ({ maxConcurrent: cap.limits.get(id) ?? 10, running: 0, remaining: 0, full: false })
  return { ...(await orig<object>()), getActionConcurrency: vi.fn(async (id: string) => view(id)), setActionConcurrency: vi.fn(async (id: string, n: number) => (cap.limits.set(id, n), view(id))) }
})

// ── 桩：只替换这个环境没有的东西。素材 json 是真实文件；图片地址返回空 Blob，位图的宽高按 sheet.json atlases 登记的尺寸给。 ──
const T0 = Date.parse('2026-12-04T10:00:00Z')
const ago = (min: number) => new Date(T0 - min * 60_000).toISOString()
let width = 1000
let reduced = false
let observers: ((entries: { contentRect: { width: number } }[]) => void)[] = []
const sizeOf = (url: string) => (sheet.atlases as Record<string, { width: number; height: number }>)[url.split('/').pop()!.split('?')[0]!]
let wrapper: VueWrapper | undefined

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  width = 1000
  reduced = false
  observers = []
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] })
  vi.setSystemTime(T0)
  vi.stubGlobal('ResizeObserver', class { constructor(cb: (e: { contentRect: { width: number } }[]) => void) { observers.push(cb) } observe() {} disconnect() {} })
  vi.stubGlobal('IntersectionObserver', class { observe() {} disconnect() {} })
  vi.stubGlobal('matchMedia', () => ({ matches: reduced, addEventListener() {}, removeEventListener() {} }))
  vi.stubGlobal('devicePixelRatio', 1)
  vi.stubGlobal('fetch', vi.fn(async (url: string) => ({ ok: true, blob: async () => Object.assign(new Blob([]), { url }) })))
  vi.stubGlobal('createImageBitmap', async (blob: Blob & { url?: string }) => ({ ...sizeOf(String(blob.url ?? '')), close() {} }))
  Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => width })
  void setActionConcurrency('t_qx', 10)
  resetActionConcurrencyCache()
  vi.mocked(getActionConcurrency).mockClear()
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  for (const k of ['clientWidth', 'clientHeight']) Reflect.deleteProperty(HTMLElement.prototype, k)
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => false })
})

// ── 夹具：一条进行中的行动，八位在岗成员、一位已下班、一位交接前的主持；lanes(n) 是 n 位在做的成员 L0、L1… ──
type St = 'working' | 'waiting' | 'roundDone' | 'background' | 'failed' | 'starting'
const PHASE: Record<St, Partial<Session>> = {
  working: { phase: 'turn_running' },
  waiting: { blocked: true, phase: 'turn_running', phaseWaiting: true },
  roundDone: { phase: 'ready' },
  background: { phase: 'ready', backgroundShells: 1 },
  failed: { phase: 'turn_failed' },
  starting: { phase: 'preparing' },
}
const BASE: [string, St][] = [['A', 'working'], ['Y', 'working'], ['C', 'waiting'], ['D', 'roundDone'], ['E', 'failed'], ['F', 'background'], ['G', 'starting'], ['H', 'working']]
const lanes = (n: number, from = 0): [string, St][] => Array.from({ length: n }, (_, i) => [`L${i + from}`, 'working'])
const task = (role: string, lane?: string) => ({ id: 't_qx', title: '牵线', codename: '牵线', role, ...(lane ? { lane } : {}) }) as unknown as Session['task']
const session = (id: string, extra: Partial<Session>) => ({ id, machineId: 'PC-B', agent: 'claude', vendor: 'claude-code', workspace: '~/p', startedVia: 'web', tui: true, running: true, startedAt: ago(300), updatedAt: ago(1), title: `claude · ${id}`, ...extra }) as unknown as Session
const members = (spec: [string, St][], from = 0) => spec.map(([lane, st], i) => session(`s_${lane}`, { startedAt: ago(200 - (i + from)), task: task('member', lane), ...PHASE[st] } as Partial<Session>))
const everyone = (spec: [string, St][]) => [
  session('s_main', { task: task('main'), phase: 'ready' }),
  session('s_old', { task: task('member', 'Z'), running: false, endedAt: ago(30) }),
  session('s_former', { task: task('former'), running: false, endedAt: ago(90) }),
  ...members(spec),
]
const lanesOf = (spec: [string, St][]) => spec.map(([lane], i) => ({ laneKey: lane, title: `任务 ${lane}`, agent: 'claude', status: 'running', sessionId: `s_${lane}`, updatedAt: ago(i) }))
const row = (id: string, kind: string, state: string, min: number) => ({ kind: 'submission', id, version: 1, data: { laneKey: 'A', kind, state }, createdAt: ago(min), updatedAt: ago(min) })
const dossier = (spec: [string, St][], log: DossierView['log'] = []): DossierView => ({
  action: { id: 't_qx', codename: '牵线', state: 'active', brief: '一个小团队把自己网页应用的新版发出去', dossierRevision: 1, goalDoc: '目标.md', mainSessionId: 's_main', createdAt: ago(900), updatedAt: ago(1) },
  refs: [], keyDocs: [], docsTotal: 0, docsStamp: 0, log,
  lanes: lanesOf(spec) as DossierView['lanes'],
  todos: [{ id: 1, body: '审 A 路交付', who: 'host', state: 'open', createdAt: ago(30), updatedAt: ago(30) }] as DossierView['todos'],
  criteria: [{ id: 'c1', title: '新版发出去', state: 'met', sortOrder: 1, version: 1 }, { id: 'c2', title: '回退可用', state: 'active', progress: 40, sortOrder: 2, version: 1 }, { id: 'c3', title: '迁移无损', state: 'pending', sortOrder: 3, version: 1 }] as DossierView['criteria'],
  submissions: [row('r1', 'delivery', 'host_passed', 600), row('r2', 'delivery', 'submitted', 90), row('r3', 'delivery', 'shown_to_user', 30), row('r4', 'ruling', 'host_passed', 700)],
})
const groupOf = () => useAgentWorkStore().groups.find((g) => g.taskId === 't_qx')!
async function show(spec: [string, St][] = BASE, log: DossierView['log'] = []) {
  useFleetStore().sessions = everyone(spec)
  wrapper = mount(ActionOverviewTab, { props: { dossier: dossier(spec, log), group: groupOf() }, attachTo: document.body })
  await flushPromises()
  return wrapper
}
// 机群里的会话变了（成员进门 / 换状态），页面把新的组与档案传下来。
async function update(spec: [string, St][], log: DossierView['log'] = []) {
  useFleetStore().sessions = everyone(spec)
  await wrapper!.setProps({ dossier: dossier(spec, log), group: groupOf() })
  await flushPromises()
}
const all = (sel: string) => [...document.body.querySelectorAll<HTMLElement>(sel)]
const one = (sel: string) => document.body.querySelector<HTMLElement>(sel)
const people = () => Object.fromEntries(all('[data-testid="scene-member"]').map((el) => [el.dataset.lane!, el]))
const looks = () => Object.fromEntries(Object.entries(people()).map(([lane, el]) => [lane, el.dataset.look]))
const plays = () => one('[data-testid="action-scene"]')!.dataset.plays
const root = () => one('[data-testid="action-scene"]')!.dataset
const seats = () => Object.fromEntries(Object.entries(people()).map(([lane, el]) => [lane, el.dataset.seat]))
// 覆盖层里全部件的位置与尺寸（走动、改上限前后要一样）。
const boxes = () => all('[data-testid^="scene-"]').map((el) => [el.dataset.testid, el.style.left, el.style.top, el.style.width, el.style.height].join())
async function limit(n: number) {
  await setActionConcurrency('t_qx', n)
  resetActionConcurrencyCache()
}
async function tick(ms: number) {
  vi.advanceTimersByTime(ms)
  await flushPromises()
  await nextTick()
}
const card = (id: string, extra: Partial<DecisionView>) => ({ id, kind: 'action_ask', status: 'pending', createdAt: ago(5), ...extra }) as unknown as DecisionView
const hidden = (v: boolean) => {
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => v })
  document.dispatchEvent(new Event('visibilitychange'))
}

it('概览场景按档案与会话状态摆出成员、目标与交付', async () => {
  await show()
  // 舞台两侧铺延展房间，只是布景：里面没有可点的件。
  expect([all('.scene-side').map((e) => e.dataset.side), all('.scene-side button, .scene-side [data-testid]').length]).toEqual([['left', 'right'], 0])
  const who = people()
  expect(Object.keys(who).sort()).toEqual(BASE.map(([lane]) => lane).sort())
  // 姿态只看会话的状态；档案里每一路都写着「在做」，也不改变这一点。
  for (const [lane, st] of BASE) {
    expect(who[lane]!.dataset.status).toBe(st)
    expect(who[lane]!.dataset.pose).toBe(poseOf(st).row)
    expect(who[lane]!.getAttribute('aria-label')).toContain(lane)
  }
  expect(one('[data-testid="scene-running"]')!.textContent).toContain('8')
  expect(one('[data-testid="scene-goal-met"]')!.textContent).toBe('已达成 1 / 3')
  expect(one('[data-testid="scene-deliveries-count"]')!.textContent).toBe('交付 3')
  expect(one('[data-testid="scene-left-count"]')!.textContent).toBe('已下班 2')
  expect(one('[data-testid="scene-host-todos"]')!.textContent).toBe('待办 1')
  // 摆放与桌面配件用到的道具、各姿态的动作、标记，在真实素材的 json 里都登记着。
  const parts = Object.keys(sheet.props)
  for (const p of [...office.placements, ...office.stage.members.deskSets.flat()].map((x) => x.part)) expect(parts).toContain(p)
  const statuses = ['working', 'background', 'waiting', 'roundDone', 'failed', 'stopped', 'starting', 'offline', 'present'] as const
  const acts = ['sip', 'stretch', 'look', 'hum', 'chat'] as const
  const rowsOf = (id: 'ox' | 'raccoon') => Object.keys(sheet.states[id])
  const marks = Object.keys(sheet.marks)
  for (const [id, poses] of [['ox', [...statuses.map((st) => poseOf(st)), ...acts.map((a) => idlePose(a))]], ['raccoon', [...statuses.map((st) => poseOf(st, true)), ...acts.map((a) => idlePose(a, true))]]] as const) {
    for (const p of poses) {
      expect(rowsOf(id)).toContain(p.row)
      if (p.mark) expect(marks).toContain(p.mark)
    }
  }
  // 头顶不再挂状态角标；目标板是一整张纸，左字右格互不相交、四周留白一致；「等你决定」牌挂在你的工位桌上。
  expect(statuses.flatMap((st) => [poseOf(st).mark, poseOf(st, true).mark]).filter(Boolean)).toEqual([])
  const inside = (a: { x: number; y: number; w: number; h: number }, b: typeof a) => a.x >= b.x && a.y >= b.y && a.x + a.w <= b.x + b.w && a.y + a.h <= b.y + b.h
  expect([inside(goalTextRect, boardPaper), inside(critArea, boardPaper), intersects(goalTextRect, critArea)]).toEqual([true, true, false])
  expect([goalTextRect.x - boardPaper.x, boardPaper.x + boardPaper.w - critArea.x - critArea.w, critArea.y - boardPaper.y]).toEqual([9, 9, 9])
  const desk = office.stage.you.desk
  expect(waitSign.x >= desk.x && waitSign.x + (waitSign.w ?? 0) <= desk.x + desk.w && waitSign.y > desk.y && waitSign.y < desk.y + desk.h).toBe(true)
  // 条件卡立在你的桌面上（接触行在桌面范围内），不落到桌前地面。
  const [l10, card] = [layoutFor(10), criteriaCardRect(layoutFor(10))]
  expect(card.x >= desk.x && card.x + card.w <= desk.x + desk.w && card.y >= desk.y + l10.dy && card.contactY < desk.y + l10.dy + desk.h / 2).toBe(true)
  wrapper!.unmount()
  // 桌数：进门时 = max(上限, 在岗)；按格子编号连续入座，排法随桌数。
  for (const [n, on, desks, rows] of [[5, 3, '5', '4,1'], [12, 14, '14', '4,4,4,2']] as const) {
    await limit(n)
    await show(lanes(on))
    expect([root().desks, root().rows]).toEqual([desks, rows])
    expect(Object.values(seats()).map(Number).sort((a, b) => a - b)).toEqual([...Array(on).keys()])
    wrapper!.unmount()
  }
  // 首帧：读不到上限时先空着，过 1.2 秒按默认上限排。
  resetActionConcurrencyCache()
  vi.mocked(getActionConcurrency).mockRejectedValueOnce(new Error('offline'))
  await show(lanes(3))
  expect(all('[data-testid="scene-member"]')).toHaveLength(0)
  await tick(1200)
  expect([root().desks, all('[data-testid="scene-member"]').length]).toEqual(['10', 3])
  wrapper!.unmount()
  // 造型：前 6 人物种两两不同；进人、走人时在场的人不换；20 人两两不同；同一批人两次挂载相同。
  await show(lanes(6))
  const six = looks()
  expect(new Set(all('[data-testid="scene-member"]').map((el) => el.dataset.species)).size).toBe(6)
  await update(lanes(7))
  const seven = looks()
  for (const lane of Object.keys(six)) expect(seven[lane]).toBe(six[lane])
  await update(lanes(7).filter(([l]) => l !== 'L2'))
  expect(looks()).toEqual(Object.fromEntries(Object.entries(seven).filter(([l]) => l !== 'L2')))
  wrapper!.unmount()
  await show(lanes(20))
  const twenty = looks()
  expect(new Set(Object.values(twenty)).size).toBe(20)
  wrapper!.unmount()
  await show(lanes(20))
  expect(looks()).toEqual(twenty)
  wrapper!.unmount()
  // 工牌、名牌在桌前沿上，配件层只让出它们实际所在的范围：二十种排法的每个座位都不挖桌面上的电脑与配件（含各坐姿换上的前景屏）。
  const size = (part: string, frame: number) => (sheet.props as Record<string, { w: number; h: number }[]>)[part]![frame]!
  type Front = { part: string; frame: number; x: number; y: number }
  const fronts = Object.values(sheet.states).flatMap((st) => Object.values(st as Record<string, { deskContact?: { foreground?: Front | null } }>)).flatMap((r) => (r.deskContact?.foreground ? [r.deskContact.foreground] : []))
  const laptop = office.stage.members.laptop as { frame?: number | null; x: number; y: number }
  const hits: string[] = []
  for (let d = 1; d <= 20; d++) {
    const l = layoutFor(d)
    l.seats.forEach((seat, i) => {
      const items = [...deskSetOf(l, i), ...[...fronts, { part: 'laptop', frame: laptop.frame ?? 1, x: laptop.x, y: laptop.y }].map((p) => ({ ...p, x: seat.x + p.x, y: seat.y + p.y }))]
      for (const [tag, t] of [...Object.entries(tagRects(l, i)), ...deskCutouts(l, i).map((r) => ['cut', r] as const)]) {
        for (const p of items) if (intersects(t, { x: p.x, y: p.y, w: size(p.part, p.frame).w, h: size(p.part, p.frame).h })) hits.push(`${d}:${i}:${tag}:${p.part}`)
      }
    })
  }
  expect(hits).toEqual([])
  // 缩放：首屏表七种设备（容器宽、设备像素比）→ 缩放比，都不换紧凑列表。
  for (const [w, dpr, s] of [[989, 1, 1.03], [1075, 1, 1.12], [1245, 1.25, 1.3], [1179, 2, 1.23], [1221, 2, 1.27], [1629, 1, 1.7], [2269, 1, 2]] as const) {
    expect(stageScale(w, dpr).compact).toBe(false)
    expect(stageScale(w, dpr).s).toBeCloseTo(s, 2)
  }
  // 容器宽与设备像素比：容器比舞台窄时换成紧凑列表（与设备像素比无关），两者读同一份快照。
  for (const [w, dpr, compact, s, K] of [[959, 1, '1', 0, 1], [989, 1, '0', 989 / 960, 1], [989, 1.25, '0', 989 / 960, 2], [1700, 2, '0', 1.5, 3]] as const) {
    width = w
    vi.stubGlobal('devicePixelRatio', dpr)
    expect(stageScale(w, dpr).compact).toBe(compact === '1')
    await show()
    const root = one('[data-testid="action-scene"]')!
    expect(root.dataset.compact).toBe(compact)
    if (!s) expect(one('[data-testid="scene-compact"]')).not.toBeNull()
    else expect([Number(root.dataset.scale), Number(root.dataset.k)]).toEqual([expect.closeTo(s), K])
    expect(Object.fromEntries(Object.entries(people()).map(([lane, el]) => [lane, el.dataset.status]))).toEqual(Object.fromEntries(BASE))
    wrapper!.unmount()
  }
  // 整张放进可用高度：按宽和高取较小的缩放；低于可读下限 0.8 时停在下限、按住拖动平移，移动不超过 4px 仍是点击。
  expect(stageScale(1700, 1, 960, { height: 600, stageH: 948 })).toMatchObject({ s: 0.8, pan: true })
  let height = 0
  Object.defineProperty(HTMLElement.prototype, 'clientHeight', { configurable: true, get: () => height })
  const ptr = (type: string, y: number, el: EventTarget = window) => el.dispatchEvent(new MouseEvent(type, { clientX: 100, clientY: y, bubbles: true }))
  for (const [room, pan] of [[560, undefined], [400, '1']] as const) {
    ;[width, height] = [1300, room]
    vi.stubGlobal('devicePixelRatio', 1)
    await show()
    const st = one('[data-testid="scene-stage"]')!
    const at = st.style.transform
    expect([one('[data-testid="action-scene"]')!.dataset.pan, parseFloat(st.style.height) <= room]).toEqual([pan, !pan])
    if (pan) {
      for (const [to, moved] of [[302, false], [340, true]] as const) {
        ptr('pointerdown', 300, st); ptr('pointermove', to); ptr('pointerup', to)
        await nextTick()
        expect(st.style.transform !== at).toBe(moved)
      }
      const hot = one('[data-testid="scene-member"]')!
      hot.click() // 拖完松手那一下
      await nextTick()
      expect(hot.dataset.reacting).toBeUndefined()
      ptr('pointerdown', 300, hot); ptr('pointerup', 301); hot.click()
      await nextTick()
      expect(hot.dataset.reacting).toBe('1')
    }
    wrapper!.unmount()
  }
})

it('等你决定与顶栏同口径、只数这条行动的，答复后随之变化', async () => {
  const store = useDecisionsStore()
  store.loaded = true
  // 本行动主持问的、本行动成员问的（不带行动号）、别的行动的。
  for (const d of [card('aq_1', { taskId: 't_qx' }), card('aq_2', { sessionId: 's_C' }), card('aq_3', { taskId: 't_other', sessionId: 's_elsewhere' })]) store.applyUpdate(d)
  await show()
  const bar = mount(defineComponent({ setup() { const n = useWaitingCount(); return () => h('i', { 'data-testid': 'bar' }, String(n.value)) } }), { attachTo: document.body })
  await flushPromises()
  const desk = () => one('[data-testid="scene-desk-count"]')!
  expect(bar.get('[data-testid="bar"]').text()).toBe('3')
  expect(desk().textContent).toBe('等你决定 2')
  expect(desk().dataset.gold).toBe('1')
  store.applyUpdate({ ...card('aq_1', { taskId: 't_qx' }), status: 'answered' } as DecisionView)
  await flushPromises()
  expect(bar.get('[data-testid="bar"]').text()).toBe('2')
  expect(desk().textContent).toBe('等你决定 1')
  store.applyUpdate({ ...card('aq_2', { sessionId: 's_C' }), status: 'answered' } as DecisionView)
  await flushPromises()
  expect(desk().textContent).toBe('现在没有等你决定的事')
  expect(desk().dataset.gold).toBeUndefined()
  bar.unmount()
})

it('人多时等你的成员换到工位上，其余人座位不动', async () => {
  // 九人在岗、上限 10：在页头把上限改成 13，场景同一轮加桌，谁也不挪，上限只读了一次。
  const nine: [string, St][] = [...BASE.map(([l, s]): [string, St] => (s === 'waiting' ? [l, 'working'] : [l, s])), ['I', 'working']]
  await show(nine)
  const chip = mount(ActionConcurrencyChip, { props: { taskId: 't_qx', running: 9, memberCount: 9 }, attachTo: document.body })
  await flushPromises()
  expect(root().desks).toBe('10')
  const [seated, placed] = [seats(), all('[data-testid="scene-member"]').map((el) => `${el.style.left} ${el.style.top}`)]
  await chip.get('[data-testid="action-concurrency-chip"]').trigger('click')
  chip.findComponent(KSelect).vm.$emit('update:modelValue', '13')
  await nextTick()
  one('[data-testid="action-concurrency-save"]')!.click()
  await flushPromises()
  expect(root().desks).toBe('13')
  expect([seats(), all('[data-testid="scene-member"]').map((el) => `${el.style.left} ${el.style.top}`)]).toEqual([seated, placed])
  expect(getActionConcurrency).toHaveBeenCalledTimes(1)
  chip.unmount()
  // 二十张桌坐满，J、K 留在溢出区。
  const crowd: [string, St][] = [...nine, ...lanes(11), ['J', 'working'], ['K', 'working']]
  await update(crowd)
  const before = seats()
  expect(Object.keys(before)).toHaveLength(20)
  expect(before.J).toBeUndefined()
  expect(one('[data-testid="scene-overflow"]')!.textContent).toBe('还有 2 位')
  // 溢出区里的 J 举手：与座上坐得最久的不在等的人（最早进门的 A）换位，别人不动。
  const next = crowd.map(([l, s]): [string, St] => (l === 'J' ? [l, 'waiting'] : [l, s]))
  await update(next)
  const after = seats()
  expect(after.J).toBe(before.A)
  expect(after.A).toBeUndefined()
  for (const lane of Object.keys(before).filter((l) => l !== 'A')) expect(after[lane]).toBe(before[lane])
  expect(one('[data-testid="scene-overflow"]')!.textContent).toBe('还有 2 位')
})

it('首次打开不补播，新成员推门进来，离开太久、变化太多或减少动态效果时直接落位', async () => {
  // 上限 8、满座再进一人：同一轮加第 9 张桌（第三排），再推门进来；旧人不挪。
  await limit(8)
  await show(lanes(8))
  expect(plays()).toBe('')
  const eight = seats()
  await update([...lanes(8), ['J', 'working']])
  expect([root().desks, root().rows, plays()]).toEqual(['9', '4,4,1', expect.stringContaining('enter:s_J')])
  expect(seats()).toMatchObject(eight)
  // 再进一人后坐第 9、10 张桌的两人下班：桌数不缩；上限改成 7 后去掉末尾两张空桌（不少于坐着的 8 人）。
  await update([...lanes(8), ['J', 'working'], ['K', 'working']])
  await update(lanes(8))
  expect(root().desks).toBe('10')
  await setActionConcurrency('t_qx', 7)
  await tick(60_000)
  expect(root().desks).toBe('8')
  wrapper!.unmount()
  // 上限 12、在岗 10：J（带派出记录，先坐飞机）与 K 推门进来，坐第三排；门洞里正面出门，单程封顶 8 秒。
  await limit(12)
  const ten = lanes(10)
  await show(ten)
  const dispatch = { id: 9, kind: 'dispatch', body: '成员 J 派出对话', writer: 'relay', at: ago(190) } as DossierView['log'][number]
  const more: [string, St][] = [...ten, ['J', 'working'], ['K', 'working']]
  await update(more, [dispatch])
  const [shape, stageH] = [boxes(), one('[data-testid="scene-stage"]')!.style.height]
  expect(plays()).toContain('enter:s_J@front,side,front,side')
  expect(plays()).toContain('enter:s_K@front,side,front,side')
  expect(people().J).toBeDefined()
  // 走动中（第 7 秒 J 正走过第二排桌前）覆盖层件的位置、尺寸与舞台高都不变。
  await tick(7000)
  expect([boxes(), one('[data-testid="scene-stage"]')!.style.height]).toEqual([shape, stageH])
  await tick(3000)
  expect(plays()).toBe('')
  // 坐第二排第二张桌的人下班：原路走回，门前转背面进门洞。
  const gone = one('[data-testid="scene-member"][data-seat="5"]')!.dataset.lane!
  await update(more.filter(([l]) => l !== gone))
  expect(plays()).toContain(`leave:s_${gone}@side,back,side,back`)
  await tick(9000)
  expect(plays()).toBe('')
  // 页面不可见超过 60 秒：回来时直接落到新状态，不补播。
  hidden(true)
  await update([...more, ['Q', 'working']])
  expect(plays()).toBe('')
  await tick(61_000)
  hidden(false)
  await flushPromises()
  expect(people().Q).toBeDefined()
  expect(plays()).toBe('')
  // 一次进来太多人（超过 6 处变化）：不逐个播。
  await update([...more, ['Q', 'working'], ...lanes(10, 20)])
  expect(plays()).toBe('')
  expect(one('[data-testid="scene-overflow"]')).not.toBeNull()
  // 小动作：同一时刻同样的结果；等你 / 出错的人恒为空；至少有人在一分钟里做过小动作。
  const idles = async () => {
    const seen: string[] = []
    for (let i = 0; i < 60; i++) {
      seen.push(Object.entries(people()).map(([lane, el]) => `${lane}:${el.dataset.idle}`).join(' '))
      await tick(1000)
    }
    return seen
  }
  wrapper!.unmount()
  vi.setSystemTime(T0)
  await show()
  const run1 = await idles()
  expect(run1.some((s) => /:(sip|stretch|look|hum|chat)/.test(s))).toBe(true)
  expect(run1.every((s) => !/[CE]:(sip|stretch|look|hum|chat)/.test(s))).toBe(true)
  wrapper!.unmount()
  vi.setSystemTime(T0)
  await show()
  expect(await idles()).toEqual(run1)
  // 减少动态效果：不播动作，也没有小动作。
  wrapper!.unmount()
  reduced = true
  vi.setSystemTime(T0)
  await show(ten)
  await update(more, [dispatch])
  expect(plays()).toBe('')
  for (let i = 0; i < 30; i++) {
    expect(all('[data-testid="scene-member"]').every((el) => el.dataset.idle === '')).toBe(true)
    await tick(1000)
  }
})

it('点目标板、成员、主持、交付区、已下班、提醒各自先有反应再打开对应详情', async () => {
  useDecisionsStore().applyUpdate(card('aq_1', { taskId: 't_qx' }))
  // 主持桌只摆所用智能体自己的图标：认不出这家就空着，不拿通用图标顶替。
  await show()
  expect(one('[data-testid="scene-host-badge"]')).toBeNull()
  wrapper!.unmount()
  setAgentLooks([{ vendor: 'claude-code', icon: 'claude-code' }])
  await show()
  expect(one('[data-testid="scene-host-badge"] img')!.getAttribute('src')).toBe('/icons/agents/claude-code.svg')
  const open = async (sel: string, reacts = true) => {
    one(sel)!.click()
    await nextTick()
    // 先有反应：热区进入反应态，详情还没出来。
    if (reacts) expect(one(sel)!.dataset.reacting).toBe('1')
    expect(one('[data-testid="scene-pop"]') ?? one('dialog[open], dialog')).toBeNull()
    await tick(300)
  }
  const emitted = () => wrapper!.findComponent({ name: 'ActionScene' }).emitted()
  const close = async () => {
    const x = one('.scene-dialog-x')
    if (x) x.click()
    else document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    await tick(0)
    one('[data-testid="scene-pop"]')?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
    await tick(0)
  }

  await open('[data-testid="scene-board"]')
  expect(one('[data-testid="scene-goal-dialog"]')).not.toBeNull()
  await close()
  await open('[data-testid="scene-deliveries"]')
  expect(all('[data-testid="scene-delivery-row"]')).toHaveLength(3)
  await close()
  await open('[data-testid="scene-left"]')
  expect(all('[data-testid="scene-left-row"]').length).toBe(2)
  await close()
  expect(one('.scene-dialog')).toBeNull()

  // 成员：在等批准的那位（网页认不出选项）只给进对话；其余成员浮层里能进对话。气泡出现与消失，场景里各件的位置不变。
  const layout = () => all('[data-testid="action-scene"] [data-testid]').map((e) => `${e.dataset.testid}:${e.getAttribute('style') ?? ''}`).join('|')
  const before = layout()
  await open('[data-testid="scene-member"][data-lane="C"]')
  expect(one('[data-testid="scene-pop-body"]')!.dataset.kind).toBe('member')
  expect(one('[data-testid="scene-pop-decide"]')).toBeNull()
  expect(layout()).toBe(before)
  await close()
  expect(layout()).toBe(before)
  await open('[data-testid="scene-member"][data-lane="A"]')
  expect(one('[data-testid="scene-pop-decide"]')).toBeNull()
  one('[data-testid="scene-pop-talk"]')!.click()
  expect(emitted().openSession?.[0]).toEqual(['s_A'])
  await open('[data-testid="scene-host"]')
  expect(one('[data-testid="scene-pop-body"]')!.dataset.kind).toBe('host')
  one('[data-testid="scene-pop-talk"]')!.click()
  expect(emitted().openSession?.[1]).toEqual(['s_main'])
  await open('[data-testid="scene-desk"]')
  expect(one('[data-testid="scene-pop-body"]')!.dataset.kind).toBe('desk')
  one('[data-testid="scene-pop-decide"]')!.click()
  expect(emitted().openDecisions).toHaveLength(1)
  await open('[data-testid="scene-alerts"]', false)
  expect(one('[data-testid="scene-pop-body"]')!.dataset.kind).toBe('alerts')
  await flushPromises()
  expect(one('[data-testid="aov-member-alerts"]')).not.toBeNull()
  await close()
  expect(one('[data-testid="scene-pop"]')).toBeNull()
})

it('同时几路上限隐藏时不读，回到前台补读一次', async () => {
  await show()
  const chip = mount(ActionConcurrencyChip, { props: { taskId: 't_qx', running: 1, memberCount: 1 }, attachTo: document.body })
  await flushPromises()
  // 胶囊与场景同时挂着：共用同一个轮询，每一拍只有一笔。
  expect(getActionConcurrency).toHaveBeenCalledTimes(1)
  await tick(60_000)
  expect(getActionConcurrency).toHaveBeenCalledTimes(2)
  hidden(true)
  await tick(180_000)
  expect(getActionConcurrency).toHaveBeenCalledTimes(2)
  hidden(false)
  await flushPromises()
  expect(getActionConcurrency).toHaveBeenCalledTimes(3)
  chip.unmount()
})

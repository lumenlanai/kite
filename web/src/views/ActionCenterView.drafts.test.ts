// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, shallowMount, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { installFakeLayout } from '../test/fakeLayout'
import { locale, t } from '../i18n'
import { useToasts } from '../composables/useToast'
import { useFleetStore } from '../stores/fleet'
import { useGroupsStore } from '../stores/groups'
import GroupCard from '../components/groups/GroupCard.vue'
import type { GroupMemberView, GroupView } from '../wire/events'
import { convKey, useConvStore } from '../stores/conv'
import { useSessionDraftsStore } from '../stores/sessionDrafts'
import { hasOtherDraft } from '../util/draftBadge'
import type { WorkGroup } from '../stores/agentWork'
import type { Session } from '../wire/view'
import ChatPane from '../components/chat/ChatPane.vue'
import TaskConversationList from '../components/agentloop/TaskConversationList.vue'
import { actionSection, useAgentWorkStore } from '../stores/agentWork'
import { markTaskOpened } from '../api/history'
import { listHeadlessCalls } from '../api/actionCenter'
import type { TaskListItem } from '../api/tasks'
import ActionCenterView from './ActionCenterView.vue'
import { mergeByTime } from './actionCenter/listOrder'

// 切到别的对话后，原来那个对话里没发出的话要有提醒：会话卡片与对话行上挂「草稿」小标，当前打开的那一个不挂；
// 只有空白不算草稿；只有附件也算（只在本浏览器）；别处清掉草稿的帧到了以后小标撤掉。
vi.mock('../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../api/convApi')>()),
  listMessages: async () => ({ items: [], pendingDeliveryCount: 0 }),
  getDraft: async () => ({ text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }),
  putDraft: async (_s: string, d: { text: string }) => ({ text: d.text, rev: 1, deliveryId: '', clientId: '', updatedAt: '' }),
}))

// 行动页的路由：地址栏是响应式的，replace 真的改它（深链落点与「地址栏跟着用户走」两段都读它）。
const route = reactive({ path: '/actions', query: {} as Record<string, string> })
vi.mock('vue-router', async (orig) => ({
  ...(await orig<typeof import('vue-router')>()),
  useRoute: () => route,
  useRouter: () => ({ replace: vi.fn(async (to: { query: Record<string, string> }) => { route.query = { ...to.query } }), push: vi.fn() }),
}))
let records: TaskListItem[] = []
vi.mock('../api/tasks', async (orig) => ({
  ...(await orig<typeof import('../api/tasks')>()),
  listCompanionTasks: async () => Object.assign([...records], { endedNext: '' }),
}))
// 受控行动：只有 calls.on 时才由这里供数（其余用例仍走原实现）；listHeadlessCalls 只计数、不改行为。
const calls = vi.hoisted(() => ({ on: false, listed: false, state: 'running' }))
vi.mock('../api/actionCenter', async (orig) => {
  const real = await orig<typeof import('../api/actionCenter')>()
  const now = new Date().toISOString()
  const project = () => ({ id: 'ap_run', title: '发布准备', objective: '完成变更与发布前审查', contextRefs: [], contractRef: { projectId: 'demo', documentId: 'contract', version: 1 }, limitsSnapshot: { maxParallelWorkers: 4, maxAttemptsPerWorkOrder: 2, maxDelegationDepth: 1 }, state: calls.state, revision: 1, createdAt: now, updatedAt: now })
  return {
    ...real,
    listHeadlessCalls: vi.fn(real.listHeadlessCalls),
    listActionProjects: (...a: Parameters<typeof real.listActionProjects>) => calls.on ? Promise.resolve({ projects: calls.listed ? [project()] : [], arranging: [], total: 1, nextCursor: '' }) : real.listActionProjects(...a),
    getActionProject: (id: string) => calls.on ? Promise.resolve({ project: project(), workOrders: [], workReports: [], queuePositions: {} }) : real.getActionProject(id),
    getActionInbox: (id: string) => calls.on ? Promise.resolve([]) : real.getActionInbox(id),
    getActionPlanRevisions: (id: string) => calls.on ? Promise.resolve({ revisions: [] }) : real.getActionPlanRevisions(id),
  }
})
vi.mock('../api/history', async (orig) => ({ ...(await orig<typeof import('../api/history')>()), markTaskOpened: vi.fn(async () => null) }))

const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true, MeterRing: true }
const mk = (id: string, over: Record<string, unknown> = {}) => ({ id, machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true, workspace: '/ws/proj', ...over }) as unknown as Session
const main = mk('s1')
const member = mk('s2')
const group = { key: 'task-1', kind: 'task', name: '回看与送达', taskId: 'tk_1', main, members: [member], former: [], sessions: [main, member], total: 2, active: 2, runningMembers: 1, startingMembers: 0, waiting: 0, working: 0, latest: '' } as unknown as WorkGroup

let layout: ReturnType<typeof installFakeLayout> | null = null
let pane: VueWrapper
let list: VueWrapper
const badge = (id: string) => list.find(`[data-testid="tcl-draft-${id}"]`)

beforeEach(() => {
  layout = installFakeLayout({ height: 600, width: 1280, gutterWidth: 200, rowHeight: () => 40 })
  setActivePinia(createPinia())
  locale.value = 'zh'
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items: [], epoch: 'e1', rev: 0, lastSeq: 0, live: null, olderSeq: 0,
    support: { vendor: 'claude-code', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
})
afterEach(() => {
  pane?.unmount()
  list?.unmount()
  pane = list = undefined as unknown as VueWrapper
  layout?.restore()
  layout = null
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('草稿提醒', () => {
  it('切到别的对话后原会话卡片显示草稿，发出后撤掉', async () => {
    const drafts = useSessionDraftsStore()
    pane = mount(ChatPane, { props: { session: main }, global: { stubs: STUBS }, attachTo: document.body })
    list = mount(TaskConversationList, { props: { group, selectedId: 's1' }, global: { stubs: STUBS } })
    await flushPromises()
    const type = async (text: string) => {
      const el = pane.get('textarea').element as HTMLTextAreaElement
      el.value = text
      await pane.get('textarea').trigger('input')
      await flushPromises()
    }

    // 在 s1 的输入框里写了半句；s1 正是现在打开的这一个，不挂小标。
    await type('写了一半')
    expect(drafts.has('s1')).toBe(true)
    expect(badge('s1').exists()).toBe(false)
    expect(hasOtherDraft(group.sessions, 's1', drafts.has)).toBe(false)

    // 切到 s2：s1 的对话行和所在的会话卡片都挂上「草稿」。
    await list.setProps({ selectedId: 's2' })
    expect(badge('s1').exists()).toBe(true)
    expect(badge('s1').text()).toBe('草稿')
    expect(hasOtherDraft(group.sessions, 's2', drafts.has)).toBe(true)

    // 只有空白不算草稿；发出（输入框清空）后小标撤掉。
    await type('   ')
    expect(badge('s1').exists()).toBe(false)
    expect(hasOtherDraft(group.sessions, 's2', drafts.has)).toBe(false)

    // 别处（另一台设备）给 s2 留了草稿：帧一到就挂上；对方清掉草稿的帧到了就撤掉。
    drafts.applyFrame({ sessionId: 's2', hasDraft: true, rev: 3 })
    await list.setProps({ selectedId: 's1' })
    expect(badge('s2').exists()).toBe(true)
    drafts.applyFrame({ sessionId: 's2', hasDraft: false, rev: 4 })
    await flushPromises()
    expect(badge('s2').exists()).toBe(false)

    // 只有附件（本机输入框里没发出的文件）也算。
    drafts.setFiles('s2', true)
    await flushPromises()
    expect(badge('s2').exists()).toBe(true)
    // 已经结束的对话没法再发，不提醒。
    expect(hasOtherDraft([{ id: 's2', running: false }], 's1', drafts.has)).toBe(false)
  })
})

// 地址栏深链指向一条已结束的行动、而它的对话都已移除（「回看与送达」）：
// 落点只定一次，分组怎么变都不再重选、不再连发「最近打开」，用户点到别处就留在别处，地址栏跟着走。
describe('深链落点', () => {
  const rec = (id: string, status: TaskListItem['status'] = 'ended'): TaskListItem =>
    // 结束时间取「一小时前」：历史栏只列最近 30 天，写死日期过一个月就会被藏起来。
    ({ id, title: id, codename: id, status, createdAt: new Date(Date.now() - 2 * 3600_000).toISOString(), endedAt: new Date(Date.now() - 3600_000).toISOString(), members: 2, running: 0, waiting: 0 })
  const regroup = async (n: number) => {
    for (let i = 0; i < n; i++) {
      records = [...records, rec(`tk_x${records.length}`)]
      await useAgentWorkStore().refreshRecords()
      await flushPromises()
    }
  }

  it('指定对话已不在：只落一次，之后由用户的点击决定，输入框里的字不被清掉', async () => {
    records = [rec('tk_seen'), rec('tk_other')]
    route.query = { task: 'task:tk_seen', session: 's_removed' }
    vi.mocked(markTaskOpened).mockClear()
    const view = shallowMount(ActionCenterView, { global: { stubs: STUBS }, attachTo: document.body })
    await useAgentWorkStore().refreshRecords()
    await flushPromises()
    const opened = vi.mocked(markTaskOpened)
    const selected = () => view.findAll('.ac-task-row.on').map((x) => x.attributes('data-testid'))

    // W1：分组变 5 次，落点只生效一次、「最近打开」只发一次；地址栏更正为这条行动本身。
    await regroup(5)
    expect(opened).toHaveBeenCalledTimes(1)
    expect(opened).toHaveBeenCalledWith('tk_seen')
    expect(selected()).toEqual(['ac-task-task:tk_seen'])
    expect(route.query).toEqual({ task: 'task:tk_seen' })

    // W2：用户点另一条，分组再变，选中的仍是用户点的那条，地址栏换过去。
    await view.get('[data-testid="ac-task-task:tk_other"] button.ac-item').trigger('click')
    await flushPromises()
    await regroup(2)
    expect(selected()).toEqual(['ac-task-task:tk_other'])
    expect(route.query.task).toBe('task:tk_other')

    // W3：再点开一场行动、在输入框里写了半句，分组变化后字还在。
    await view.get('[data-testid="ac-item-row-ap_demo"] button.ac-item').trigger('click')
    await flushPromises()
    const input = view.get('[data-testid="ac-say-input"]')
    await input.setValue('写了一半')
    await regroup(2)
    expect((view.get('[data-testid="ac-say-input"]').element as HTMLTextAreaElement).value).toBe('写了一半')
    expect(route.query.task).toBeUndefined()
    view.unmount()
  })

  it('会话在、分组晚到：不弹「已不可用」，分组到了就选中；会话真不存在才弹', async () => {
    records = []
    const fleet = useFleetStore()
    fleet.synced = true
    fleet.sessions = [mk('s_late')]
    route.query = { session: 's_late' }
    const view = shallowMount(ActionCenterView, { global: { stubs: STUBS }, attachTo: document.body })
    await flushPromises()
    expect(useToasts().items.value.map((x) => x.message)).not.toContain(t('notify.sessionUnavailable'))
    expect(route.query).toEqual({ session: 's_late' })

    fleet.sessions = [mk('s_late', { task: { id: 'tk_late', role: 'main' } })]
    await flushPromises()
    expect(route.query).toEqual({ task: 'task:tk_late', session: 's_late' })
    expect(useToasts().items.value.map((x) => x.message)).not.toContain(t('notify.sessionUnavailable'))

    vi.spyOn(fleet, 'resolveSession').mockResolvedValue(null)
    route.query = { session: 's_none' }
    await flushPromises()
    expect(useToasts().items.value.map((x) => x.message)).toContain(t('notify.sessionUnavailable'))
    view.unmount()
  })
  it('群帧到后只收纳专开且只有主对话的会话，深链与移出仍可用', async () => {
    records = [rec('tk_named', 'active')]
    const fleet = useFleetStore()
    fleet.synced = true
    const task = (sid: string, id: string, role = 'main') => mk(sid, { task: { id, role } })
    fleet.sessions = [task('s_group', 'tk_group'), task('s_pick', 'tk_pick'), task('s_named', 'tk_named'),
      task('s_team', 'tk_team'), task('s_child', 'tk_team', 'member')]
    route.query = { session: 's_group' }
    const wrapper = shallowMount(ActionCenterView, { global: { stubs: STUBS }, attachTo: document.body })
    await useAgentWorkStore().refreshRecords()
    await flushPromises()
    const visible = (id: string) => wrapper.find(`[data-testid="ac-task-task:tk_${id}"]`).exists()
    expect(visible('group')).toBe(true)
    const members = ['group', 'pick', 'named', 'team'].map((id) => ({
      memberId: id, sessionId: `s_${id}`, createdForGroup: id !== 'pick',
    })) as GroupMemberView[]
    const now = new Date().toISOString()
    const group: GroupView = { groupId: 'gg_group', name: '讨论', purpose: '', maxChars: 200, members, nextSeq: 1, rev: 1, createdAt: now, latestAt: now }
    const groups = useGroupsStore()
    groups.applyEvent({ groupId: group.groupId, kind: 'group', rev: 1, group })
    await flushPromises()
    expect(wrapper.findComponent(GroupCard).exists()).toBe(true)
    expect(['group', 'pick', 'named', 'team'].map(visible)).toEqual([false, true, true, true])
    expect(route.query.session).toBe('s_group')
    groups.applyEvent({ groupId: group.groupId, kind: 'group', rev: 2, group: { ...group, rev: 2, members: members.slice(1) } })
    await flushPromises()
    expect(visible('group')).toBe(true)
    wrapper.unmount()
  })

})

it('同机 SSH 终端归并并消除幽灵行', async () => {
  const fleet = useFleetStore()
  const work = useAgentWorkStore()
  const startedAt = new Date(Date.now() - 60_000).toISOString()
  const endedAt = new Date().toISOString()
  const terminal = (id: string, action: string, codename?: string) => mk(id, {
    startedAt, updatedAt: startedAt, machineId: '', serverId: 'building',
    target: { kind: 'server', name: 'Build server' }, kind: 'ssh',
    task: { id: action, role: 'main', codename },
  })
  fleet.sessions = [
    terminal('s_shell_first', 'tk_terminal_one'),
    terminal('s_shell_second', 'tk_terminal_two'),
    terminal('s_shell_named', 'tk_named', '运维接入'),
  ]
  records = [
    { id: 'tk_terminal_one', title: 's_shell_first', status: 'active', createdAt: startedAt, members: 1, running: 0, waiting: 0 },
    { id: 'tk_terminal_two', title: 's_shell_second', status: 'active', createdAt: startedAt, members: 1, running: 0, waiting: 0 },
  ]
  await work.refreshRecords()
  expect(work.groups.map((g) => g.name).sort(), 'absorbed terminal record must not create a ghost row').toEqual(['Build server', '运维接入'])
  const grouped = work.groups.find((g) => g.kind === 'terminal')!
  const named = work.groups.find((g) => g.codename)!
  expect(grouped.sessions.map((s) => s.id)).toEqual(['s_shell_first', 's_shell_second'])
  expect(named.sessions.map((s) => s.id)).toEqual(['s_shell_named'])
  expect(actionSection(grouped)).toBe('running')
  fleet.sessions = fleet.sessions.map((s) => ({ ...s, endedAt, running: false }))
  expect(actionSection(work.groups.find((g) => g.kind === 'terminal')!)).toBe('history')
  expect(work.groups.find((g) => g.kind === 'terminal')?.latest).toBe(endedAt)
  records = []
})

it('按活动时间插入终端卡片时保留既有列表次序', () => {
  const at = (key: string, hour: number) => ({ key, at: `2026-12-09T${String(hour).padStart(2, '0')}:00:00Z` })
  const original = [at('priority', 11), at('project', 15), at('chat', 8)]
  const additions = [at('terminal-old', 7), at('terminal-middle', 9), at('terminal-new', 13)]
  expect(mergeByTime(original, additions).map((row) => row.key)).toEqual([
    'terminal-new', 'priority', 'project', 'terminal-middle', 'chat', 'terminal-old',
  ])
  expect(original.map((row) => row.key)).toEqual(['priority', 'project', 'chat'])
})

it('没选中进行中的受控行动时不拉在跑调用，选中后按拍拉，到终态即停', async () => {
  vi.useFakeTimers()
  vi.stubGlobal('fetch', vi.fn(async () => { throw new Error('offline') }))
  Object.assign(calls, { on: true, listed: false, state: 'running' })
  records = []
  route.query = {}
  useFleetStore().synced = true
  vi.mocked(listHeadlessCalls).mockClear()
  const settle = async () => { await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises() }
  const asked = () => vi.mocked(listHeadlessCalls).mock.calls.length
  try {
    // 只有代号行动、没有受控行动：整整一分钟一次都不拉。
    const idle = shallowMount(ActionCenterView, { global: { stubs: STUBS }, attachTo: document.body })
    await settle()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(asked()).toBe(0)
    idle.unmount()

    // 选中进行中的受控行动：立即读一次，之后每 5 秒一拍。
    calls.listed = true
    route.query = { project: 'ap_run' }
    const view = shallowMount(ActionCenterView, { global: { stubs: STUBS }, attachTo: document.body })
    await settle()
    expect(asked()).toBe(1)
    await vi.advanceTimersByTimeAsync(10_000)
    expect(asked()).toBe(3)

    // 这场行动走到终态：不再拉。
    calls.state = 'completed'
    await view.get('[data-testid="ac-item-row-ap_run"] button').trigger('click')
    await settle()
    const settled = asked()
    await vi.advanceTimersByTimeAsync(30_000)
    expect(asked()).toBe(settled)
    view.unmount()
  } finally {
    calls.on = false
    vi.unstubAllGlobals()
    vi.useRealTimers()
  }
})

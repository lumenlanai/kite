// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import HistoryRecordView from './HistoryRecordView.vue'
import type { WorkGroup } from '../../stores/agentWork'

const h = vi.hoisted(() => ({ record: vi.fn(), ensure: vi.fn(async () => {}) }))
vi.mock('../../api/tasks', async (orig) => ({ ...(await orig<typeof import('../../api/tasks')>()), getTaskRecord: h.record }))
vi.mock('../../stores/fleet', () => ({ useFleetStore: () => ({ sessions: [], ensureSessions: h.ensure }) }))

// 录制样本：结束行动后 `kite_get_action` 回的成员字段形状（编号、机器、路径换成假值）；收起过的成员 removed 为真，都带归档编号。
const rec = (n: number, role: string, removed = true) => ({
  agent: 'claude', archiveId: `arch_fake_${n}`, endedAt: `2026-12-05T04:${String(10 + n).padStart(2, '0')}:00Z`,
  ...(role === 'member' ? { goal: `成员任务 ${n}` } : {}), machineId: 'm_fake', machineName: 'ubuntu', removed, role, running: false,
  sessionId: `s_fake_${n}`, startedAt: `2026-12-05T03:${String(10 + n).padStart(2, '0')}:00Z`, title: `对话 ${n}`, workspace: '/fake/ws',
})
const group = { key: 'g', taskId: 'tk_fake', sessions: [], main: undefined } as unknown as WorkGroup
const view = async (members: unknown[], props: { focusSessionId?: string } = {}) => {
  h.record.mockResolvedValue({ id: 'tk_fake', members })
  const w = mount(HistoryRecordView, {
    props: { group, ...props }, attachTo: document.body,
    global: { stubs: { ChatPane: { props: ['session', 'source', 'recordArchiveId'], template: '<i data-testid="pane" :data-source="source" :data-id="session.id" :data-archive="recordArchiveId" />' } } },
  })
  await flushPromises()
  return w
}
const pane = (w: { get: (sel: string) => { attributes: () => Record<string, string> } }) => w.get('[data-testid="pane"]').attributes()

afterEach(() => { document.body.innerHTML = ''; h.ensure.mockClear() })

describe('已结束行动的对话页', () => {
  it('成员都已收起时仍列出主持与成员，默认看主持的记录；只有一个对话都没有时才是空态；已收起的成员不去机群补取', async () => {
    const empty = await view([])
    expect(empty.find('[data-testid="history-record-empty"]').exists()).toBe(true)
    empty.unmount()

    const w = await view([rec(1, 'former'), rec(2, 'main'), rec(3, 'member'), rec(4, 'member', false)])
    expect(w.find('[data-testid="history-record-empty"]').exists()).toBe(false)
    expect(w.get('[data-testid="history-record-chips"]').findAll('button').map((b) => b.text())).toEqual(['前任主持 · 对话 1', '主持 · 对话 2', '成员任务 3', '成员任务 4'])
    expect(pane(w)).toMatchObject({ 'data-source': 'record', 'data-id': 's_fake_2', 'data-archive': 'arch_fake_2' })
    expect(h.ensure.mock.calls.flat(2)).toEqual(['s_fake_4'])
    await w.get('[data-testid="history-record-chip-2"]').trigger('click')
    expect(pane(w)).toMatchObject({ 'data-id': 's_fake_3', 'data-archive': 'arch_fake_3' })
  })

  it('从行动页点某个已收起成员的「看对话」进来时，直接选中那一路', async () => {
    const w = await view([rec(1, 'main'), rec(2, 'member'), rec(3, 'member')], { focusSessionId: 's_fake_3' })
    expect(pane(w)).toMatchObject({ 'data-source': 'record', 'data-id': 's_fake_3', 'data-archive': 'arch_fake_3' })
  })

  it('对话多于 8 个时成员收进「成员对话」浮层：浮层挂在 body 下、不进胶囊行，开合前后胶囊行子节点数不变，选中后出现当前成员胶囊', async () => {
    const w = await view([rec(0, 'main'), ...Array.from({ length: 11 }, (_, i) => rec(i + 1, 'member'))])
    const nav = w.get('[data-testid="history-record-chips"]').element
    const before = nav.children.length
    const btn = w.get('[data-testid="history-record-talks"]')
    expect(btn.text()).toBe('成员对话 · 11')
    expect(w.find('[data-testid="history-talk-picker"]').exists()).toBe(false)

    await btn.trigger('click')
    await flushPromises()
    const picker = document.body.querySelector('[data-testid="history-talk-picker"]')!
    expect(picker.parentElement).toBe(document.body)
    expect(w.element.contains(picker)).toBe(false)
    expect(nav.children.length).toBe(before)
    const items = picker.querySelectorAll<HTMLElement>('[data-testid="history-talk-item"]')
    expect(items.length).toBeGreaterThan(0)
    expect(items.length).toBeLessThanOrEqual(40)

    items[4]!.click()
    await flushPromises()
    expect(document.body.querySelector('[data-testid="history-talk-picker"]')).toBeNull()
    expect(nav.children.length).toBe(before + 1)
    expect(pane(w)).toMatchObject({ 'data-id': 's_fake_5', 'data-archive': 'arch_fake_5' })
    expect(w.get('[data-testid="history-record-chip-current"]').text()).toBe('成员任务 5')
  })
})

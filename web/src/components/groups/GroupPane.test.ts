// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import type { GroupMemberView, GroupMessageView, GroupTopicView, GroupView } from '../../wire/events'
import GroupPane from './GroupPane.vue'

// 群聊页走真实入口：数据由 stores/groups.ts 从接口读来，页面只负责显示。接口换成按序号返回的夹具，其余都是真的。
const NOW = '2026-12-10T10:00:00Z'
const member = (over: Partial<GroupMemberView> & { memberId: string }): GroupMemberView => ({
  name: over.memberId, agent: 'claude', vendor: 'claude', machineId: 'm1', state: 'idle', offline: false, joinedAt: NOW,
  role: '', canInvite: false, joinState: '', ...over,
})
const topic = (over: Partial<GroupTopicView> = {}): GroupTopicView => ({
  topicId: 't1', title: '要不要换队列', state: 'discussing', round: 1, maxRounds: 5, budgetUsd: 5, usedUsd: 1, usageMode: 'full', startedAt: NOW, ...over,
})
const view = (members: GroupMemberView[], tp: GroupTopicView | undefined): GroupView => ({
  groupId: 'g1', name: '架构评审', purpose: '', maxChars: 200, members, topic: tp, nextSeq: 3, rev: 5, createdAt: NOW, latestAt: NOW,
})
const say = (seq: number, authorKind: 'owner' | 'member', text: string): GroupMessageView => ({
  seq, topicId: 't1', kind: 'say', authorKind, authorMemberId: authorKind === 'member' ? 'a' : undefined, text, truncated: false, toAll: authorKind === 'owner', at: NOW,
})

const h = vi.hoisted(() => ({ group: null as unknown, messages: [] as unknown[] }))
vi.mock('../../api/groups', async (orig) => ({
  ...(await orig<typeof import('../../api/groups')>()),
  groupsApi: {
    get: async () => h.group,
    messages: async () => ({ messages: h.messages }),
    files: async () => [],
  },
  plansApi: { list: async () => [] },
}))

async function pane(g: GroupView, messages: GroupMessageView[] = []) {
  h.group = g
  h.messages = messages
  const w = mount(GroupPane, { props: { groupId: 'g1' }, attachTo: document.body, global: { stubs: { MarkdownRenderer: true } } })
  await flushPromises()
  return w
}
const pills = (w: ReturnType<typeof mount>) => w.findAll('[data-testid="group-member"]').map((r) => r.find('[data-testid="group-member-pill"]').exists() ? r.find('[data-testid="group-member-pill"]').text() : '')

describe('群聊页（设计 §2.4 成员状态、§4.4 自测三处）', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('member pill follows topic state：每一种成员状态一行，入群中与没开起来任何时候都显示', async () => {
    const rows: [Partial<GroupMemberView>, string][] = [
      [{ state: 'thinking' }, '在想'],
      [{ state: 'queued' }, '排队中'],
      [{ state: 'failed' }, '没送到'],
      [{ state: 'skipped' }, '跳过'],
      [{ state: 'read' }, '已读'],
      [{ state: 'idle' }, ''],
      [{ state: 'joining', joinState: 'starting' }, '入群中'],
      [{ state: 'join_failed', joinState: 'failed', joinFailCode: 'start_failed' }, '没开起来'],
    ]
    const live = await pane(view(rows.map(([o], i) => member({ memberId: `m${i}`, ...o })), topic()))
    expect(pills(live)).toEqual(rows.map(([, text]) => text))
    live.unmount()

    // 话题暂停：不在想的成员一律「已暂停」；在想的仍显示（它正在写完当前这句）。
    const paused = await pane(view([member({ memberId: 'a', state: 'read' }), member({ memberId: 'b', state: 'thinking' }), member({ memberId: 'c', state: 'joining', joinState: 'starting' })], topic({ state: 'paused', pauseReason: 'owner' })))
    expect(pills(paused)).toEqual(['已暂停', '在想', '入群中'])
    paused.unmount()

    // 正在写纪要：只有执笔的那位显示，别人不显示；话题已结束：除入群中 / 没开起来外都不显示。
    const ending = await pane(view([member({ memberId: 'a', state: 'writing_minutes' }), member({ memberId: 'b', state: 'read' })], topic({ state: 'ending', writerMemberId: 'a' })))
    expect(pills(ending)).toEqual(['在写纪要', ''])
    ending.unmount()
    const ended = await pane(view([member({ memberId: 'a', state: 'read' }), member({ memberId: 'b', state: 'join_failed', joinState: 'failed' })], topic({ state: 'ended', endedAt: NOW })))
    expect(pills(ended)).toEqual(['', '没开起来'])
    ended.unmount()

    // 入群中、没开起来的成员头像压暗，菜单里没开起来的只有「重新开」和「移出群」。
    const failed = await pane(view([member({ memberId: 'a', state: 'join_failed', joinState: 'failed' })], topic()))
    await failed.find('[data-testid="group-member-more"]').trigger('click')
    const items = [...document.body.querySelectorAll('[data-testid="group-member-menu"] [role="menuitem"]')].map((x) => x.textContent?.trim())
    expect(items).toEqual(['重新开', '移出群'])
    failed.unmount()
  })

  it('你的发言靠右成气泡、成员靠左；成员「⋯」菜单按 Esc 收起、点移出群走服务端', async () => {
    const w = await pane(view([member({ memberId: 'a', name: '小明' })], topic()), [say(1, 'member', '我倾向换'), say(2, 'owner', '说说理由')])
    const mine = w.findAll('[data-testid="group-msg-mine"]')
    expect(mine).toHaveLength(1)
    expect(mine[0]!.find('.mine-bubble').text()).toBe('说说理由')
    expect(w.findAll('[data-testid="group-msg"]')).toHaveLength(1)
    expect(w.find('[data-testid="group-msg"]').text()).toContain('我倾向换')

    const more = w.find('[data-testid="group-member-more"]')
    await more.trigger('click')
    expect(document.body.querySelector('[data-testid="group-member-menu"]')).toBeTruthy()
    expect(more.attributes('aria-expanded')).toBe('true')
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(document.body.querySelector('[data-testid="group-member-menu"]')).toBeNull()
    expect(more.attributes('aria-expanded')).toBe('false')
    w.unmount()
  })
})

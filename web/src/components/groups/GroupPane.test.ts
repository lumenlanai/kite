// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { useGroupsStore } from '../../stores/groups'
import type { GroupMemberView, GroupMessageView, GroupTopicView, GroupView } from '../../wire/events'
import GroupPane from './GroupPane.vue'
import GroupQuickComposer from './GroupQuickComposer.vue'
import { groupRing, memberRing, ringOfDot } from './groupsModel'

// 群聊页走真实入口：数据由 stores/groups.ts 从接口读来，页面只负责显示。接口换成夹具，其余都是真的。
const NOW = '2026-12-10T10:00:00Z'
const member = (over: Partial<GroupMemberView> & { memberId: string }): GroupMemberView => ({
  name: over.memberId, agent: 'claude', vendor: 'claude-code', machineId: 'm1', state: 'idle', offline: false, joinedAt: NOW,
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

const h = vi.hoisted(() => ({ group: null as unknown, messages: [] as unknown[], created: [] as unknown[], loadAgents: vi.fn(async () => [{ vendor: 'claude-code', icon: 'claude-code' }, { vendor: 'grok' }]) }))
vi.mock('../../api/config', async (orig) => {
  const mod = await orig<typeof import('../../api/config')>()
  return { ...mod, config: { ...mod.config, mock: false } }
})
vi.mock('../../api/supportedAgents', () => ({ fetchSupportedAgents: h.loadAgents }))
vi.mock('../../api/groups', async (orig) => ({
  ...(await orig<typeof import('../../api/groups')>()),
  groupsApi: {
    get: async () => h.group,
    messages: async () => ({ messages: h.messages }),
    files: async () => [],
    create: async (input: unknown) => { h.created.push(input); return { ...(h.group as GroupView), groupId: 'g2' } },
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

describe('群聊页（成员状态、状态边框、头像与两步开群）', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('member pill follows topic state：成员状态、靠右与 Esc、状态边框、头像标识、两步开群', async () => {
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
    // 状态边框：在想、入群中 = 工作中，没开起来 = 出错，其余没有。
    const rings = live.findAll('[data-testid="group-member"]').map((r) => r.find('.gav .kring').exists() ? r.find('.gav .kring').attributes('data-ring') : '')
    expect(rings).toEqual(['run', '', '', '', '', '', 'run', 'bad'])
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

    // 没开起来的成员菜单里只有「重新开」和「移出群」。
    const failed = await pane(view([member({ memberId: 'a', state: 'join_failed', joinState: 'failed' })], topic()))
    await failed.find('[data-testid="group-member-more"]').trigger('click')
    const items = [...document.body.querySelectorAll('[data-testid="group-member-menu"] [role="menuitem"]')].map((x) => x.textContent?.trim())
    expect(items).toEqual(['重新开', '移出群'])
    failed.unmount()

    // 你的发言靠右成气泡、成员靠左；成员「⋯」菜单按 Esc 收起。
    const w = await pane(view([member({ memberId: 'a', name: '小明' })], topic()), [say(1, 'member', '我倾向换'), say(2, 'owner', '说说理由')])
    const mine = w.findAll('[data-testid="group-msg-mine"]')
    expect(mine).toHaveLength(1)
    expect(mine[0]!.find('.mine-bubble').text()).toBe('说说理由')
    expect(w.find('[data-testid="group-msg"]').text()).toContain('我倾向换')
    await w.find('[data-testid="group-member-more"]').trigger('click')
    expect(document.body.querySelector('[data-testid="group-member-menu"]')).toBeTruthy()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(document.body.querySelector('[data-testid="group-member-menu"]')).toBeNull()
    w.unmount()

    // 头像取各家标识：登记表由头像自己拉一次（只拉一次）；有 icon 的取 /icons/agents/ 下的文件，没有的回落通用图标。
    const avatars = await pane(view([member({ memberId: 'a', vendor: 'claude-code' }), member({ memberId: 'b', vendor: 'grok' })], topic()))
    expect(h.loadAgents).toHaveBeenCalledTimes(1)
    expect(avatars.find('[data-testid="group-member"] img.lg').attributes('src')).toBe('/icons/agents/claude-code.svg')
    expect(avatars.findAll('[data-testid="group-member"]')[1]!.find('i.lg').attributes('style')).toContain('/icons/wb/agent.svg')
    avatars.unmount()

    // 状态边框取值：会话 / 行动沿用原来点的取值；群卡片「用量或轮数到上限 = 等你处理」优先于出错与工作中。
    expect(['running', 'waiting', 'failed', 'done', 'idle'].map(ringOfDot)).toEqual(['run', 'attn', 'bad', '', ''])
    const busy = view([member({ memberId: 'a', state: 'thinking' }), member({ memberId: 'b', state: 'join_failed', joinState: 'failed' })], topic())
    expect(groupRing(busy)).toBe('bad')
    expect(groupRing({ ...busy, topic: topic({ state: 'paused', pauseReason: 'budget' }) })).toBe('attn')
    expect(groupRing({ ...busy, members: [busy.members[0]!] })).toBe('run')
    expect(groupRing({ ...busy, topic: topic({ state: 'ended' }) })).toBe('')
    expect(memberRing(busy.members[0]!)).toBe('run')

    // 两步开群：预填上次那组（每位按同样的电脑、智能体各自新开对话），可删；少于两位不能开；写话题回车开群，群名取前 18 个字。
    const store = useGroupsStore()
    const last = view([member({ memberId: 'a', agent: 'claude', machineId: 'm1', model: 'opus', effort: 'high' }), member({ memberId: 'b', agent: 'codex', machineId: 'm2' }), member({ memberId: 'c', agent: 'gemini', machineId: 'm3' })], topic())
    h.group = last
    store.applyEvent({ groupId: 'g1', rev: 5, kind: 'group', group: last })
    const long = '这是一个超过十八个字的话题名称用来检查群名截断'
    const quick = mount(GroupQuickComposer, { attachTo: document.body })
    await flushPromises()
    expect(quick.findAll('[data-testid="group-quick-chip"]')).toHaveLength(3)
    await quick.find('[data-testid="group-quick-topic"]').setValue(long)
    await quick.findAll('.gq-x')[2]!.trigger('click')
    await quick.findAll('.gq-x')[1]!.trigger('click')
    expect(quick.find('[data-testid="group-quick-hint"]').text()).toBe('至少要两位成员')
    expect(quick.find('[data-testid="group-quick-start"]').attributes('disabled')).toBeDefined()
    await quick.find('[data-testid="group-quick-topic"]').trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(h.created).toHaveLength(0)
    quick.unmount()
    const again = mount(GroupQuickComposer, { attachTo: document.body })
    await flushPromises()
    await again.find('[data-testid="group-quick-topic"]').setValue(long)
    await again.find('[data-testid="group-quick-topic"]').trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(h.created).toHaveLength(1)
    expect(h.created[0]).toMatchObject({
      name: '这是一个超过十八个字的话题名称用来检…', topic: long, maxChars: 200, maxRounds: 5, budgetUsd: 5,
      members: { pick: [], new: [{ machineId: 'm1', agent: 'claude', model: 'opus', effort: 'high' }, { machineId: 'm2', agent: 'codex' }, { machineId: 'm3', agent: 'gemini' }] },
    })
    again.unmount()
  })
})

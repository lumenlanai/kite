// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { reloadAsideState } from '../../composables/useAsideState'
import { locale } from '../../i18n'
import { useGroupsStore } from '../../stores/groups'
import type { GroupMemberView, GroupMessageView, GroupTopicView, GroupView } from '../../wire/events'
import GroupCard from './GroupCard.vue'
import GroupPane from './GroupPane.vue'
import GroupQuickComposer from './GroupQuickComposer.vue'
import { memberRing } from './groupsModel'

// 群聊页走真实入口：数据由 stores/groups.ts 从接口读来，页面只负责显示。接口换成夹具，其余都是真的。
const NOW = '2026-12-10T10:00:00Z'
const member = (over: Partial<GroupMemberView> & { memberId: string }): GroupMemberView => ({
  name: over.memberId, agent: 'claude', vendor: 'claude-code', machineId: 'm1', state: 'idle', offline: false, joinedAt: NOW,
  role: '', canInvite: false, joinState: '', kind: 'agent', ...over,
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

const h = vi.hoisted(() => ({
  group: null as unknown, messages: [] as unknown[], created: [] as unknown[],
  loadAgents: vi.fn(async () => [{ vendor: 'claude-code', icon: 'claude-code' }, { vendor: 'grok' }]),
  download: vi.fn(async () => true),
  // 成员增删接口：返回「去掉被移出的人」的新视图，和服务端一致。
  updateMembers: vi.fn(async (_id: string, body: { remove?: string[] }) => {
    const cur = h.group as GroupView
    return { ...cur, rev: cur.rev + 1, members: cur.members.filter((m) => !body.remove?.includes(m.memberId)) }
  }),
}))
vi.mock('../../api/groupFiles', () => ({
  readGroupFileContent: async (_f: unknown, name: string) => ({ reqId: '', status: 'ok', name, size: 12, contentB64: btoa('# minutes'), lang: 'markdown' }),
  downloadGroupFile: h.download,
}))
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
    updateMembers: h.updateMembers,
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

describe('群聊页（成员状态、头像细圈、纪要卡与全文预览、外部成员、两步开群）', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
    localStorage.setItem('kite.conv.asideCollapsed', '0')
    reloadAsideState()
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('member pill follows topic state：成员状态、靠右与 Esc、头像细圈与标识、纪要卡与全文预览、外部成员、两步开群', async () => {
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
    // 头像细圈：在想、入群中 = 工作中，没开起来 = 出错，其余没有。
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
    const ended = await pane(view([member({ memberId: 'a', state: 'read' }), member({ memberId: 'b', state: 'join_failed', joinState: 'failed', joinFailCode: 'machine.offline' })], topic({ state: 'ended', endedAt: NOW })))
    expect(pills(ended)).toEqual(['', '没开起来'])
    expect(ended.findAll('[data-testid="group-member"]')[1]!.text()).toContain('m1 离线，没开起来')
    ended.unmount()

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

    // 右栏与对话页同一份收起记忆：收起后只剩展开钮，记忆写进同一个键；展开后成员栏回来。
    const aside = await pane(view([member({ memberId: 'a' })], topic()))
    expect(aside.find('[data-testid="group-aside"]').attributes('data-collapsed')).toBe('0')
    await aside.find('[data-testid="group-aside-collapse"]').trigger('click')
    expect(aside.find('[data-testid="group-aside"]').attributes('data-collapsed')).toBe('1')
    expect(aside.find('[data-testid="group-member"]').exists()).toBe(false)
    expect(localStorage.getItem('kite.conv.asideCollapsed')).toBe('1')
    await aside.find('[data-testid="group-aside-expand"]').trigger('click')
    expect(aside.find('[data-testid="group-member"]').exists()).toBe(true)
    // 收起时 rail 上有成员、本话题、群文件三个图标，点哪个都是展开。
    await aside.find('[data-testid="group-aside-collapse"]').trigger('click')
    expect(aside.findAll('[data-testid^="group-aside-rail-"]')).toHaveLength(3)
    await aside.find('[data-testid="group-aside-rail-files"]').trigger('click')
    expect(aside.find('[data-testid="group-aside"]').attributes('data-collapsed')).toBe('0')
    aside.unmount()
    avatars.unmount()

    // 头像细圈取值只有在想 / 入群中 = run、没开起来 = bad；外部成员不画；左栏群卡片没有任何状态边框，话题结束后第三行是纪要摘要。
    expect([{ state: 'thinking' }, { state: 'joining', joinState: 'starting' }, { state: 'join_failed', joinState: 'failed' }, { state: 'read' }, { kind: 'human', state: 'thinking' }].map((o) => memberRing(member({ memberId: 'x', ...o } as Partial<GroupMemberView> & { memberId: string })))).toEqual(['run', 'run', 'bad', '', ''])
    const minutes = { topicId: 't1', title: '要不要换队列', path: '纪要/要不要换队列.md', version: 2, summary: ['结论：换队列', '分歧：迁移时机'] }
    const card = mount(GroupCard, { props: { group: { ...view([member({ memberId: 'a' })], topic({ state: 'ended' })), latestMinutes: minutes }, selected: false }, global: { stubs: { RouterLink: true } } })
    expect(card.find('.kring').exists()).toBe(false)
    expect(card.find('.gc-last').text()).toBe('纪要 · 结论：换队列')
    card.unmount()

    // 纪要卡是消息流里居中的系统消息；「查看全文」用文件预览器（FilePreviewModal）打开，表头有下载 / 存成项目预案 / 转成会话草稿，Esc 关闭；往期纪要只有下载。
    const mm: GroupMessageView = { seq: 3, topicId: 't1', kind: 'minutes', authorKind: 'system', authorMemberId: 'a', text: '', truncated: false, toAll: false, at: NOW, minutes: { path: minutes.path, version: 2, summary: minutes.summary } }
    const ender = await pane({ ...view([member({ memberId: 'a', name: '小明' })], topic({ state: 'ended' })), latestMinutes: minutes }, [say(1, 'member', '我倾向换'), mm])
    expect(ender.findAll('[data-testid="group-minutes-card"] li').map((x) => x.text())).toEqual(minutes.summary)
    await ender.find('[data-testid="group-minutes-open"]').trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[data-testid="file-preview-modal"]')).toBeTruthy()
    expect(document.body.querySelector('.gm-mask')).toBeNull()
    const headBtns = () => [...document.body.querySelectorAll('[data-testid="file-preview-modal"] .fp-head .fp-btn')].map((x) => x.textContent?.trim())
    expect(headBtns()).toEqual(expect.arrayContaining(['下载', '存成项目预案', '转成会话草稿']))
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(document.body.querySelector('[data-testid="file-preview-modal"]')).toBeNull()
    await ender.find('[data-testid="group-minutes-download"]').trigger('click')
    expect(h.download).toHaveBeenCalledWith({ groupId: 'g1', path: minutes.path, version: 2 })
    ender.unmount()
    const past = await pane({ ...view([member({ memberId: 'a' })], topic({ state: 'ended' })), latestMinutes: { ...minutes, version: 3 } }, [mm])
    await past.find('[data-testid="group-minutes-open"]').trigger('click')
    await flushPromises()
    expect(headBtns()).toEqual(expect.arrayContaining(['下载']))
    expect(headBtns()).not.toContain('转成会话草稿')
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    past.unmount()

    // 外部成员：圆形字标头像 + 「外部成员」小标，没有投递状态，菜单里只有「移出群」，不能被 @。
    const human = await pane(view([member({ memberId: 'a' }), member({ memberId: 'h', kind: 'human', displayName: '客人小林', name: '', vendor: '', state: 'thinking' })], topic()))
    const hrow = human.findAll('[data-testid="group-member"]')[1]!
    expect(hrow.text()).toContain('客人小林')
    expect(hrow.text()).toContain('外部成员')
    expect(hrow.find('.init').text()).toBe('客')
    expect(hrow.find('[data-testid="group-member-pill"]').exists()).toBe(false)
    expect(hrow.find('.kring').exists()).toBe(false)
    await hrow.find('[data-testid="group-member-more"]').trigger('click')
    expect([...document.body.querySelectorAll('[data-testid="group-member-menu"] [role="menuitem"]')].map((x) => x.textContent?.trim())).toEqual(['移出群'])
    human.unmount()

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

    // 没开起来的成员菜单里只有「重新开」和「移出群」；点菜单项真的发出请求（带的是点开菜单的那一位），移出后成员行消失。
    // 放在本用例最后：移出会让群的 rev 前进，同一个 store 之后再按 rev 5 挂的夹具会被当成旧数据丢掉。
    const failed = await pane(view([member({ memberId: 'a', state: 'join_failed', joinState: 'failed' }), member({ memberId: 'b' })], topic()))
    const menuItems = () => [...document.body.querySelectorAll<HTMLElement>('[data-testid="group-member-menu"] [role="menuitem"]')]
    await failed.find('[data-testid="group-member-more"]').trigger('click')
    expect(menuItems().map((x) => x.textContent?.trim())).toEqual(['重新开', '移出群'])
    menuItems()[0]!.click()
    await flushPromises()
    expect(h.updateMembers).toHaveBeenLastCalledWith('g1', { retry: ['a'] })
    await failed.find('[data-testid="group-member-more"]').trigger('click')
    menuItems()[1]!.click()
    await flushPromises()
    expect(h.updateMembers).toHaveBeenLastCalledWith('g1', { remove: ['a'] })
    expect(h.updateMembers).toHaveBeenCalledTimes(2)
    expect(failed.findAll('[data-testid="group-member"]')).toHaveLength(1)
    failed.unmount()
  })

  it('thinking members show one waiting line over the flow', async () => {
    const thinking = (...ids: string[]) => ids.map((id) => member({ memberId: id, state: 'thinking' }))
    const w = await pane(view([...thinking('a', 'b'), member({ memberId: 'c', state: 'read' })], topic()), [say(1, 'member', '我倾向换')])
    const flowKids = () => w.find('[data-testid="group-flow-col"]').element.children.length
    const line = () => w.find('[data-testid="group-waiting"]')
    const kids = flowKids()
    expect(line().text()).toBe('a、b 在想…')
    expect(w.find('[data-testid="group-flow-col"] [data-testid="group-waiting"]').exists()).toBe(false)
    const store = useGroupsStore()
    store.applyEvent({ groupId: 'g1', rev: 6, kind: 'group', group: { ...view(thinking('a', 'b', 'c'), topic()), rev: 6 } })
    await flushPromises()
    expect(line().text()).toBe('a 等 3 位在想…')
    locale.value = 'en'
    await flushPromises()
    expect(line().text()).toBe('a and 2 others are thinking…')
    store.applyEvent({ groupId: 'g1', rev: 7, kind: 'group', group: { ...view(['a', 'b', 'c'].map((id) => member({ memberId: id, state: 'read' })), topic()), rev: 7 } })
    await flushPromises()
    expect(line().exists()).toBe(false)
    expect(flowKids()).toBe(kids)
    w.unmount()
  })
})

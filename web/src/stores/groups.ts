import { defineStore } from 'pinia'
import { computed, ref, shallowReactive } from 'vue'
import { groupErrorText, groupsApi, type GroupControl, type GroupCreateInput, type MemberAdd } from '../api/groups'
import { groupToastError } from '../components/groups/groupToast'
import type { QuickChip } from '../components/groups/quickGroup'
import type { GroupEvent, GroupFileView, GroupMemberView, GroupMessageView, GroupView } from '../wire/events'

// 群聊：服务端那份是唯一的真相，这里只缓存最近收到的群视图、消息和群文件，不在本地推演状态。
//   · group.event 帧：按群行 rev 丢弃旧的成员 / 话题 / 整群更新；消息与文件只增不改，按序号 / 路径去重后并入。
//   · 打开一个群时读一次整群、最近的发言和群文件，之后靠帧保持最新；断线重连后整体再读一次。
//   · 动作（发言、控场、拉人…）都由服务端处理，成功后以服务端回的视图为准；失败只弹一句话，不改本地状态。

const PAGE = 50

function bySeq(a: GroupMessageView, b: GroupMessageView) {
  return a.seq - b.seq
}
function mergeMessages(cur: GroupMessageView[] | undefined, add: GroupMessageView[]): GroupMessageView[] {
  const seen = new Map((cur ?? []).map((m) => [m.seq, m]))
  for (const m of add) seen.set(m.seq, m)
  return [...seen.values()].sort(bySeq)
}
function upsertFile(cur: GroupFileView[] | undefined, f: GroupFileView): GroupFileView[] {
  const list = cur ?? []
  const prev = list.find((x) => x.path === f.path)
  if (prev && prev.version >= f.version) return list
  return [...list.filter((x) => x.path !== f.path), f].sort((a, b) => a.path.localeCompare(b.path))
}

export const useGroupsStore = defineStore('groups', () => {
  const byId = shallowReactive<Record<string, GroupView>>({})
  const messages = shallowReactive<Record<string, GroupMessageView[]>>({})
  /** 还有更早的发言时，下一页的 beforeSeq；没有就是 undefined。 */
  const olderBefore = shallowReactive<Record<string, number | undefined>>({})
  const files = shallowReactive<Record<string, GroupFileView[]>>({})
  const loaded = ref(false)
  /** 正在看的群：它的新发言不算未读。 */
  const openId = ref('')
  /** 建群弹框：「新建」菜单里的「群聊」打开它，全站只有一个。 */
  const createOpen = ref(false)
  /** 两步开群（占主区）：「新建」里选「群聊」或对话页头「拉进群聊」打开；seed 是「拉进群聊」带进来的那个对话。 */
  const quickOpen = ref(false)
  const quickSeed = ref<QuickChip | null>(null)
  function openQuick(seed: QuickChip | null = null) {
    quickSeed.value = seed
    quickOpen.value = true
  }

  /** 左栏顺序：按最近一次动静从新到旧。 */
  const list = computed(() => Object.values(byId).sort((a, b) => Date.parse(b.latestAt) - Date.parse(a.latestAt) || a.groupId.localeCompare(b.groupId)))
  const get = (id: string): GroupView | undefined => byId[id]
  /** 左栏卡片第三行：这个群最近一条发言（读过才知道；没读过就留空，卡片改写话题名）。 */
  function lastSpeech(id: string): GroupMessageView | undefined {
    const ms = messages[id]
    if (!ms) return undefined
    for (let i = ms.length - 1; i >= 0; i--) if (ms[i]!.kind === 'say' || ms[i]!.kind === 'minutes') return ms[i]
    return undefined
  }

  function applyGroup(v: GroupView) {
    const cur = byId[v.groupId]
    if (cur && v.rev < cur.rev) return
    byId[v.groupId] = openId.value === v.groupId ? { ...v, unread: 0 } : v
  }
  function drop(id: string) {
    delete byId[id]
    delete messages[id]
    delete olderBefore[id]
    delete files[id]
    if (openId.value === id) openId.value = ''
  }

  function applyMember(cur: GroupView, m: GroupMemberView): GroupMemberView[] {
    return cur.members.some((x) => x.memberId === m.memberId) ? cur.members.map((x) => (x.memberId === m.memberId ? m : x)) : [...cur.members, m]
  }

  async function refreshOne(id: string) {
    try {
      const v = await groupsApi.get(id)
      if (v) applyGroup(v)
    } catch {
      // 读不到就等下一帧或下一次打开
    }
  }

  /** 收到一帧 group.event。 */
  function applyEvent(ev: GroupEvent) {
    if (ev.kind === 'removed') return drop(ev.groupId)
    if (ev.kind === 'group' && ev.group) return applyGroup(ev.group)
    // 消息与文件只增不改：不看 rev，按序号 / 路径去重后并入（群还没读到时，先把消息留着，群读回来就能直接用）。
    if (ev.kind === 'message' && ev.message) messages[ev.groupId] = mergeMessages(messages[ev.groupId], [ev.message])
    if (ev.kind === 'file' && ev.file) files[ev.groupId] = upsertFile(files[ev.groupId], ev.file)
    const cur = byId[ev.groupId]
    if (!cur) {
      void refreshOne(ev.groupId)
      return
    }
    if ((ev.kind === 'member' || ev.kind === 'topic') && ev.rev < cur.rev) return
    const next: GroupView = { ...cur, rev: Math.max(cur.rev, ev.rev) }
    if (ev.kind === 'member' && ev.member) next.members = applyMember(cur, ev.member)
    if (ev.kind === 'topic' && ev.topic) next.topic = ev.topic
    if (ev.kind === 'message' && ev.message) {
      const m = ev.message
      if (Date.parse(m.at) > Date.parse(cur.latestAt)) next.latestAt = m.at
      if (m.seq >= cur.nextSeq) next.nextSeq = m.seq + 1
      if (openId.value !== ev.groupId && m.authorKind !== 'owner' && (m.kind === 'say' || m.kind === 'minutes')) next.unread = (cur.unread ?? 0) + 1
    }
    byId[ev.groupId] = next
  }

  async function load() {
    try {
      const all = await groupsApi.list()
      const keep = new Set(all.map((g) => g.groupId))
      for (const id of Object.keys(byId)) if (!keep.has(id)) drop(id)
      for (const g of all) applyGroup(g)
    } catch {
      // 读不到就保持现状：入口先藏起来，不弹错误
    }
    loaded.value = true
  }

  async function loadMessages(id: string, beforeSeq?: number) {
    try {
      const page = await groupsApi.messages(id, { beforeSeq, limit: PAGE })
      messages[id] = mergeMessages(messages[id], page.messages)
      if (beforeSeq !== undefined || olderBefore[id] === undefined) {
        const oldest = page.messages.length ? Math.min(...page.messages.map((m) => m.seq)) : 0
        olderBefore[id] = page.nextBefore ?? (oldest > 1 && page.messages.length >= PAGE ? oldest : undefined)
      }
    } catch (e) {
      groupToastError(groupErrorText(e))
    }
  }
  const loadOlder = async (id: string) => {
    const before = olderBefore[id]
    if (before !== undefined) await loadMessages(id, before)
  }
  async function loadFiles(id: string) {
    try {
      files[id] = await groupsApi.files(id)
    } catch {
      // 文件列表读不到：保留已有的
    }
  }

  /** 打开一个群：读整群、最近的发言和群文件，之后靠帧保持最新；未读清零。 */
  async function open(id: string) {
    openId.value = id
    const cur = byId[id]
    if (cur?.unread) byId[id] = { ...cur, unread: 0 }
    await Promise.all([refreshOne(id), loadMessages(id), loadFiles(id)])
  }
  function close(id: string) {
    if (openId.value === id) openId.value = ''
  }

  /** 断线重连之后：整份列表和正在看的这个群重新读一次。 */
  function resync() {
    if (!loaded.value) return
    void load()
    if (openId.value) {
      void loadMessages(openId.value)
      void loadFiles(openId.value)
    }
  }

  /** 一个动作的外壳：成功用服务端回的视图（没有就重读），失败只弹一句话、什么都不改。 */
  async function act<T extends GroupView | null | void>(id: string, call: () => Promise<T>): Promise<boolean> {
    try {
      const out = await call()
      if (out && typeof out === 'object' && 'groupId' in out) applyGroup(out)
      else if (id) await refreshOne(id)
      return true
    } catch (e) {
      groupToastError(groupErrorText(e))
      return false
    }
  }

  async function create(input: GroupCreateInput): Promise<string> {
    try {
      const v = await groupsApi.create(input)
      if (!v) {
        await load()
        return ''
      }
      applyGroup(v)
      return v.groupId
    } catch (e) {
      groupToastError(groupErrorText(e))
      return ''
    }
  }
  const updateMembers = (id: string, body: { add?: MemberAdd; remove?: string[]; retry?: string[] }) => act(id, () => groupsApi.updateMembers(id, body))
  const control = (id: string, body: GroupControl) => act(id, () => groupsApi.control(id, body))
  const startTopic = (id: string, body: { title: string; maxRounds?: number; budgetUsd?: number }) => act(id, () => groupsApi.startTopic(id, body))
  const endTopic = (id: string, writer: { writerMemberId: string } | { writer: 'owner' }) => act(id, () => groupsApi.endTopic(id, writer))
  async function say(id: string, text: string, mentions: string[]): Promise<boolean> {
    try {
      const m = await groupsApi.say(id, text, mentions)
      if (m) messages[id] = mergeMessages(messages[id], [m])
      return true
    } catch (e) {
      groupToastError(groupErrorText(e))
      return false
    }
  }

  return { byId, messages, olderBefore, files, loaded, openId, createOpen, quickOpen, quickSeed, openQuick, list, get, lastSpeech, applyEvent, load, open, close, loadOlder, resync, create, updateMembers, control, startTopic, endTopic, say, refreshOne }
})

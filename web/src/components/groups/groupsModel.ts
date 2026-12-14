// 群聊页与左栏卡片共用的判断与取文案：成员状态胶囊、成员副行、系统消息、成员显示名。
// 这里只把服务端给的字段翻成用户看得懂的话，不推演任何状态；认不得的码一律不显示，界面上不出现码本身。
import { locale, t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { agentDisplayOf } from '../../util/agentDisplay'
import type { GroupMemberView, GroupMessageView, GroupTopicView, GroupView } from '../../wire/events'

export const g = (key: string, p?: TParams) => t(key as MessageKey, p)

export interface Pill {
  text: string
  cls: string
}

export const agentName = (m: Pick<GroupMemberView, 'agent' | 'vendor'>) => agentDisplayOf(m.agent) ?? agentDisplayOf(m.vendor) ?? m.agent
export const isJoining = (m: GroupMemberView) => m.joinState === 'starting' || m.state === 'joining'
export const isJoinFailed = (m: GroupMemberView) => m.joinState === 'failed' || m.state === 'join_failed'
export const isChoosingNickname = (m: GroupMemberView) => m.kind === 'agent' && !isJoining(m) && !isJoinFailed(m) && !m.name

/** 外部成员（只有加了真人的版本才会出现）：没有对话，不显示投递状态。 */
export const isHuman = (m: Pick<GroupMemberView, 'kind'>) => m.kind === 'human'
/** 自动化成员：没有会话、不收群里的提问，名字旁显示「自动化」标记；成员菜单里点它 →「打开自动化」。 */
export const isBot = (m: Pick<GroupMemberView, 'kind'>) => m.kind === 'bot'
/** 外部成员与自动化成员：都没有对话，不显示投递状态。 */
const hasNoSession = (m: Pick<GroupMemberView, 'kind'>) => isHuman(m) || isBot(m)
/** 外部成员头像的字标：名字首字（按字符取，不拆开表情等多码元字符）。 */
export const initialOf = (name: string) => Array.from(name.trim())[0]?.toUpperCase() ?? ''
/** 群里显示的名字：外部成员用它自己起的名字，智能体成员用成员名。 */
export const memberName = (m: Pick<GroupMemberView, 'kind' | 'name' | 'displayName'>) => (isHuman(m) && m.displayName) || m.name

/** 成员头像的细圈（styles/statusRing.css）：在想、入群中 = 工作中；没开起来 = 出错；其余不画。卡片上不画状态边框。 */
export type Ring = '' | 'run' | 'bad'
export function memberRing(m: GroupMemberView): Ring {
  if (hasNoSession(m)) return ''
  if (isJoinFailed(m)) return 'bad'
  return m.state === 'thinking' || isJoining(m) ? 'run' : ''
}

/** 正在写纪要与话题已结束都不能发言：成员不再收这个话题的消息。 */
export const topicClosed = (topic: GroupTopicView | undefined) => !topic || topic.state === 'ending' || topic.state === 'ended'

/**
 * 成员状态胶囊，判断顺序按这个顺序：入群中 → 没开起来 → 取昵称 → 在写纪要 → （话题收尾后不显示）→ 已暂停 → 在想 / 排队中 / 没送到 / 跳过 / 已读。
 * 入群中、没开起来任何时候都显示；话题收尾（写纪要、已结束）时只有执笔的那位显示「在写纪要」。
 */
export function memberPill(m: GroupMemberView, topic: GroupTopicView | undefined): Pill | null {
  if (hasNoSession(m)) return null
  if (isJoining(m)) return { text: g('groups.member.joining'), cls: 'thinking' }
  if (isJoinFailed(m)) return { text: g('groups.member.joinFailed'), cls: 'failed' }
  if (isChoosingNickname(m)) return { text: g('groups.member.choosingNickname'), cls: 'thinking' }
  if (m.ended) return null
  if (topic?.state === 'ending') return m.memberId === topic.writerMemberId || m.state === 'writing_minutes' ? { text: g('groups.member.writingMinutes'), cls: 'thinking' } : null
  if (!topic || topic.state === 'ended') return null
  if (topic.state === 'paused' && m.state !== 'thinking') return { text: g('groups.member.paused'), cls: 'paused' }
  switch (m.state) {
    case 'paused': return { text: g('groups.member.paused'), cls: 'paused' }
    case 'thinking': return { text: g('groups.member.thinking'), cls: 'thinking' }
    case 'queued': return { text: g('groups.member.queued'), cls: 'queued' }
    case 'failed': return { text: g('groups.member.failed'), cls: 'failed' }
    case 'skipped': return { text: g('groups.member.skipped'), cls: 'skipped' }
    case 'read': return { text: g('groups.member.read'), cls: 'read' }
    default: return null
  }
}

/** 消息区底部等待浮层的一句话：1 位「X 在想…」、2 位「A、B 在想…」、≥3 位「A 等 N 位在想…」（中文 N = 总人数，英文 N = 其余人数）。 */
export function waitingText(names: string[]): string {
  if (names.length === 0) return ''
  if (names.length === 1) return g('groups.msg.waitingOne', { name: names[0] })
  if (names.length === 2) return g('groups.msg.waitingTwo', { a: names[0], b: names[1] })
  return g('groups.msg.waitingMany', { a: names[0], n: locale.value === 'en' ? names.length - 1 : names.length })
}

const REASONS: Record<string, string> = {
  waiting_turn: 'groups.member.reasonTurn',
  waiting_previous: 'groups.member.reasonPrevious',
  held: 'groups.member.reasonHeld',
}
/** 排队中 / 在想 / 没送到：已等多久，加一句原因（认得的才写）。牌局那次的问题靠这一行看得见。 */
export function waitNote(m: GroupMemberView, now = Date.now()): string {
  if (hasNoSession(m) || !m.waitingSince || (m.state !== 'queued' && m.state !== 'thinking' && m.state !== 'failed')) return ''
  const mins = Math.max(0, Math.floor((now - Date.parse(m.waitingSince)) / 60000))
  const key = m.deliveryReason ? REASONS[m.deliveryReason] : undefined
  return [mins >= 1 ? g('groups.member.waited', { n: mins }) : '', key ? g(key) : ''].filter(Boolean).join(' · ')
}

/** 没开起来的原因句：按失败码取说人话的一句；认不得的码（含 not_found）用通用句，界面上不出现码本身。 */
function joinFailText(m: GroupMemberView, machine: string): string {
  switch (m.joinFailCode) {
    case 'machine.offline': return g('groups.member.joinFailedOffline', { machine })
    case 'agent_unavailable':
    case 'agent_not_ready': return g('groups.member.joinFailedAgent', { machine, agent: agentName(m) })
    case 'start_timeout':
    case 'session_unavailable': return g('groups.member.joinFailedTimeout', { machine })
    default: return g('groups.member.joinFailedSub', { machine })
  }
}

/** 成员第二行：电脑 · 智能体；入群中、没开起来、离线时换成对应说明。 */
export function memberSub(m: GroupMemberView, machine: string, closed: boolean): { text: string; warn: boolean } {
  if (hasNoSession(m)) return { text: '', warn: false }
  if (isJoining(m)) return { text: g('groups.member.joiningSub', { machine }), warn: false }
  if (isJoinFailed(m)) return { text: joinFailText(m, machine), warn: true }
  if (m.offline && !closed) return { text: `${machine} · ${g('groups.member.offline')}`, warn: true }
  return { text: `${machine} · ${agentName(m)}`, warn: false }
}

export const money = (v: number) => `$${v.toFixed(2)}`

/** 系统消息：正文是事件码，参数在 meta 里；认不得的码返回空串（不显示这一行）。 */
export function systemText(m: GroupMessageView, grp: GroupView, nameOf: (memberId: string) => string): string {
  const meta = m.meta ?? {}
  const you = g('groups.msg.you')
  const topic = grp.topic
  const memberId = meta.memberId ?? meta.member ?? m.authorMemberId
  const member = nameOf(memberId ?? '') || meta.name || ''
  if (memberId && !member && ['joined', 'nominate', 'left', 'minutes_writer', 'invite_allowed'].includes(m.text)) return ''
  const role = meta.role ?? ''
  switch (m.text) {
    case 'topic_start': return g('groups.sys.topicStart', { who: you, topic: meta.title ?? topic?.title ?? '' })
    case 'rounds': return g('groups.sys.rounds', { n: Number(meta.max ?? topic?.maxRounds ?? 0) })
    case 'nominate': return g('groups.sys.nominate', { who: you, name: member })
    case 'paused_owner': return g('groups.sys.paused')
    case 'paused_rounds': return g('groups.sys.pausedRounds')
    case 'paused_budget': return g('groups.sys.pausedBudget', { limit: money(Number(meta.limit ?? topic?.budgetUsd ?? 0)) })
    case 'resumed': return g('groups.sys.resumed')
    case 'joined': return role ? g('groups.sys.joined', { name: member, role }) : g('groups.sys.joinedPlain', { name: member })
    case 'left': return g('groups.sys.left', { name: member })
    case 'minutes_writer': return g('groups.sys.minutesWriter', { name: member })
    case 'minutes_failed': return g('groups.sys.minutesFailed')
    case 'invite_requested': return g('groups.sys.inviteRequested', { who: nameOf(m.authorMemberId ?? '') || meta.who || '', name: meta.name ?? member, role: role || g('groups.sys.noRole') })
    case 'invite_allowed': return g('groups.sys.inviteAllowed', { who: nameOf(m.authorMemberId ?? '') || meta.who || '', name: meta.name ?? member })
    default: return ''
  }
}

/** 话题状态胶囊（群页头部）。 */
export function topicPill(topic: GroupTopicView | undefined): Pill {
  if (!topic) return { text: g('groups.head.noTopic'), cls: 'idle' }
  if (topic.state === 'paused') return { text: g(topic.pauseReason === 'budget' ? 'groups.state.pausedBudget' : topic.pauseReason === 'rounds' ? 'groups.state.pausedRounds' : 'groups.state.paused'), cls: 'paused' }
  if (topic.state === 'ending') return { text: g('groups.state.ending'), cls: 'ending' }
  if (topic.state === 'ended') return { text: g('groups.state.ended'), cls: 'ended' }
  return { text: g('groups.state.discussing'), cls: 'live' }
}

/** 用量一行：全部上报 → 已用 / 上限；部分上报 → 已用并注明；全按轮数 → 只写轮数。 */
export function usageText(topic: GroupTopicView): string {
  if (topic.usageMode === 'rounds_only') return g('groups.topic.usageRoundsOnly', { n: topic.round, max: topic.maxRounds })
  if (topic.usageMode === 'partial') return `${g('groups.aside.usageValue', { used: money(topic.usedUsd), limit: money(topic.budgetUsd) })} · ${g('groups.topic.usagePartial')}`
  return g('groups.aside.usageValue', { used: money(topic.usedUsd), limit: money(topic.budgetUsd) })
}

// 群文件里纪要的存放目录：服务端约定的路径，不是界面文案。
const MINUTES_DIR = '纪要/' // i18n-allow: 群文件目录名是服务端约定的路径
export const isMinutesPath = (path: string): boolean => path.startsWith(MINUTES_DIR)
export const minutesTitleOf = (path: string): string => path.slice(MINUTES_DIR.length).replace(/\.md$/, '')

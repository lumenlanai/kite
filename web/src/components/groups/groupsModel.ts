// 群聊页与左栏卡片共用的判断与取文案：成员状态胶囊、成员副行、系统消息、成员显示名。
// 这里只把服务端给的字段翻成用户看得懂的话，不推演任何状态；认不得的码一律不显示，界面上不出现码本身。
import { t, type TParams } from '../../i18n'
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

/** 状态边框（styles/statusRing.css）：工作中细光绕边、等你处理金边、出错朱红边，空串不画。 */
export type Ring = '' | 'run' | 'attn' | 'bad'
/** 左栏会话 / 行动卡片：沿用原来那一个点的取值，只换一种画法。 */
export function ringOfDot(dot: string): Ring {
  if (dot === 'running') return 'run'
  if (dot === 'waiting') return 'attn'
  if (dot === 'failed') return 'bad'
  return ''
}
/** 成员头像：在想、入群中 = 工作中；没开起来 = 出错；其余不画。 */
export function memberRing(m: GroupMemberView): Ring {
  if (isJoinFailed(m)) return 'bad'
  return m.state === 'thinking' || isJoining(m) ? 'run' : ''
}
/** 群卡片：用量或轮数到上限 = 等你处理；话题未结束且有成员没开起来 = 出错；有人在想或正在入群 = 工作中。 */
export function groupRing(grp: GroupView): Ring {
  const tp = grp.topic
  if (tp?.state === 'paused' && (tp.pauseReason === 'budget' || tp.pauseReason === 'rounds')) return 'attn'
  if (tp && tp.state !== 'ended' && grp.members.some(isJoinFailed)) return 'bad'
  if (tp && tp.state !== 'ended' && grp.members.some((m) => m.state === 'thinking' || isJoining(m))) return 'run'
  return ''
}

/** 正在写纪要与话题已结束都不能发言：成员不再收这个话题的消息。 */
export const topicClosed = (topic: GroupTopicView | undefined) => !topic || topic.state === 'ending' || topic.state === 'ended'

/**
 * 成员状态胶囊，判断顺序按这个顺序：入群中 → 没开起来 → 在写纪要 → （话题收尾后不显示）→ 已暂停 → 在想 / 排队中 / 没送到 / 跳过 / 已读。
 * 入群中、没开起来任何时候都显示；话题收尾（写纪要、已结束）时只有执笔的那位显示「在写纪要」。
 */
export function memberPill(m: GroupMemberView, topic: GroupTopicView | undefined): Pill | null {
  if (isJoining(m)) return { text: g('groups.member.joining'), cls: 'thinking' }
  if (isJoinFailed(m)) return { text: g('groups.member.joinFailed'), cls: 'failed' }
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

const REASONS: Record<string, string> = {
  waiting_turn: 'groups.member.reasonTurn',
  waiting_previous: 'groups.member.reasonPrevious',
  held: 'groups.member.reasonHeld',
}
/** 排队中 / 在想 / 没送到：已等多久，加一句原因（认得的才写）。牌局那次的问题靠这一行看得见。 */
export function waitNote(m: GroupMemberView, now = Date.now()): string {
  if (!m.waitingSince || (m.state !== 'queued' && m.state !== 'thinking' && m.state !== 'failed')) return ''
  const mins = Math.max(0, Math.floor((now - Date.parse(m.waitingSince)) / 60000))
  const key = m.deliveryReason ? REASONS[m.deliveryReason] : undefined
  return [mins >= 1 ? g('groups.member.waited', { n: mins }) : '', key ? g(key) : ''].filter(Boolean).join(' · ')
}

/** 成员第二行：电脑 · 智能体；入群中、没开起来、离线时换成对应说明。 */
export function memberSub(m: GroupMemberView, machine: string, closed: boolean): { text: string; warn: boolean } {
  if (isJoining(m)) return { text: g('groups.member.joiningSub', { machine }), warn: false }
  if (isJoinFailed(m)) return { text: g('groups.member.joinFailedSub', { machine }), warn: true }
  if (m.offline && !closed) return { text: `${machine} · ${g('groups.member.offline')}`, warn: true }
  return { text: `${machine} · ${agentName(m)}`, warn: false }
}

export const money = (v: number) => `$${v.toFixed(2)}`

/** 系统消息：正文是事件码，参数在 meta 里；认不得的码返回空串（不显示这一行）。 */
export function systemText(m: GroupMessageView, grp: GroupView, nameOf: (memberId: string) => string): string {
  const meta = m.meta ?? {}
  const you = g('groups.msg.you')
  const topic = grp.topic
  const member = nameOf(meta.memberId ?? meta.member ?? m.authorMemberId ?? '') || meta.name || ''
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
export const minutesPathOf = (title: string): string => `${MINUTES_DIR}${title}.md`
export const isMinutesPath = (path: string): boolean => path.startsWith(MINUTES_DIR)
export const minutesTitleOf = (path: string): string => path.slice(MINUTES_DIR.length).replace(/\.md$/, '')

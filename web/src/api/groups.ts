// 群聊与项目预案的 REST 客户端（视图类型见 wire/events.ts，路由见 contracts/relay-routes-solo.json）。
//   GET  /v1/groups[?sessionId=]  · POST /v1/groups  · GET /v1/groups/:id
//   POST /v1/groups/:id/{members,messages,control,topics,topic/end,topics/:tid/draft,topics/:tid/plan}
//   GET  /v1/groups/:id/messages · GET /v1/groups/:id/files[/*path]
//   GET  /v1/plans[/:id[/download]] · POST /v1/plans
// relay 只回码不回文案：这里只往外抛 GroupApiError(code)，给人看的话由 groupErrorText 按码查，认不得的码走兜底。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { config } from './config'
import type { GroupFileView, GroupMessageView, GroupView, PlanDocView, PlanSummaryView } from '../wire/events'

export class GroupApiError extends Error {
  constructor(public code: string, public status = 0) {
    super(code)
    this.name = 'GroupApiError'
  }
}

const BY_CODE: Record<string, MessageKey> = {
  group_not_found: 'groups.err.notFound',
  not_group_owner: 'groups.err.forbidden',
  not_group_member: 'groups.err.forbidden',
  group_members_too_few: 'groups.err.tooFew',
  group_members_too_many: 'groups.err.tooMany',
  group_session_unavailable: 'groups.err.sessionUnavailable',
  topic_not_open: 'groups.err.topicNotOpen',
  topic_already_open: 'groups.err.topicAlreadyOpen',
  topic_limit_reached: 'groups.err.limitReached',
  minutes_missing: 'groups.err.minutesMissing',
  group_invite_not_allowed: 'groups.err.inviteNotAllowed',
  plan_not_found: 'groups.err.planNotFound',
  conflict: 'groups.err.conflict',
  doc_too_large: 'groups.err.tooLarge',
  group_files_full: 'groups.err.filesFull',
  object_store_unavailable: 'groups.err.storage',
  network: 'groups.err.network',
}

/** 错误码 → 用户语言的一句话；认不得的码、非本模块的错误一律走兜底，界面上不出现码本身。 */
export function groupErrorText(e: unknown): string {
  if (!(e instanceof GroupApiError)) return t('groups.err.generic')
  return t(BY_CODE[e.code] ?? 'groups.err.generic')
}

async function call<T>(method: 'GET' | 'POST' | 'PUT', path: string, body?: unknown): Promise<T> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
    })
  } catch {
    throw new GroupApiError('network')
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { code?: unknown; error?: unknown }
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new GroupApiError(code || `http_${resp.status}`, resp.status)
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json().catch(() => ({}))) as T
}

const sid = encodeURIComponent
const qs = (o: Record<string, string | number | undefined>) => {
  const p = new URLSearchParams()
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== '') p.set(k, String(v))
  const s = p.toString()
  return s ? `?${s}` : ''
}
const uuid = () => globalThis.crypto?.randomUUID?.() ?? `g_${Date.now()}_${Math.round(Math.random() * 1e9)}`

/** 拉一位新成员 = 新开一个对话：与「新建对话」同名同义的字段。 */
export interface MemberStart {
  machineId: string
  agent: string
  model?: string
  effort?: string
  tier?: string
  workspace?: string
  role?: string
}
export interface MemberAdd {
  new: MemberStart[]
  pick: string[]
}
export interface GroupCreateInput {
  name: string
  topic: string
  purpose: string
  members: MemberAdd
  maxChars?: number
  maxRounds?: number
  budgetUsd?: number
}
export type GroupControl =
  | { op: 'pause' }
  | { op: 'resume'; maxRounds?: number; budgetUsd?: number }
  | { op: 'nominate'; memberId: string }
  | { op: 'set_rules'; maxChars?: number; maxRounds?: number; budgetUsd?: number }
  | { op: 'set_moderator'; memberId: string }
  | { op: 'set_can_invite'; memberId: string; allow: boolean }
export interface MessagePage {
  messages: GroupMessageView[]
  /** 还有更早的消息时给出：下一页的 beforeSeq。 */
  nextBefore?: number
}
export interface PlanSaved {
  planId?: string
  version?: number
}

// 接口回包的外壳不在契约里写死：列表既可能直接是数组，也可能包在一层里，这里两种都认。
function listOf<T>(data: unknown, key: string): T[] {
  if (Array.isArray(data)) return data as T[]
  const inner = (data as Record<string, unknown> | null)?.[key]
  return Array.isArray(inner) ? (inner as T[]) : []
}
function viewOf(data: unknown): GroupView | null {
  const d = data as { groupId?: unknown; group?: unknown } | null
  if (d && typeof d.groupId === 'string') return d as GroupView
  const g = d?.group as { groupId?: unknown } | undefined
  return g && typeof g.groupId === 'string' ? (g as GroupView) : null
}

export const groupsApi = {
  async list(): Promise<GroupView[]> {
    return listOf<GroupView>(await call('GET', '/groups'), 'groups')
  },
  /** 对话页头部小标：这条对话在哪些群里。 */
  async ofSession(sessionId: string): Promise<GroupView[]> {
    return listOf<GroupView>(await call('GET', `/groups${qs({ sessionId })}`), 'groups')
  },
  async get(id: string): Promise<GroupView | null> {
    return viewOf(await call('GET', `/groups/${sid(id)}`))
  },
  async create(input: GroupCreateInput): Promise<GroupView | null> {
    return viewOf(await call('POST', '/groups', { ...input, idempotencyKey: uuid() }))
  },
  async updateMembers(id: string, body: { add?: MemberAdd; remove?: string[]; retry?: string[] }): Promise<GroupView | null> {
    return viewOf(await call('POST', `/groups/${sid(id)}/members`, body))
  },
  async say(id: string, text: string, mentions: string[]): Promise<GroupMessageView | null> {
    const data = await call<{ message?: GroupMessageView } & Partial<GroupMessageView>>('POST', `/groups/${sid(id)}/messages`, { text, mentions, idempotencyKey: uuid() })
    const m = data?.message ?? data
    return m && typeof m.seq === 'number' ? (m as GroupMessageView) : null
  },
  async messages(id: string, q: { beforeSeq?: number; limit?: number; q?: string; memberId?: string } = {}): Promise<MessagePage> {
    const data = await call<{ nextBefore?: number }>('GET', `/groups/${sid(id)}/messages${qs({ limit: 50, ...q })}`)
    return { messages: listOf<GroupMessageView>(data, 'messages'), nextBefore: typeof data?.nextBefore === 'number' ? data.nextBefore : undefined }
  },
  async control(id: string, body: GroupControl): Promise<GroupView | null> {
    return viewOf(await call('POST', `/groups/${sid(id)}/control`, body))
  },
  async startTopic(id: string, body: { title: string; maxRounds?: number; budgetUsd?: number }): Promise<void> {
    await call('POST', `/groups/${sid(id)}/topics`, body)
  },
  async endTopic(id: string, writer: { writerMemberId: string } | { writer: 'owner' }): Promise<void> {
    await call('POST', `/groups/${sid(id)}/topic/end`, writer)
  },
  async toDraft(id: string, topicId: string, codename: string): Promise<{ actionId?: string; codename?: string }> {
    return (await call('POST', `/groups/${sid(id)}/topics/${sid(topicId)}/draft`, { codename })) ?? {}
  },
  async toPlan(id: string, topicId: string, body: { project: string; title: string }): Promise<PlanSaved> {
    return (await call('POST', `/groups/${sid(id)}/topics/${sid(topicId)}/plan`, body)) ?? {}
  },
  async files(id: string): Promise<GroupFileView[]> {
    return listOf<GroupFileView>(await call('GET', `/groups/${sid(id)}/files`), 'files')
  },
  /** 读一份群文件的正文（纪要等）。回包可能是文本，也可能是带 text 的对象。 */
  async readFile(id: string, path: string): Promise<string> {
    const data = await call<unknown>('GET', `/groups/${sid(id)}/files/${path.split('/').map(sid).join('/')}`)
    if (typeof data === 'string') return data
    const o = (data ?? {}) as { text?: unknown; content?: unknown; markdown?: unknown }
    for (const v of [o.text, o.content, o.markdown]) if (typeof v === 'string') return v
    return ''
  },
}

export const plansApi = {
  async list(): Promise<PlanSummaryView[]> {
    return listOf<PlanSummaryView>(await call('GET', '/plans'), 'plans')
  },
  async get(id: string): Promise<PlanDocView> {
    return call('GET', `/plans/${sid(id)}`)
  },
  /** 下载成 .md 文件：取回原文再交给浏览器保存。 */
  async download(id: string, fileName: string): Promise<void> {
    const token = await accessToken()
    let resp: Response
    try {
      resp = await fetch(`${config.apiBase}/plans/${sid(id)}/download`, { headers: { Authorization: `Bearer ${token}` } })
    } catch {
      throw new GroupApiError('network')
    }
    if (!resp.ok) throw new GroupApiError(`http_${resp.status}`, resp.status)
    const url = URL.createObjectURL(await resp.blob())
    const a = document.createElement('a')
    a.href = url
    a.download = fileName
    a.click()
    URL.revokeObjectURL(url)
  },
}

// 自动化的 REST 客户端（视图类型见 wire/events.ts 的 Bot*，路由与 MCP 方法一一对应）：
// 路径相对 config.apiBase（apiBase 本身就是 relay 的 v1 基址，生产 /api 经 nginx 落到 /v1），所以这里不写 /v1：
//   GET  /bots · POST /bots · GET /bots/:id · POST /bots/:id（带 rev）
//   POST /bots/:id/{pause,resume,try,delete}   删除两段：不带 confirmationToken 取预览，带票才删
//   GET  /bots/:id/runs?before=&limit= · GET /bots/:id/runs/:rid[/result] · POST /bots/:id/runs/:rid/follow-up
//   GET  /bots/options · GET / POST /account/timezone
// 回包形状以 contracts/bot-wire-v1.json 与 relay 的 bot_http.go 为准：列表 {items}、暂停/继续 {changed,bot}、试跑 {run,limits}、
// 运行记录 {items,nextBefore}、结果 {text}、接着问 {sessionId}、删除确认 {changed,botId}；选项在这里整理成界面用的形状（BotOptions）。
// relay 只回码不回文案：这里只往外抛 BotApiError(code)，给人看的话由 botErrorText 按码查，认不得的码走兜底。
// ?mock=1（开发环境）时不走网络，用 api/botsMockApi.ts 里同形的示例数据。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import { agentDisplayOf } from '../util/agentDisplay'
import type { MessageKey } from '../i18n/messages'
import type { AgentAutomationCap, AgentAutomationWriteCap, BotDelivery, BotEventName, BotFiles, BotLimits, BotRunView, BotTrigger, BotView } from '../wire/events'
import { newKey } from '../util/idempotencyKey'
import { config } from './config'

export class BotApiError extends Error {
  constructor(public code: string, public status = 0, public field = '') {
    super(code)
    this.name = 'BotApiError'
  }
}

const BY_CODE: Record<string, MessageKey> = {
  bot_busy: 'automations.toast.tryBusy',
  bot_machine_offline: 'automations.toast.tryOffline',
  bot_over_limit: 'automations.toast.resumeOverLimit',
  bot_run_not_finished: 'automations.err.runNotFinished',
  bot_rev_conflict: 'automations.err.stale',
  bot_too_many: 'automations.err.tooMany',
  bot_tool_not_allowed: 'automations.err.toolNotAllowed',
}

/** 错误码 → 用户语言的一句话；认不得的码、非本模块的错误走兜底，界面上不出现码本身。 */
export function botErrorText(e: unknown, p: { name?: string; machine?: string } = {}): string {
  const key = e instanceof BotApiError ? BY_CODE[e.code] : undefined
  return t(key ?? 'automations.err.generic', { name: p.name ?? '', machine: p.machine ?? '' })
}

/** 新建 / 修改时提交的字段（BotView 里用户能改的那部分）。 */
export interface BotInput {
  name: string
  brief: string
  triggers: BotTrigger[]
  machineId: string
  agent: string
  model?: string
  effort?: string
  workdir: string
  offline: 'skip' | 'catch_up'
  services: string[]
  files: BotFiles
  deliver: BotDelivery
  limits: BotLimits
}

export interface BotOptionAgent {
  agent: string
  label: string
  /** 可选的模型；cap.model 为假、或这家不开放选模型时为空，只能用这家的默认模型。 */
  models: string[]
  /** 只看不改时的能力；没有 = 这家做不到只看不改。 */
  cap?: AgentAutomationCap
  /** 可以改时的能力；没有 = 那台电脑的云鸢还不报这一项。 */
  write?: AgentAutomationWriteCap
}
export interface BotOptionMachine {
  machineId: string
  name: string
  online: boolean
  agents: BotOptionAgent[]
}
export interface BotOptions {
  machines: BotOptionMachine[]
  groups: { groupId: string; name: string }[]
  /** 能勾的外部服务（云鸢自己恒可用、不在清单里）。 */
  services: { id: string; name: string }[]
  events: BotEventName[]
  /** 正在使用的时区（IANA 名）。 */
  timezone: string
  /** 这次没读到的部分；缺省或空 = 都读到了。 */
  unavailable?: BotOptionsPart[]
  /** 账号自己设过时区没有；服务端没给这一项时为空，此时不提供更改。 */
  timezoneSet?: boolean
}
/** 选项里可能没读到的部分（服务端给的串数组，只认这三个）。 */
export type BotOptionsPart = 'timezone' | 'groups' | 'services'
const OPTION_PARTS: readonly BotOptionsPart[] = ['timezone', 'groups', 'services']
/** 只收字符串数组里认得的值，其它一概忽略。 */
function optionParts(v: unknown): BotOptionsPart[] {
  return Array.isArray(v) ? OPTION_PARTS.filter((part) => v.includes(part)) : []
}
export interface BotRunsPage {
  runs: BotRunView[]
  /** 还有更早的记录时给出：下一页的 before 游标（不透明串，原样带回）。 */
  next?: string
}
/** 做不到只看不改的家：只能「可以改」（有 writeCap），或两档都不能选（有 writeReason）。 */
export interface BotOtherAgentWire { agent: string; vendor?: string; writeCap?: AgentAutomationCap; writeReason?: string; readOnlyReason?: string }
/** /bots/options 的原始回包（只列用到的字段）。 */
export interface BotOptionsWire {
  machines: { machineId: string; name: string; online: boolean; agents: { agent: string; vendor?: string; agentCap: AgentAutomationCap; writeCap?: AgentAutomationCap; writeReason?: string }[]; otherAgents?: BotOtherAgentWire[] }[]
  groups: { groups: { groupId: string; name: string }[]; next?: string }
  events: BotEventName[]
  timezone: string
  timezoneSet?: boolean
  services: { id: string; name: string; displayName?: string }[]
  modelOptions: { machineId: string; agent: string; models: string[]; supported: boolean }[]
  unavailable?: unknown
}
/** 换成某个时区会影响哪些已开启的自动：最多列 3 个，nextAt 为空 = 时间已过、不会再运行。 */
export interface TimezonePreview {
  affected: { id: string; name: string; nextAt: string | null }[]
  affectedTotal: number
}
/** tz = 保存后账号的时区；source=browser 时为空表示会挪动已开启的自动，服务端什么都没写、账号仍没设过。
 *  rescheduled = 重新安排了几个；expired = 时间已过、不会再运行的几个（不算在前一个里）。 */
export interface TimezoneSaved {
  tz?: string
  rescheduled?: number
  expired?: number
}
export interface BotDeletePreview {
  name: string
  runs: number
  pendingConfirms: number
  confirmationToken: string
}
export interface BotFollowUp {
  sessionId: string
  /** 接回了这次运行的那条会话（true），还是新开了一条（false）。 */
  resumed?: boolean
}

/** 原始选项 → 界面用的选项：能力取各家上报的 agentCap；模型只在这家开放选模型时给。 */
function normalizeOptions(w: BotOptionsWire): BotOptions {
  const models = (machineId: string, agent: string, cap?: AgentAutomationCap): string[] => {
    const o = w.modelOptions?.find((x) => x.machineId === machineId && x.agent === agent)
    return cap?.model && o?.supported ? (o.models ?? []) : []
  }
  const label = (a: { agent: string; vendor?: string }) => agentDisplayOf(a.agent) ?? (a.vendor ? agentDisplayOf(a.vendor) : undefined) ?? a.agent
  const write = (a: BotOtherAgentWire): AgentAutomationWriteCap | undefined => (a.writeCap || a.writeReason ? { cap: a.writeCap, reason: a.writeReason, readOnlyReason: a.readOnlyReason } : undefined)
  return {
    machines: (w.machines ?? []).map((m) => ({
      machineId: m.machineId, name: m.name, online: m.online,
      agents: [
        ...(m.agents ?? []).map((a) => ({ agent: a.agent, label: label(a), models: models(m.machineId, a.agent, a.agentCap), cap: a.agentCap, write: write(a) })),
        ...(m.otherAgents ?? []).map((a) => ({ agent: a.agent, label: label(a), models: models(m.machineId, a.agent, a.writeCap), write: write(a) })),
      ],
    })),
    groups: w.groups?.groups ?? [],
    services: (w.services ?? []).map((x) => ({ id: x.id, name: x.displayName || x.name })),
    events: w.events ?? [],
    timezone: w.timezone ?? '',
    unavailable: optionParts(w.unavailable),
    timezoneSet: w.timezoneSet,
  }
}

async function call<T>(method: 'GET' | 'POST', path: string, body?: unknown): Promise<T> {
  // 开发环境的示例页（?mock=1）：不走网络。
  if (import.meta.env.DEV && config.mock) {
    const demo = await import('./botsMockApi')
    return demo.mockBots(method, path, body) as T
  }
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
    throw new BotApiError('network')
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { code?: unknown; error?: unknown; field?: unknown }
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new BotApiError(code || `http_${resp.status}`, resp.status, typeof data.field === 'string' ? data.field : '')
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json().catch(() => ({}))) as T
}

const enc = encodeURIComponent

export const botsApi = {
  async list(): Promise<BotView[]> {
    return (await call<{ items?: BotView[] }>('GET', '/bots'))?.items ?? []
  },
  async get(id: string): Promise<BotView> {
    return call<BotView>('GET', `/bots/${enc(id)}`)
  },
  async create(input: BotInput, idemKey = newKey()): Promise<BotView> {
    return call<BotView>('POST', '/bots', { ...input, idemKey })
  },
  async update(id: string, rev: number, input: BotInput): Promise<BotView> {
    return call<BotView>('POST', `/bots/${enc(id)}`, { ...input, rev })
  },
  async pause(id: string): Promise<BotView> {
    return (await call<{ bot: BotView }>('POST', `/bots/${enc(id)}/pause`, {})).bot
  },
  async resume(id: string): Promise<BotView> {
    return (await call<{ bot: BotView }>('POST', `/bots/${enc(id)}/resume`, {})).bot
  },
  /** 试跑：返回开出的那条运行。 */
  async tryRun(id: string, idemKey = newKey()): Promise<BotRunView> {
    return (await call<{ run: BotRunView }>('POST', `/bots/${enc(id)}/try`, { idemKey })).run
  },
  /** 删除第一段：只取预览（会清掉几条运行记录、还有几件事在等你决定）与确认票。 */
  async previewDelete(id: string): Promise<BotDeletePreview> {
    return call<BotDeletePreview>('POST', `/bots/${enc(id)}/delete`, {})
  },
  /** 删除第二段：带票确认，只删一次。 */
  async confirmDelete(id: string, confirmationToken: string): Promise<void> {
    await call('POST', `/bots/${enc(id)}/delete`, { confirmationToken })
  },
  async runs(id: string, q: { before?: string; limit?: number } = {}): Promise<BotRunsPage> {
    const p = new URLSearchParams()
    if (q.before) p.set('before', q.before)
    if (q.limit) p.set('limit', String(q.limit))
    const s = p.toString()
    const data = await call<{ items?: BotRunView[]; nextBefore?: string }>('GET', `/bots/${enc(id)}/runs${s ? `?${s}` : ''}`)
    return { runs: data?.items ?? [], next: data?.nextBefore || undefined }
  },
  async run(id: string, runId: string): Promise<BotRunView> {
    return call<BotRunView>('GET', `/bots/${enc(id)}/runs/${enc(runId)}`)
  },
  /** 长结果正文。 */
  async result(id: string, runId: string): Promise<string> {
    return (await call<{ text?: string }>('GET', `/bots/${enc(id)}/runs/${enc(runId)}/result`))?.text ?? ''
  },
  /** 接着问：会话家接回这次的会话，其余家新开会话带上要求与结果（是否接回由页面按会话号比对）。 */
  async followUp(id: string, runId: string): Promise<{ sessionId: string }> {
    return call<{ sessionId: string }>('POST', `/bots/${enc(id)}/runs/${enc(runId)}/follow-up`, {})
  },
  async options(): Promise<BotOptions> {
    return normalizeOptions(await call<BotOptionsWire>('GET', '/bots/options'))
  },
  /** 换成这个时区会影响哪些自动；只看不改。 */
  async previewTimezone(tz: string): Promise<TimezonePreview> {
    const r = await call<Partial<TimezonePreview>>('GET', `/account/timezone?preview=${enc(tz)}`)
    return { affected: r?.affected ?? [], affectedTotal: r?.affectedTotal ?? 0 }
  },
  /** browser = 账号还没有时区时静默记下浏览器时区（服务端只在未设置、且不会挪动已开启的自动时才写）；user = 用户自己改。 */
  async setTimezone(tz: string, source: 'browser' | 'user' = 'browser'): Promise<TimezoneSaved> {
    return (await call<TimezoneSaved | undefined>('POST', '/account/timezone', { tz, source })) ?? {}
  },
}

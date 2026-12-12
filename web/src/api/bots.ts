// 自动化的 REST 客户端（视图类型见 wire/events.ts 的 Bot*，路由与 MCP 方法一一对应，设计稿 §3.2）：
//   GET  /v1/bots · POST /v1/bots · GET /v1/bots/:id · POST /v1/bots/:id（带 rev）
//   POST /v1/bots/:id/{pause,resume,try,delete}   删除两段：不带 confirmationToken 取预览，带票才删
//   GET  /v1/bots/:id/runs?before=&limit= · GET /v1/bots/:id/runs/:rid[/result] · POST /v1/bots/:id/runs/:rid/follow-up
//   GET  /v1/bots/options · POST /v1/account/timezone
// relay 只回码不回文案：这里只往外抛 BotApiError(code)，给人看的话由 botErrorText 按码查，认不得的码走兜底。
// ?mock=1（开发环境）时不走网络，用 api/botsMockApi.ts 里同形的示例数据。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import type { AgentAutomationCap, BotDelivery, BotEventName, BotLimits, BotRunView, BotTrigger, BotView } from '../wire/events'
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
  deliver: BotDelivery
  limits: BotLimits
}

export interface BotOptionAgent {
  agent: string
  label: string
  /** 可选的模型；cap.model 为假时只有这家的默认模型。 */
  models: string[]
  cap: AgentAutomationCap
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
  /** 事件范围里可选的会话（taskId → 显示名）。 */
  sessions?: { taskId: string; name: string }[]
  /** 能勾的外部服务（云鸢自己恒可用，fixed）。 */
  services: { id: string; name: string; fixed?: boolean }[]
  events: BotEventName[]
  /** 账号时区（IANA 名）；空 = 还没设过。 */
  timezone: string
}
export interface BotRunsPage {
  runs: BotRunView[]
  /** 还有更早的记录时给出：下一页的 before 游标。 */
  next?: string
}
export interface BotDeletePreview {
  name: string
  runs: number
  pendingConfirms: number
  confirmationToken: string
}
export interface BotFollowUp {
  sessionId: string
  /** 接着这条会话（true）还是新开了一条（false）。 */
  resumed?: boolean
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
// 接口回包的外壳不在契约里写死：列表既可能直接是数组，也可能包在一层里，这里两种都认。
function listOf<T>(data: unknown, key: string): T[] {
  if (Array.isArray(data)) return data as T[]
  const inner = (data as Record<string, unknown> | null)?.[key]
  return Array.isArray(inner) ? (inner as T[]) : []
}
const botOf = (data: unknown): BotView => ((data as { bot?: BotView } | null)?.bot ?? data) as BotView

export const botsApi = {
  async list(): Promise<BotView[]> {
    return listOf<BotView>(await call('GET', '/v1/bots'), 'bots')
  },
  async get(id: string): Promise<BotView> {
    return botOf(await call('GET', `/v1/bots/${enc(id)}`))
  },
  async create(input: BotInput, idemKey = newKey()): Promise<BotView> {
    return botOf(await call('POST', '/v1/bots', { ...input, idemKey }))
  },
  async update(id: string, rev: number, input: BotInput): Promise<BotView> {
    return botOf(await call('POST', `/v1/bots/${enc(id)}`, { ...input, rev }))
  },
  async pause(id: string): Promise<BotView> {
    return botOf(await call('POST', `/v1/bots/${enc(id)}/pause`, {}))
  },
  async resume(id: string): Promise<BotView> {
    return botOf(await call('POST', `/v1/bots/${enc(id)}/resume`, {}))
  },
  /** 试跑：返回开出的那条运行。 */
  async tryRun(id: string, idemKey = newKey()): Promise<BotRunView> {
    const r = await call<{ run?: BotRunView }>('POST', `/v1/bots/${enc(id)}/try`, { idemKey })
    return (r?.run ?? r) as BotRunView
  },
  /** 删除第一段：只取预览（会清掉几条运行记录、还有几件事在等你决定）与确认票。 */
  async previewDelete(id: string): Promise<BotDeletePreview> {
    return call<BotDeletePreview>('POST', `/v1/bots/${enc(id)}/delete`, {})
  },
  /** 删除第二段：带票确认，只删一次。 */
  async confirmDelete(id: string, confirmationToken: string): Promise<void> {
    await call('POST', `/v1/bots/${enc(id)}/delete`, { confirmationToken })
  },
  async runs(id: string, q: { before?: string; limit?: number } = {}): Promise<BotRunsPage> {
    const p = new URLSearchParams()
    if (q.before) p.set('before', q.before)
    if (q.limit) p.set('limit', String(q.limit))
    const s = p.toString()
    const data = await call<unknown>('GET', `/v1/bots/${enc(id)}/runs${s ? `?${s}` : ''}`)
    const next = (data as { next?: unknown } | null)?.next
    return { runs: listOf<BotRunView>(data, 'runs'), next: typeof next === 'string' && next ? next : undefined }
  },
  async run(id: string, runId: string): Promise<BotRunView> {
    const r = await call<{ run?: BotRunView }>('GET', `/v1/bots/${enc(id)}/runs/${enc(runId)}`)
    return (r?.run ?? r) as BotRunView
  },
  /** 长结果正文。 */
  async result(id: string, runId: string): Promise<string> {
    const r = await call<{ text?: string } | string>('GET', `/v1/bots/${enc(id)}/runs/${enc(runId)}/result`)
    return typeof r === 'string' ? r : (r?.text ?? '')
  },
  /** 接着问：会话家接回这次的会话，其余家新开会话带上要求与结果。 */
  async followUp(id: string, runId: string): Promise<BotFollowUp> {
    return call<BotFollowUp>('POST', `/v1/bots/${enc(id)}/runs/${enc(runId)}/follow-up`, {})
  },
  async options(): Promise<BotOptions> {
    return call<BotOptions>('GET', '/v1/bots/options')
  },
  /** 账号还没有时区时静默上报浏览器时区（服务端只在未设置时生效）。 */
  async setTimezone(tz: string): Promise<void> {
    await call('POST', '/v1/account/timezone', { timezone: tz, source: 'browser' })
  },
}

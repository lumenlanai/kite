// 审计两层投影的 REST 客户端。
//
// 上层一行 = 一件事，或一条不挂在任何一件事下面的独立记录；下层一行 = 一次调用或一次权限判定，
// **展开才取**（列表接口不内联子行：一屏几十件事、每件事几十条调用，全内联会把首屏拖垮）。
//
// 🔴 隐私口径（判据 C5）：这一层只有元数据，没有任务正文、提示词、回复、调用方 Skill、
// 请求体、结果内容与凭据的位置——relay 侧 DTO 里就没有这些字段。

import { config } from './config'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'

export type AuditThreadKind = 'task' | 'action' | 'record' | 'group'
export type AuditOrigin = 'app' | 'self' | 'agent'
export type AuditResult = 'ok' | 'error' | 'denied'
export type AuditStepType = 'call' | 'permission' | 'task'
/**
 * 业务模块：这一页现在按「这是哪一类事」分，而不是按「谁发起的」。
 * 只有 fromApp 那一类才谈来源（是哪个应用交办的）；其余三类界面上说的是在哪台机器、谁在做。
 */
export type AuditCategory = 'crossMachine' | 'authorization' | 'action' | 'fromApp' | 'release'

export interface AuditThread {
  id: string
  kind: AuditThreadKind
  at: string
  /** 只有「一件事」那两类行有：行动标题 / 委派任务摘要，是用户自己写下的文字。 */
  title?: string
  /** 只有独立记录有：发生了什么（审计 kind 原值）。relay 只回码，文案由这里查——
   *  服务端没有账号语言这个概念，在那边拼中文，英文界面上就会冒中文。 */
  event?: string
  category: AuditCategory
  origin: AuditOrigin
  sourceApp?: string
  sourceName?: string
  machineId?: string
  agent?: string
  method?: string
  path?: string
  durationMs: number
  result: AuditResult
  status?: string
  steps: number
  expandable: boolean
  /** 这件事最后一次有动静的时刻：时间窗按它筛，排序仍按 at（事情开始的时刻）。 */
  lastAt?: string
}

export interface AuditStep {
  at: string
  type: AuditStepType
  /** 一次调用做的是什么（route / plan / evaluate / decide…）。 */
  purpose?: string
  /** 一次权限判定发生了什么（审计 kind 原值）。 */
  event?: string
  category?: AuditCategory
  /** 只有被折叠的那类下层行有：它自己的标题与状态。 */
  title?: string
  state?: string
  machineId?: string
  agent?: string
  sourceApp?: string
  sourceName?: string
  method?: string
  path?: string
  status?: number
  attempts?: number
  durationMs: number
  result: AuditResult
  errorCode?: string
  workOrderId?: string
}

export interface AuditAnomaly {
  type: 'headless' | 'app'
  reason: 'failure_rate' | 'volume_spike'
  current: number
  failures: number
  baselinePer15: number
}

export interface AuditSummary {
  windowMinutes: number
  total: number
  headless: number
  app: number
  failures: number
  baselinePer15: number
  anomaly?: AuditAnomaly
}

// counts 让「一条不丢」在界面之外也可核对：落点（standalone + steps）必须等于
// 合并前两份流水的条目数（calls + permissions）。relay 侧有守恒测试钉着。
export interface AuditCounts {
  tasks: number
  actions: number
  standalone: number
  steps: number
  calls: number
  permissions: number
  /** 被折进容器行的上层行数：折了多少，界面上如实说得出来。 */
  grouped?: number
}

export interface AuditThreadPage {
  entries: AuditThread[]
  summary: AuditSummary
  counts: AuditCounts
  total: number
  limit: number
  offset: number
}

export interface AuditThreadParams {
  q?: string
  category?: AuditCategory | ''
  origin?: AuditOrigin | ''
  result?: AuditResult | ''
  since?: string
  until?: string
  limit?: number
  offset?: number
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

// ── mock（离线原型 / E2E / 视觉门）──
// i18n-allow-block: 样本数据只在 dev 的 mock 分支存在，生产构建会把它摇掉
// 离线原型 / 视觉门的样本：时刻按**相对现在**生成。写死日期的话，页面默认的「最近 24 小时」
// 相对窗口会滤掉过时的样本，因此 fixture 的时间应随当前时间平移。
function agoISO(minutes: number): string {
  return new Date(Date.now() - minutes * 60_000).toISOString()
}

function mockThreadRows(): AuditThread[] {
  return [
    {
      id: 'task:del_1', kind: 'task', at: agoISO(96), title: '跨仓发布 v0.9.9',
      category: 'fromApp',
      origin: 'app', sourceApp: 'robin', sourceName: '知更 Robin', machineId: 'ubuntu', agent: 'codex',
      durationMs: 134_000, result: 'ok', status: 'running', steps: 4, expandable: true,
    },
    {
      id: 'task:del_2', kind: 'task', at: agoISO(89), title: '归档清理',
      category: 'fromApp', origin: 'app', sourceApp: 'robin', sourceName: '知更 Robin', machineId: 'ubuntu', agent: 'codex',
      durationMs: 8_200, result: 'ok', status: 'done', steps: 2, expandable: true,
    },
    {
      id: 'action:ap_1', kind: 'action', at: agoISO(122), title: 'relay 用的是哪个端口？',
      category: 'action', origin: 'self', machineId: 'ubuntu', agent: 'codex',
      durationMs: 2_700, result: 'ok', status: 'completed', steps: 1, expandable: true,
    },
    {
      id: 'record:attach.open', kind: 'record', at: agoISO(108),
      event: 'attach.open', category: 'authorization', origin: 'self', machineId: 'PC-B',
      durationMs: 0, result: 'ok', steps: 0, expandable: false,
    },
    {
      id: 'record:scope.denied', kind: 'record', at: agoISO(117),
      event: 'scope.denied', category: 'authorization', origin: 'app', sourceApp: 'beemail', sourceName: '信蜂',
      durationMs: 9, result: 'denied', steps: 0, expandable: false,
    },
    {
      id: 'record:share.invite', kind: 'record', at: agoISO(140),
      event: 'share.invite', category: 'authorization', origin: 'self', machineId: 'PC-A',
      durationMs: 0, result: 'ok', steps: 0, expandable: false,
    },
    {
      // relay 回的结果码不止 ok / error / denied：这一条钉住「查不到文案也不许把键甩出来」。
      id: 'record:remote.exec', kind: 'record', at: agoISO(101),
      event: 'remote.exec', category: 'crossMachine', origin: 'self', machineId: 'build-box', agent: 'codex',
      durationMs: 0, result: 'dispatched' as AuditResult, steps: 0, expandable: false,
    },
    {
      // 一次传输被 agent 切成六十片：上层折成一行，展开一条不少。
      id: 'group:transfer', kind: 'group', at: agoISO(131),
      title: 'sample-app/.kite-transfer/b7e39e7/bundle-b7e39e7.part.a',
      event: 'remote.file.read', category: 'crossMachine', origin: 'agent',
      machineId: 'build-box', agent: 'codex',
      durationMs: 6_400, result: 'ok', steps: 60, expandable: true,
    },
  ]
}

const mockThreads: AuditThread[] = mockThreadRows()

const mockSteps: Record<string, AuditStep[]> = {
  'task:del_1': [
    { at: '2026-08-19T10:24:03Z', type: 'call', purpose: 'route', machineId: 'ubuntu', agent: 'codex', durationMs: 3_100, result: 'ok' },
    { at: '2026-08-19T10:24:21Z', type: 'call', purpose: 'plan', machineId: 'ubuntu', agent: 'codex', durationMs: 18_400, result: 'ok' },
    { at: '2026-08-19T10:25:02Z', type: 'permission', event: 'remote.agent', machineId: 'PC-B', durationMs: 0, result: 'ok' },
    { at: '2026-08-19T10:26:10Z', type: 'call', purpose: 'evaluate', machineId: 'PC-B', agent: 'claude', durationMs: 62_000, result: 'ok' },
  ],
  'task:del_2': [
    { at: '2026-08-19T10:31:01Z', type: 'call', purpose: 'route', machineId: 'ubuntu', agent: 'codex', durationMs: 2_100, result: 'ok' },
    { at: '2026-08-19T10:31:06Z', type: 'call', purpose: 'decide', machineId: 'ubuntu', agent: 'codex', durationMs: 6_100, result: 'ok' },
  ],
  'action:ap_1': [
    { at: '2026-08-19T09:58:02Z', type: 'call', purpose: 'route', machineId: 'ubuntu', agent: 'codex', durationMs: 2_700, result: 'ok' },
  ],
  'group:transfer': Array.from(
    { length: 60 },
    (_unused, i): AuditStep => ({
      at: agoISO(131 - i * 0.05),
      type: 'task', category: 'crossMachine', state: 'done',
      title: `sample-app/.kite-transfer/b7e39e7/bundle-b7e39e7.part.a${String(i).padStart(2, '0')}`,
      machineId: 'build-box', agent: 'codex', durationMs: 90 + i, result: 'ok',
    }),
  ),
}

let mockOverride: AuditThreadPage | null = null
let mockFailure = ''

function mockCounts(entries: AuditThread[]): AuditCounts {
  const steps = entries.reduce((sum, entry) => sum + entry.steps, 0)
  const standalone = entries.filter((entry) => entry.kind === 'record').length
  return {
    tasks: entries.filter((entry) => entry.kind === 'task').length,
    actions: entries.filter((entry) => entry.kind === 'action').length,
    standalone,
    steps,
    grouped: entries.filter((entry) => entry.kind === 'group').reduce((sum, entry) => sum + entry.steps, 0),
    // 守恒：落点（standalone + steps）= 合并前两份流水之和。
    calls: steps + standalone - 2,
    permissions: 2,
  }
}

function mockPage(params: AuditThreadParams): AuditThreadPage {
  const q = (params.q ?? '').trim().toLowerCase()
  const limit = params.limit && params.limit > 0 ? params.limit : 25
  const offset = Math.max(params.offset ?? 0, 0)
  const rows = mockThreads
    .slice()
    .sort((a, b) => (a.at < b.at ? 1 : -1))
    .filter((entry) => {
      if (params.category && entry.category !== params.category) return false
      if (params.origin && entry.origin !== params.origin) return false
      if (params.result && entry.result !== params.result) return false
      if (params.since && entry.at < params.since) return false
      if (params.until && entry.at > params.until) return false
      if (!q) return true
      return `${entry.title ?? ''} ${entry.event ?? ''} ${entry.sourceName ?? ''} ${entry.sourceApp ?? ''} ${entry.machineId ?? ''} ${entry.agent ?? ''}`
        .toLowerCase().includes(q)
    })
  return {
    entries: rows.slice(offset, offset + limit), total: rows.length, limit, offset,
    counts: mockCounts(mockThreads),
    summary: { windowMinutes: 15, total: 42, headless: 30, app: 12, failures: 1, baselinePer15: 11.5 },
  }
}

// 视觉门的慢查询接缝（仅 mock 模式可达）：真实的审计页要读三份记录，
// 慢的时候必须有骨架而不是空白——而 mock 是同步返回的，截不到那一帧。喂一个毫秒数即可看到真实骨架。
function mockDelayMs(): number {
  try {
    return Number(sessionStorage.getItem('kite.validation.auditDelayMs')) || 0
  } catch {
    return 0
  }
}

export async function listAuditThreads(params: AuditThreadParams = {}): Promise<AuditThreadPage> {
  if (config.mock) {
    const delay = mockDelayMs()
    if (delay > 0) await new Promise((resolve) => setTimeout(resolve, delay))
    if (mockFailure) throw new Error(mockFailure)
    if (mockOverride) return mockOverride
    return mockPage(params)
  }
  const query = new URLSearchParams()
  if (params.q) query.set('q', params.q)
  if (params.category) query.set('category', params.category)
  if (params.origin) query.set('origin', params.origin)
  if (params.result) query.set('result', params.result)
  if (params.since) query.set('since', params.since)
  if (params.until) query.set('until', params.until)
  if (params.limit) query.set('limit', String(params.limit))
  if (params.offset) query.set('offset', String(params.offset))
  const encoded = query.toString()
  const response = await fetch(`${config.apiBase}/audit/threads${encoded ? `?${encoded}` : ''}`, {
    headers: await authHeaders(),
  })
  if (!response.ok) {
    const text = await response.text().catch(() => '')
    throw new Error(humanizeError(text, `加载审计失败（HTTP ${response.status}）`))
  }
  return response.json() as Promise<AuditThreadPage>
}

// since 与列表同源：relay 把同一档时间窗的装配结果缓存起来，
// 展开带上同一个 since 才落在同一份上，不会为一次展开把三张表重算一遍。
export async function listAuditSteps(threadId: string, since?: string, until?: string): Promise<AuditStep[]> {
  if (config.mock) {
    if (mockFailure) throw new Error(mockFailure)
    return mockSteps[threadId] ?? []
  }
  const params = new URLSearchParams()
  if (since) params.set('since', since)
  if (until) params.set('until', until)
  const query = params.size ? `?${params}` : ''
  const response = await fetch(
    `${config.apiBase}/audit/threads/${encodeURIComponent(threadId)}/steps${query}`,
    { headers: await authHeaders() },
  )
  if (!response.ok) {
    const text = await response.text().catch(() => '')
    throw new Error(humanizeError(text, `展开这件事失败（HTTP ${response.status}）`))
  }
  const data = (await response.json()) as { steps?: AuditStep[] }
  return data.steps ?? []
}

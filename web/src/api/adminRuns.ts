// 管理员授权通道（在一台电脑上以管理员身份执行一项登记过的操作）的网页接口。
//
// 发起、取消、查询走 HTTP；「打开授权终端」不走 HTTP，由网页这条连接自己发 admin.open 帧、等 admin.open.result
// （见 ws.ts 的 openAdminTerminal）。错误一律只给码，话由 errors.ts 与界面按码说。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { config } from './config'
import { humanizeError } from './errors'
import type { AdminOpenOutcome } from './ws'
import type { MessageKey } from '../i18n/messages'
import type { AdminRunStateName, DecisionAccessAdmin } from '../wire/events'

/** 接口回的错误：code 是 relay 的错误码；reason / field / runId 是它带的补充。 */
export class AdminRunError extends Error {
  readonly code: string
  readonly reason?: string
  readonly field?: string
  readonly runId?: string
  constructor(code: string, extra: { reason?: string; field?: string; runId?: string } = {}) {
    super(code)
    this.name = 'AdminRunError'
    this.code = code
    this.reason = extra.reason
    this.field = extra.field
    this.runId = extra.runId
  }
}

export interface AdminRunCreated {
  runId: string
  decisionId?: string
  state: AdminRunStateName
}

/** GET /admin-runs/:runId：与智能体读回的同一份投影。 */
export interface AdminRunReadback {
  runId: string
  machineId: string
  state: AdminRunStateName
  kind: 'template' | 'command'
  template?: string
  summary: Record<string, string>
  command: string
  full: string
  decisionId?: string
  exitCode?: number
  phase?: 'password' | 'run'
  reason?: string
  exitConfirmed?: boolean
  cancelledBy?: 'user' | 'initiator'
  outcomeKnown?: boolean
}

async function call<T>(method: 'GET' | 'POST', path: string, body?: unknown): Promise<T> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}${path}`, {
    method,
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
    cache: 'no-store',
  })
  const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
  if (!resp.ok) {
    const str = (v: unknown) => (typeof v === 'string' && v ? v : undefined)
    throw new AdminRunError(str(data.error) ?? `http_${resp.status}`, { reason: str(data.reason), field: str(data.field), runId: str(data.runId) })
  }
  return data as T
}

/** 按登记的模板名发起一项操作；requestId 是幂等键，同一次点击重发要沿用。 */
export async function createAdminRun(req: { machineId: string; template: string; args?: Record<string, string>; requestId: string }): Promise<AdminRunCreated> {
  if (import.meta.env.DEV && config.mock) return { runId: 'adm_mock', decisionId: 'am_adm_mock', state: 'preparing' }
  return call<AdminRunCreated>('POST', '/admin-runs', { machineId: req.machineId, template: req.template, args: req.args ?? {}, requestId: req.requestId })
}

/** 拒绝与取消执行是同一个端点，重复调用回当前状态。 */
export async function cancelAdminRun(runId: string): Promise<{ state: AdminRunStateName }> {
  if (import.meta.env.DEV && config.mock) return { state: 'cancelled' }
  return call<{ state: AdminRunStateName }>('POST', `/admin-runs/${encodeURIComponent(runId)}/cancel`, {})
}

export async function getAdminRun(runId: string): Promise<AdminRunReadback> {
  return call<AdminRunReadback>('GET', `/admin-runs/${encodeURIComponent(runId)}`)
}

/** 打开授权终端：成功后这条连接成为查看者，终端输出随 admin.output 帧过来。 */
export async function openAdminRun(runId: string, cols: number, rows: number): Promise<AdminOpenOutcome> {
  // 连接层依赖各个 store，而决策 store 又经授权答复依赖本文件：用到时才取，免得绕成一圈。
  const { kite } = await import('./ws')
  return kite.openAdminTerminal(runId, cols, rows)
}

/** 一句话说明为什么没做成：admin_run_unsupported 带的 reason 比它本身更具体，优先说 reason；码不认识就回落 fallback，不露码。 */
export function adminRunErrorText(code: string, reason: string | undefined, fallback: string): string {
  const specific = code === 'admin_run_unsupported' && reason ? humanizeError(reason, '') : ''
  return specific || humanizeError(code, fallback)
}

/** 状态说明的语气：info 进行中 · done 完成 · warn 没成或需要留意 · muted 已结束、没有执行。 */
export type AdminPillTone = 'info' | 'done' | 'warn' | 'muted'
export interface AdminPill {
  key: MessageKey
  params?: Record<string, string | number>
  tone: AdminPillTone
}

/** 这些状态之后不会再变：终端只读、按钮收起。 */
export const ADMIN_TERMINAL_STATES: readonly AdminRunStateName[] = ['succeeded', 'failed', 'auth_failed', 'timeout', 'cancelled', 'machine_offline', 'daemon_restarted', 'expired', 'stale']

/** 一项申请此刻该怎么说：卡上的状态胶囊与弹框的状态行共用这一份，文案只取 adminRun.state.*。 */
export function adminStatePill(a: Pick<DecisionAccessAdmin, 'state' | 'reason' | 'exitCode' | 'phase' | 'exitConfirmed' | 'cancelledBy' | 'outcomeKnown' | 'unreachable'>, opts: { offline?: boolean; expired?: boolean } = {}): AdminPill {
  const waiting = a.state === 'preparing' || a.state === 'trial' || a.state === 'needs_password' || a.state === 'requested'
  const state = opts.expired && waiting ? 'expired' : a.state
  switch (state) {
    case 'preparing':
    case 'trial':
    case 'needs_password':
    case 'requested':
      return opts.offline ? { key: 'adminRun.state.offline_now', tone: 'warn' } : { key: 'adminRun.state.requested', tone: 'info' }
    case 'awaiting_password':
      return { key: 'adminRun.state.awaiting_password', tone: 'info' }
    case 'running':
      return a.unreachable ? { key: 'adminRun.state.running_unreachable', tone: 'warn' } : { key: 'adminRun.state.running', tone: 'info' }
    case 'succeeded':
      return { key: 'adminRun.state.succeeded', tone: 'done' }
    case 'failed':
      if (a.reason === 'no_prompt') return { key: 'adminRun.state.no_prompt', tone: 'warn' }
      // 没有结束码 = 命令没有真正跑起来（准备阶段就没成）。
      if (a.exitCode === undefined) return { key: 'adminRun.state.failed_prepare', tone: 'warn' }
      return { key: 'adminRun.state.failed', params: { code: a.exitCode }, tone: 'warn' }
    case 'auth_failed':
      return { key: 'adminRun.state.auth_failed', tone: 'warn' }
    case 'timeout':
      if (a.reason === 'no_prompt') return { key: 'adminRun.state.no_prompt', tone: 'warn' }
      if (a.phase === 'password') return { key: 'adminRun.state.timeout_password', tone: 'warn' }
      return { key: a.exitConfirmed === true ? 'adminRun.state.timeout_run' : 'adminRun.state.timeout_run_unconfirmed', tone: 'warn' }
    case 'cancelled':
      return { key: a.cancelledBy === 'initiator' ? 'adminRun.state.cancelled_initiator' : 'adminRun.state.cancelled_user', tone: 'muted' }
    case 'machine_offline':
      // 只有明确知道没执行才说「没有执行」，其余都说「结果不确定」。
      return a.outcomeKnown === true ? { key: 'adminRun.state.machine_offline', tone: 'muted' } : { key: 'adminRun.state.machine_offline_unknown', tone: 'warn' }
    case 'daemon_restarted':
      return { key: 'adminRun.state.daemon_restarted', tone: 'warn' }
    case 'expired':
      return { key: 'adminRun.state.expired', tone: 'muted' }
    case 'stale':
      return { key: 'adminRun.state.stale', tone: 'warn' }
  }
}

// 电脑上云鸢更新的 REST 客户端：先预览（会打断谁）、再凭预览给的确认票确认。
// 网页与 MCP 走服务端同一份预览与状态：这里不在前端自己数人，范围以服务端冻结的预览为准。
// 🔴 路径不带 `/v1`：`config.apiBase` 本身就是 relay 的 v1 基址（见 apiPaths.test.ts）。
// 服务端只回码不回文案：码翻成人话，认不出的码走通用兜底，绝不把码本身露到界面上。
import { config } from './config'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { accessToken } from '@lumenlanai/kite-web/auth'

export type MachineUpdateMode = 'now' | 'when_idle' | 'cancel' | 'skip'

export interface MachineUpdateSessionRow {
  sessionId: string
  title: string
  agent: string
  activity: 'working' | 'idle'
  workingReason?: 'turn' | 'awaiting_input' | 'recent_io' | 'shell' | 'starting' | 'background_shells' | 'composing'
  afterUpdate: 'auto_resume' | 'continue_later' | 'not_resumed'
  notResumedReason?: 'shell' | 'agent_cannot_continue' | 'action_role'
}

export interface MachineUpdatePreview {
  mode: MachineUpdateMode
  state?: string
  waitingSince?: string
  windowUntil?: string
  machine: { id: string; name: string; currentVersion?: string; targetVersion: string }
  sessions: MachineUpdateSessionRow[]
  activeRemoteCommands: Array<{ id: string; summary: string; startedAt: string }>
  releaseJobs?: Array<{ jobId: string }>
  pendingStarts?: number
  /** 这个目标版本上次在这台电脑上没装好；只有「立即更新」会再试。 */
  failedHere?: boolean
  yourConversationInterrupted?: boolean
  expiresAt: string
  /** 确认时必须原样带回：服务端据此核对「预览之后范围没变」，并保证同一张票只结算一次。 */
  confirmationToken: string
}

export type MachineUpdateOutcome =
  | { kind: 'started'; runId?: string; target?: string }
  | { kind: 'scheduled'; runId?: string; until?: string; waitingFor?: 'release_job' }
  | { kind: 'backoff'; nextAt: string }
  | { kind: 'cancelled' }
  | { kind: 'skipped' }
  | { kind: 'stale' }
  | { kind: 'unknown' }
  | { kind: 'current' }

export class MachineUpdateError extends Error {
  constructor(readonly code: string, readonly status: number, message: string) { super(message); this.name = 'MachineUpdateError' }
}

const CODE_KEYS: Record<string, MessageKey> = {
  machine_offline: 'dev.update.err.offline',
  no_update_pending: 'dev.update.err.current',
  update_unavailable: 'dev.update.err.unavailable',
  preview_stale: 'dev.update.dlg.stale',
  nothing_scheduled: 'dev.update.err.nothingScheduled',
  update_in_progress: 'dev.update.err.updateInProgress',
  not_owner: 'dev.update.err.notOwner',
  machine_scope_denied: 'dev.update.err.notOwner',
  not_found: 'dev.update.err.notOwner',
  demo_denied: 'dev.update.err.demo',
}
/** 预览已变 / 确认票失效：不是故障，重新看一眼就行。 */
const isStaleCode = (code: string) => code === 'preview_stale' || code === 'invalid_confirmation'

export function machineUpdateErrorMessage(code: string): string {
  const key = CODE_KEYS[code]
  return key ? t(key) : t('dev.update.err.generic')
}

async function failure(resp: Response): Promise<MachineUpdateError> {
  let code = ''
  try {
    const v = (await resp.json()) as { error?: unknown }
    if (typeof v.error === 'string') code = v.error
  } catch { /* 不是 JSON：按通用兜底 */ }
  return new MachineUpdateError(code, resp.status, machineUpdateErrorMessage(code))
}

const mock = () => import.meta.env.DEV && config.mock && config.updateMock !== 'off'
const url = (id: string, tail: string) => `${config.apiBase}/machines/${encodeURIComponent(id)}/${tail}`

export async function previewMachineUpdate(id: string, mode: MachineUpdateMode): Promise<MachineUpdatePreview> {
  if (mock()) return (await import('./machineUpdateMock')).mockPreviewUpdate(id, mode)
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${url(id, 'update/preview')}?mode=${mode}`, { headers: { Authorization: `Bearer ${token}` } })
  } catch {
    throw new MachineUpdateError('', 0, t('dev.update.err.generic'))
  }
  if (!resp.ok) {
    const err = await failure(resp)
    if (err.code === 'request_unavailable' && (mode === 'now' || mode === 'when_idle')) {
      throw new MachineUpdateError(err.code, err.status, t('dev.update.manual.unknown'))
    }
    throw err
  }
  const body = (await resp.json()) as MachineUpdatePreview
  return { ...body, sessions: body.sessions ?? [], activeRemoteCommands: body.activeRemoteCommands ?? [] }
}

// 同一张确认票只发一次请求：重复点、重复调用拿到的是同一个结果（服务端对同一张票同样只结算一次）。
// 失败的那次不记，允许再试；成功或「预览已变」的结果留着，直到页面刷新。
const inflight = new Map<string, Promise<MachineUpdateOutcome>>()

export function confirmMachineUpdate(id: string, confirmationToken: string): Promise<MachineUpdateOutcome> {
  const hit = inflight.get(confirmationToken)
  if (hit) return hit
  const run = send(id, confirmationToken)
  inflight.set(confirmationToken, run)
  run.catch(() => { if (inflight.get(confirmationToken) === run) inflight.delete(confirmationToken) })
  return run
}

async function send(id: string, confirmationToken: string): Promise<MachineUpdateOutcome> {
  if (mock()) return (await import('./machineUpdateMock')).mockConfirmUpdate(id, confirmationToken)
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(url(id, 'update'), {
      method: 'POST',
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ confirmationToken }),
    })
  } catch {
    throw new MachineUpdateError('', 0, t('dev.update.err.generic'))
  }
  if (!resp.ok) {
    const err = await failure(resp)
    if (isStaleCode(err.code)) return { kind: 'stale' }
    throw err
  }
  const body = (await resp.json().catch(() => ({}))) as {
    status?: string; runId?: string; target?: string; until?: string; nextAt?: string; waitingFor?: 'release_job'
  }
  switch (body.status) {
    case 'update_started': return { kind: 'started', runId: body.runId, target: body.target }
    case 'scheduled': return { kind: 'scheduled', runId: body.runId, until: body.until, waitingFor: body.waitingFor }
    case 'backoff':
      if (body.nextAt) return { kind: 'backoff', nextAt: body.nextAt }
      break
    case 'schedule_cancelled': return { kind: 'cancelled' }
    case 'window_skipped': return { kind: 'skipped' }
    case 'preview_stale': return { kind: 'stale' }
    case 'update_in_progress': throw new MachineUpdateError('update_in_progress', resp.status, machineUpdateErrorMessage('update_in_progress'))
    case 'no_update_pending': return { kind: 'current' }
    case 'result_unknown': return { kind: 'unknown' }
  }
  throw new MachineUpdateError('', resp.status, t('dev.update.err.generic'))
}

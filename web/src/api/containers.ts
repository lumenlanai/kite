// 容器网页接口客户端。网页和 MCP 共用后端处理函数。
//   GET  /containers                          → {containers: ContainerState[]}（不含已释放与托管运行）
//   POST /containers {idempotencyKey,agent,channel} → 201 {container}（状态 stopped；名字由 relay 取默认名「智能体名 + 序号」，网页不传）
//   POST /containers/:id/export | restore | stop → {url, expiresAt} | {container} | 202 {container}
//   POST /containers/:id/remove/preview → {confirmationToken, expiresAt, savedBytes}；DELETE /containers/:id {confirmationToken} → {container}（released）
// 开对话不在这里：用 session.start{containerId}（api/ws.ts 的 openContainer）。
// relay 只回码：这里只往外抛 ContainerError(code)，给人看的话由 containerCodeText 按码取，
// 取不到走 ctr.error.unknown，界面上绝不漏出 container_busy 这类字样。
import { containerApprovalHook } from '@lumenlanai/kite-web/hooks'
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import { messages } from '../i18n/messages'
import type { MessageKey } from '../i18n/messages'
import type { ContainerState } from '../wire/events'
import type { MockReply } from './containersUiMock'

export type ContainerChannelId = 'platform' | 'byok'

export class ContainerError extends Error {
  /** 应答里随码附带的字段：containerId / scope / decisionId。 */
  public extra: Record<string, unknown>
  constructor(public code: string, public status = 0, extra: Record<string, unknown> = {}) {
    super(code)
    this.name = 'ContainerError'
    this.extra = extra
  }
}

export interface NewContainer {
  agent: string
  channel: ContainerChannelId
  idempotencyKey: string
}

type Method = 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE'
type Json = Record<string, unknown>
const mock = () => import.meta.env.DEV && config.mock

/** mock 与真 relay 走同一套应答处理：HTTP 状态 + JSON 体，带 error 的体一律当成码抛出（含 202 的 *_pending）。 */
function settle(status: number, data: Json | undefined): Json {
  const body = data ?? {}
  if (typeof body.error === 'string') {
    const { error, ...rest } = body
    throw new ContainerError(error, status, rest)
  }
  if (status < 200 || status >= 300) throw new ContainerError(`http_${status}`, status)
  return body
}

/** 开发预览里代替 relay 应答的函数。 */
export type MockResponder = (method: Method, path: string, body?: Json) => Promise<MockReply>

/** 容器与运营开关接口的唯一出口。开发预览的应答默认是容器的那一份；运营开关传自己的（mockReply）。 */
export async function containerRequest(method: Method, path: string, body?: Json, mockReply?: MockResponder): Promise<Json> {
  if (mock()) {
    const reply = mockReply ? await mockReply(method, path, body) : (await import('./containersUiMock')).mockContainerRequest(method, path, body)
    return settle(reply.status, reply.data)
  }
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    })
  } catch {
    throw new ContainerError('network')
  }
  const data = (await resp.json().catch(() => ({}))) as Json
  return settle(resp.status, data)
}

export async function listContainers(): Promise<ContainerState[]> {
  const r = await containerRequest('GET', '/containers')
  return Array.isArray(r.containers) ? (r.containers as ContainerState[]) : []
}

export async function createContainer(input: NewContainer): Promise<ContainerState> {
  const r = await containerRequest('POST', '/containers', { idempotencyKey: input.idempotencyKey, agent: input.agent, channel: input.channel })
  return r.container as ContainerState
}

/**
 * 回收向导里本次新建、却没能开成对话的空容器。createIdempotencyKey 是那次 POST /containers 用的幂等键：
 * relay 只认「创建键对得上、从没启动过」的空容器，用户已有的容器一概不动；已经回收过的重放也算成功。
 */
export async function discardEmptyContainer(id: string, createIdempotencyKey: string): Promise<void> {
  await containerRequest('POST', `/containers/${encodeURIComponent(id)}/discard-empty`, { createIdempotencyKey })
}

/** 上一次成功快照的一次性下载链接（只在已停止 / 已归档且保存过时给）。 */
export async function exportContainer(id: string): Promise<{ url: string; expiresAt: number }> {
  const r = await containerRequest('POST', `/containers/${encodeURIComponent(id)}/export`, {})
  return { url: String(r.url ?? ''), expiresAt: Number(r.expiresAt ?? 0) }
}

/** 停止：running / idle → saving（先保存、再停）；已经停着或在保存的原样回。 */
export async function stopContainer(id: string): Promise<ContainerState> {
  const r = await containerRequest('POST', `/containers/${encodeURIComponent(id)}/stop`, {})
  return r.container as ContainerState
}

/** 删除（两段式）：先预览拿确认票，用户在确认框点了再删。只有停着 / 归档 / 没起来的能删；删掉后容器与它保存的文件一起没有了。 */
export async function previewRemoveContainer(id: string): Promise<{ confirmationToken: string; savedBytes: number }> {
  const r = await containerRequest('POST', `/containers/${encodeURIComponent(id)}/remove/preview`, {})
  return { confirmationToken: String(r.confirmationToken ?? ''), savedBytes: Number(r.savedBytes ?? 0) }
}
export async function removeContainer(id: string, confirmationToken: string): Promise<ContainerState> {
  const r = await containerRequest('DELETE', `/containers/${encodeURIComponent(id)}`, { confirmationToken })
  return r.container as ContainerState
}

/** 开机：可能回 container_busy，或版本插件自己的准入拒绝码（文案由插件的 containerApprovalHook 给）。成功回 202。 */
export async function startContainer(id: string): Promise<ContainerState> {
  const r = await containerRequest('POST', `/containers/${encodeURIComponent(id)}/start`, {})
  return r.container as ContainerState
}

/** 重启：保存 → 关机 → 自动开机；受理运行中 / 空闲 / 失去联系的。 */
export async function restartContainer(id: string): Promise<ContainerState> {
  const r = await containerRequest('POST', `/containers/${encodeURIComponent(id)}/restart`, {})
  return r.container as ContainerState
}

/** 改名：1–40 字，去掉首尾空白；重名回 container_name_taken。 */
export async function renameContainer(id: string, name: string): Promise<ContainerState> {
  const r = await containerRequest('PATCH', `/containers/${encodeURIComponent(id)}`, { name })
  return r.container as ContainerState
}

export async function restoreContainer(id: string): Promise<ContainerState> {
  const r = await containerRequest('POST', `/containers/${encodeURIComponent(id)}/restore`, {})
  return r.container as ContainerState
}

// ── 码 → 用户语言的一句话 ──────────────────────────────────────────────
const CODE_KEYS = new Set([
  'container_not_stopped', 'container_quota_exceeded', 'ops_switch_pending', 'container_busy', 'container_key_missing', 'container_key_revoked', 'container_channel_unavailable',
  'container_lost', 'container_save_failed', 'container_phone_required', 'container_account_unavailable', 'run_output_deleted', 'ops_not_eligible', 'feature_unavailable',
  'container_archived', 'container_channel_unsupported', 'container_name_taken',
])
// 码和状态文案共用的：状态里已经有话的几个码。
const SHARED_WITH_STATE: Record<string, MessageKey> = {
  start_failed: 'ctr.state.start_failed',
  container_start_failed: 'ctr.state.start_failed',
  out_of_stock: 'ctr.state.out_of_stock',
  container_out_of_stock: 'ctr.state.out_of_stock',
  // 用容器开对话被拒时 relay 回的码：这几个以前落到兜底的「容器出了点问题」。
  request_unavailable: 'ctr.error.startUnavailable',
  quota_unavailable: 'ctr.error.quotaUnavailable',
  not_found: 'ctr.error.notFound',
  invalid_arguments: 'ctr.error.invalidArguments',
  invalid_request_id: 'ctr.error.invalidRequestId',
}

/** 码 → 一句话；{name}、{time}、{date} 由 params 填，没给就把这一小段拿掉，不让占位符漏出来。认不得的码走兜底。 */
export function containerCodeText(code: string | undefined | null, params: Record<string, string | number> = {}): string {
  if (!code) return t('ctr.error.unknown')
  if (code === 'network') return t('ctr.error.network')
  const key = containerApprovalHook()?.messageKey(code) ?? SHARED_WITH_STATE[code] ?? (CODE_KEYS.has(code) && code in messages.zh ? (code as MessageKey) : undefined)
  if (!key) return t('ctr.error.unknown')
  const text = t(key, params)
  return /\{[a-zA-Z]+\}/.test(text) ? t('ctr.error.unknown') : text
}
export function containerErrorText(e: unknown, params: Record<string, string | number> = {}): string {
  return containerCodeText(e instanceof ContainerError ? e.code : '', params)
}

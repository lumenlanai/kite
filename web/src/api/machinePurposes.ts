// 电脑用途与「这台电脑上还没结束的会话」的 REST 客户端。
//
// 服务端只回码不回文案（它没有账号语言这个概念），本文件把码翻成人话，且必须有兜底：
// 漏一个没见过的码，用户看到的就是 `purpose_preset_locked` 这种东西。
// 🔴 路径不带 `/v1`：`config.apiBase` 本身就是 relay 的 v1 基址（见 apiPaths.test.ts）。
import { config } from './config'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { MachinePurpose, UpgradeBlocker } from '../wire/view'
import * as mock from './machinePurposesMock'

/** 账号下的一个用途，带正在用它的电脑（删除前、统计用）。 */
export interface PurposeRow extends MachinePurpose {
  machineIds: string[]
}

export interface DeletePreview {
  purpose: MachinePurpose
  /** 会一并去掉这个用途的电脑。 */
  affectedMachines: { id: string; name: string }[]
  /** 删掉之后会开始接派活的电脑（它们的「不派活」只来自这个用途）。 */
  becomesDispatchable: { id: string; name: string }[]
  ticket: string
}

/** 一台电脑上没结束的会话清单（GET /machines/:id/unfinished）。 */
export interface UnfinishedList {
  machineId: string
  online: boolean
  /** false = 这台的接入程序还没报清单：updateBlockers 为空不代表没有，调用方别显示 0。 */
  blockersKnown: boolean
  updateBlockers: Array<UpgradeBlocker & { session?: UnfinishedSession }>
  sessions: UnfinishedSession[]
}
export interface UnfinishedSession {
  sessionId: string
  title?: string
  agent: string
  model?: string
  effort?: string
  startedAt: string
  running: boolean
  action?: { id: string; codename?: string }
  /** 点一行能不能跳到这个会话的页面。 */
  navigable: boolean
  blocksUpdate: boolean
  blockReason?: UpgradeBlocker['reason']
  /** 正在工作 / 空闲（更新只等正在工作的；旧版服务端不带，调用方当「不知道」处理）。 */
  activity?: 'working' | 'idle'
  workingReason?: 'turn' | 'awaiting_input' | 'recent_io' | 'shell' | 'starting'
  /** 更新后接回 / 不会自动恢复，及原因码。 */
  afterUpdate?: 'auto_resume' | 'continue_later' | 'not_resumed'
  notResumedReason?: 'shell' | 'agent_cannot_continue' | 'action_role'
}

const CODE_KEYS: Record<string, MessageKey> = {
  purpose_name_taken: 'pur.err.nameTaken',
  invalid_name: 'pur.err.invalidName',
  purpose_preset_locked: 'pur.err.presetLock',
  purpose_not_found: 'pur.err.notFound',
  preview_stale: 'pur.err.stale',
  purpose_unavailable: 'pur.err.unavailable',
  machine_not_found: 'pur.err.machineGone',
  not_owner: 'pur.err.notOwner',
}

/** 把服务端的码翻成人话；没见过的码回落到一句通用的，绝不把码本身漏到界面上。 */
function purposeErrorMessage(code: string): string {
  const key = CODE_KEYS[code]
  return key ? t(key) : t('pur.err.generic')
}

export class PurposeApiError extends Error {
  constructor(
    readonly code: string,
    readonly status: number,
  ) {
    super(purposeErrorMessage(code))
  }
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

async function failure(resp: Response): Promise<PurposeApiError> {
  let code = ''
  try {
    const body = (await resp.json()) as { code?: string; error?: string | { code?: string } }
    code = body?.code || (typeof body?.error === 'string' ? body.error : body?.error?.code) || ''
  } catch {
    /* 非 JSON 响应：走通用兜底 */
  }
  return new PurposeApiError(code, resp.status)
}

async function call<T>(path: string, init: RequestInit = {}): Promise<T> {
  const resp = await fetch(`${config.apiBase}${path}`, { ...init, headers: { ...(await authHeaders()), ...init.headers } })
  if (!resp.ok) throw await failure(resp)
  return (await resp.json()) as T
}

const useMock = () => import.meta.env.DEV && config.mock

export async function listPurposes(): Promise<PurposeRow[]> {
  if (useMock()) return mock.listPurposes()
  const body = await call<{ purposes?: PurposeRow[] }>('/machine-purposes')
  return (body.purposes ?? []).map((p) => ({ ...p, machineIds: p.machineIds ?? [] }))
}

export async function createPurpose(name: string, noDispatch = false): Promise<MachinePurpose> {
  if (useMock()) return mock.createPurpose(name, noDispatch)
  const body = await call<{ purpose: MachinePurpose }>('/machine-purposes', { method: 'POST', body: JSON.stringify({ name, noDispatch }) })
  return body.purpose
}

export async function patchPurpose(id: string, patch: { name?: string; noDispatch?: boolean }): Promise<MachinePurpose> {
  if (useMock()) return mock.patchPurpose(id, patch)
  const body = await call<{ purpose: MachinePurpose }>(`/machine-purposes/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(patch) })
  return body.purpose
}

export async function previewDeletePurpose(id: string): Promise<DeletePreview> {
  if (useMock()) return mock.previewDeletePurpose(id)
  return call<DeletePreview>(`/machine-purposes/${encodeURIComponent(id)}/delete-preview`)
}

/** 凭预览给的票删除；已经删掉的再确认一次同样成功。 */
export async function deletePurpose(id: string, ticket: string): Promise<void> {
  if (useMock()) return mock.deletePurpose(id, ticket)
  await call<{ deleted: boolean }>(`/machine-purposes/${encodeURIComponent(id)}?ticket=${encodeURIComponent(ticket)}`, { method: 'DELETE' })
}

/** 整组替换一台电脑的用途（幂等）。 */
export async function setMachinePurposes(machineId: string, purposeIds: string[]): Promise<void> {
  if (useMock()) return mock.setMachinePurposes(machineId, purposeIds)
  await call(`/machines/${encodeURIComponent(machineId)}/purposes`, { method: 'PUT', body: JSON.stringify({ purposeIds }) }) // retired-path-ok: 后端接口路径（internal/relay/api.go），不是页面
}

export async function listUnfinished(machineId: string): Promise<UnfinishedList> {
  if (useMock()) return mock.listUnfinished(machineId)
  const body = await call<UnfinishedList>(`/machines/${encodeURIComponent(machineId)}/unfinished`) // retired-path-ok: 后端接口路径（internal/relay/api.go），不是页面
  return { ...body, updateBlockers: body.updateBlockers ?? [], sessions: body.sessions ?? [] }
}


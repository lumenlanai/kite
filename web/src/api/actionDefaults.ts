// 账号的「新行动默认设置」：新开的行动第一次启动时按它设好审批方式与同时几路。
// 只有你本人在网页上能把默认改成「不逐个问」；智能体只能读、直接调低同时几路或改回逐个问，放宽要发起申请等你在「等你决定」里点头。
// relay 只回码不回文案：错误按码查文案，认不出的落到兜底句。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { locale } from '../i18n'
import { actionGrantMessages } from '../i18n/actionGrant'
import { TaskApiError } from './tasks'
import { mockActionDefaults } from './actionDefaultsMock'

export type ActionApprovalMode = 'ask' | 'auto'

/** revision=0 表示从没设过（逐个问、10 路）。 */
export interface ActionDefaultsView {
  revision: number
  approvalMode: ActionApprovalMode
  maxConcurrent: number
  updatedAt?: string
}

export interface ActionDefaultsChange {
  expectedRevision: number
  approvalMode?: ActionApprovalMode
  maxConcurrent?: number
}

async function request(method: 'GET' | 'PUT', body?: ActionDefaultsChange): Promise<ActionDefaultsView> {
  if (import.meta.env.DEV && config.mock) return mockActionDefaults.request(method, body)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/action-defaults`, {
      method,
      cache: 'no-store',
      headers: { Authorization: `Bearer ${token}`, ...(body ? { 'Content-Type': 'application/json' } : {}) },
      ...(body ? { body: JSON.stringify(body) } : {}),
    })
  } catch {
    throw new TaskApiError('network', 0)
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { error?: unknown }
    throw new TaskApiError(typeof data.error === 'string' ? data.error : `http_${resp.status}`, resp.status)
  }
  return (await resp.json()) as ActionDefaultsView
}

export function getActionDefaults(): Promise<ActionDefaultsView> {
  return request('GET')
}

/** 改默认；读到之后别处改过回 defaults_conflict（不覆盖）。 */
export function setActionDefaults(change: ActionDefaultsChange): Promise<ActionDefaultsView> {
  return request('PUT', change)
}

export function actionDefaultsErrorText(error: unknown): string {
  const words = actionGrantMessages[locale.value]
  const code = error instanceof TaskApiError ? error.code : ''
  if (code === 'defaults_conflict') return words.dfConflict
  return words.failed
}

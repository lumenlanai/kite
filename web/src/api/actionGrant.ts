// 行动的「审批方式」：主对话开新成员前要不要先问你。它不带数字，
// 「同时最多几路」是另一个设置（见 actionConcurrency.ts）。relay 只回码不回文案：错误按码查文案，认不出的落到兜底句。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { locale } from '../i18n'
import { actionGrantMessages } from '../i18n/actionGrant'
import { TaskApiError } from './tasks'
import { mockActionGrant } from './actionGrantMock'

/** 「不逐个问」的视图（只含用户需要看的：机器、范围；到期恒为行动结束）。maxMembers / used / remaining 是旧字段（上限、在跑数、剩余），页面不再读。 */
export interface ActionGrantView {
  id: string
  maxMembers?: number
  used?: number
  remaining?: number
  /** true = 机器留空签的票：派发时按「本账号自有的机器」判断，之后接入的也算；此时 machines 是此刻自有的机器，供核对。 */
  machinesAll?: boolean
  machines: { id: string; name: string; online: boolean }[]
  agents: string[]
  tiers: string[]
  createdAt: string
}

/** 设成「不逐个问」时的范围；什么都不写 = 你自己的所有电脑（之后接入的也算）、智能体与任务类型不限。 */
export type ActionGrantRequest = Record<string, never>

async function request(taskId: string, method: 'GET' | 'PUT' | 'DELETE', body?: ActionGrantRequest): Promise<ActionGrantView | null> {
  if (import.meta.env.DEV && config.mock) return mockActionGrant.request(taskId, method, body)
  const token = await accessToken()
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}/tasks/${encodeURIComponent(taskId)}/dispatch-grant`, {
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
  const data = (await resp.json()) as { grant?: ActionGrantView | null }
  return data.grant ?? null
}

/** 这条行动当前有效的授权；没有就是 null。 */
export function getActionGrant(taskId: string): Promise<ActionGrantView | null> {
  return request(taskId, 'GET')
}

/** 给这条行动授权（覆盖旧的）。 */
export async function grantActionDispatch(taskId: string, req: ActionGrantRequest): Promise<ActionGrantView> {
  const grant = await request(taskId, 'PUT', req)
  if (!grant) throw new TaskApiError('request_unavailable', 0)
  return grant
}

/** 收回授权，立即生效；没有授权也算成功。 */
export async function revokeActionGrant(taskId: string): Promise<void> {
  await request(taskId, 'DELETE')
}

/** 失败码 → 一句人话。 */
export function actionGrantErrorText(error: unknown): string {
  const words = actionGrantMessages[locale.value]
  const code = error instanceof TaskApiError ? error.code : ''
  if (code === 'action_ended') return words.actionEnded
  return words.failed
}

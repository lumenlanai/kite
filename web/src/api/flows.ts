// 发布与验收环境的 REST 客户端：答复一张卡、读一次运行、处理停下的运行、允许智能体自己开始。
// relay 只回码，给人看的话由 flowErrorText 按码查。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import type { FlowAction, FlowDetail, FlowErrorResponse, FlowGrant, FlowGrantList, FlowGrantRequest, FlowRun } from '../wire/flows'
import { config } from './config'
import { FLOW_ERRORS } from './flowErrors'
import { guardedFetch } from './opPassword'

export class FlowApiError extends Error {
  constructor(readonly code: string, readonly detail: Partial<FlowErrorResponse> = {}) {
    super(code)
    this.name = 'FlowApiError'
  }
}

export function flowErrorText(e: unknown): string {
  return t((e instanceof FlowApiError && FLOW_ERRORS[e.code]) || 'flow.card.failed')
}

async function call<T>(method: 'GET' | 'POST' | 'DELETE', path: string, body?: unknown): Promise<T> {
  const send = async () => fetch(`${config.apiBase}${path}`, {
    method,
    headers: { Authorization: `Bearer ${await accessToken()}`, 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
    cache: 'no-store',
  })
  const resp = await guardedFetch(send)
  const data = (await resp.json().catch(() => ({}))) as T & Partial<FlowErrorResponse>
  if (!resp.ok) throw new FlowApiError(data.code ?? '', data)
  return data
}

const runPath = (runId: string) => `/flow-runs/${encodeURIComponent(runId)}`

export const flowsApi = {
  run: (runId: string, plan = false) => call<FlowRun>('GET', `${runPath(runId)}${plan ? '?plan=1' : ''}`),
  decide: (runId: string, planDigest: string, approve: boolean) => call<FlowRun>('POST', `${runPath(runId)}/decide`, { planDigest, approve }),
  control: (runId: string, action: FlowAction, expectedRev: number) => call<FlowRun>('POST', `${runPath(runId)}/control`, { action, expectedRev }),
  flow: (flowId: string, version: number) => call<FlowDetail>('GET', `/flows/${encodeURIComponent(flowId)}?version=${version}`),
  grants: (flowId: string) => call<FlowGrantList>('GET', `/flow-grants?flowId=${encodeURIComponent(flowId)}`),
  /** 要操作密码；用户取消时抛 OpPwCancelledError。 */
  grant: (req: FlowGrantRequest) => call<FlowGrant>('POST', '/flow-grants', req),
  revoke: (grantId: string) => call<FlowGrant>('DELETE', `/flow-grants?grantId=${encodeURIComponent(grantId)}`),
}

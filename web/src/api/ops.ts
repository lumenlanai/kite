// 「运维」的 REST 客户端（类型见 wire/events.ts 的 Ops*）：
//   GET    /v1/ops/catalog                                  目录（可连接的服务，只有名称、简介和来源）
//   GET    /v1/ops/catalog/:id                              其中一项的完整资料（换凭据时带 serviceId）
//   GET    /v1/ops/overview                                 各连接 + 健康 + 费用 / 资源（首页）
//   GET    /v1/ops/connections/:serviceId/resources         资源分页（kind / cursor）
//   GET    /v1/ops/calls                                    调用记录分页（serviceId / member / sessionId / actionId / cursor）
//   POST   /v1/ops/connections · POST /:id/test             连接一家服务 · 试连（云版先不带凭据建「待绑定」的连接，再 :activate）
//   POST   /v1/ops/connections/:id:activate · DELETE /:id   凭据绑好后启用 · 弹框取消时删掉没启用的
//   PATCH  /v1/ops/connections/:id/policy                    改「允许智能体做什么」（立即生效；团队成员只读）
//   POST   /v1/ops/calls · /:id/confirm · /:id/reject       网页发起调用 · 确认 · 拒绝（只执行一次）
//   GET    /v1/servers/:id/release-preview · POST /v1/servers/:id/release · POST /v1/servers/:id/keep-waiting
// relay 只回码不回文案：这里只往外抛 OpsApiError(code)，给人看的话由 opsErrorText 按码查，认不得的码走兜底。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { PLUGIN_ERRORS } from './pluginErrors'
import { t, type MessageKey } from '../i18n'
import type { OpsCallView, OpsCallsPage, OpsCatalogEntry, OpsCatalogItem, OpsConnection, OpsOverview, OpsPolicy, OpsReleasePreview, OpsResources, OpsWriteMode } from '../wire/events'
import { newKey } from '../util/idempotencyKey'
import { config } from './config'

export class OpsApiError extends Error {
  constructor(
    public code: string,
    public status = 0,
    public vendorCode = '',
    /** 409 / 410 时服务端附带的现状（已处理过的调用），界面原位翻面用。 */
    public call: OpsCallView | null = null,
    public field = '',
    /** 要你去保管应用处理时，差的是哪一步（sync / escrow / approval / ai_access / connect）。 */
    public reason = '',
  ) {
    super(code)
    this.name = 'OpsApiError'
  }
}

const BY_CODE: Record<string, MessageKey> = {
  ops_preview_stale: 'ops.err.previewStale',
  plugin_preview_stale: 'plugins.err.previewStale',
  ops_policy_stale: 'ops.err.policyStale',
  ops_not_allowed: 'ops.err.notAllowed',
  ops_policy_invalid: 'ops.err.policyInvalid',
  ops_policy_forbidden: 'ops.err.policyForbidden',
  ops_call_expired: 'ops.err.expired',
  ops_call_settled: 'ops.err.settled',
  ops_call_withdrawn: 'ops.err.withdrawn',
  mcp_input_invalid: 'ops.err.inputInvalid',
  ops_not_approver: 'ops.err.notApprover',
  ops_pending_limit: 'ops.err.pendingLimit',
  ops_permission_denied: 'ops.err.permissionDenied',
  ops_upstream_rejected: 'ops.err.upstreamRejected',
  ops_outcome_unknown: 'ops.err.outcomeUnknown',
  connect_outcome_unknown: 'ops.err.mayHaveRun',
  mcp_upstream_timeout: 'ops.err.timeout',
  mcp_upstream_unreachable: 'ops.err.unreachable',
  ...PLUGIN_ERRORS,
  ops_needs_presence: 'ops.err.needsPresence',
  ops_needs_you: 'ops.err.needsPresence',
  ops_credential_unusable: 'ops.add.credentialUnusableNote',
  mcp_name_conflict: 'ops.err.nameConflict',
  ops_already_connected: 'ops.err.alreadyConnected',
  web_entry_restricted: 'error.webEntryRestricted',
  mcp_vault_unreachable: 'ops.err.vaultUnreachable',
  mcp_credential_gone: 'ops.err.credentialGone',
  server_quote_expired: 'ops.err.quoteExpired',
  server_insufficient_balance: 'ops.err.insufficientBalance',
  server_sold_out: 'ops.err.soldOut',
  server_quota_exceeded: 'ops.err.quotaExceeded',
  server_release_blocked: 'ops.err.releaseBlocked',
  server_release_unknown: 'ops.err.releaseUnknown',
}

/** 算不准费用而没开机：询价、创建等也会回这个码，只有开机才说「没有发起开机」。 */
export const startUnpriced = (code: string | undefined, tool: string) => code === 'server_billing_unknown' && /(?:^|_)(?<!preview_)start_server$/.test(tool)

/** 错误码 → 用户语言的一句话；认不得的码、非本模块的错误一律走兜底。 */
export function opsErrorText(e: unknown, name = '', tool = ''): string {
  if (e instanceof OpsApiError && startUnpriced(e.code, tool)) return t('ops.err.startBillingUnknown')
  if (e instanceof OpsApiError && e.code === 'ops_upstream_rejected' && e.vendorCode) return t('ops.err.upstreamRejectedWhy', { why: e.vendorCode })
  const key = e instanceof OpsApiError ? BY_CODE[e.code] : undefined
  return t(key ?? 'ops.err.generic', { vault: t('ops.vault'), name })
}

async function call<T>(method: 'GET' | 'POST' | 'PATCH' | 'DELETE', path: string, body?: unknown): Promise<T> {
  // 开发环境的示例页（地址带 opsDemo=1）：不走网络，用内置的示例数据。
  if (import.meta.env.DEV && config.mock) {
    const demo = await import('./opsMock')
    if (demo.opsDemoOn() || demo.isMockAutomationCallPath(path)) return demo.mockOps(method, path, body) as T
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
    throw new OpsApiError('network')
  }
  if (resp.status === 204) return undefined as T
  const bodyJSON: unknown = await resp.json().catch(() => {
    throw new OpsApiError('ops_outcome_unknown', resp.status)
  })
  if (resp.ok) return bodyJSON as T
  const data = bodyJSON as {
    error?: unknown
    code?: unknown
    vendorCode?: unknown
    field?: unknown
    detail?: { vendorCode?: unknown; field?: unknown; reason?: unknown }
    call?: OpsCallView
    result?: { call?: OpsCallView }
  } | null
  const code = typeof data?.code === 'string' ? data.code : typeof data?.error === 'string' ? data.error : ''
  const vendor = typeof data?.vendorCode === 'string' ? data.vendorCode : typeof data?.detail?.vendorCode === 'string' ? data.detail.vendorCode : ''
  const field = typeof data?.field === 'string' ? data.field : typeof data?.detail?.field === 'string' ? data.detail.field : ''
  const outcome = data?.call ?? data?.result?.call
  const reason = typeof data?.detail?.reason === 'string' ? data.detail.reason : ''
  throw new OpsApiError(code || `http_${resp.status}`, resp.status, vendor, outcome?.callId ? outcome : null, field, reason)
}

const enc = encodeURIComponent
const qs = (q: Record<string, string | undefined>) => {
  const p = new URLSearchParams()
  for (const [k, v] of Object.entries(q)) if (v) p.set(k, v)
  const s = p.toString()
  return s ? `?${s}` : ''
}

export interface OpsConnectInput {
  catalogId: string
  scope: 'user' | 'team' | 'org'
  scopeId?: string
  /** 个人版 / 团队版：直接填的凭据字段（云版不带，走 begin → activate）。 */
  fields?: Record<string, string>
  /** 兼容旧服务端的写入方式；新服务端以 policy 为准。 */
  writeMode: OpsWriteMode
  policy?: OpsPolicy
  egressMachineId?: string
  idempotencyKey: string
  replaceServiceId?: string
  /** 新连接带回看过的那一份；换凭据不带。 */
  version?: string
  previewHash?: string
}
export interface OpsBegun { serviceId: string; serverTargetId?: string; policy?: OpsPolicy }
export interface OpsCallInput { serviceId: string; tool: string; arguments: Record<string, unknown>; idempotencyKey: string }
export interface OpsCallResult { status: 'done' | 'needs_confirmation'; call: OpsCallView; result?: unknown }
export interface OpsCallsQuery { serviceId?: string; member?: string; sessionId?: string; actionId?: string; since?: string; cursor?: string }

export const opsApi = {
  /** 可以连接的服务；refresh：点「再试一次」时先重新读一次目录。 */
  async catalog(refresh?: boolean): Promise<OpsCatalogItem[]> {
    return (await call<{ entries?: OpsCatalogItem[] }>('GET', `/ops/catalog${qs({ refresh: refresh ? '1' : undefined })}`)).entries ?? []
  },
  /** 一项服务的完整资料。换凭据时带那条连接的编号，按已装的那一份给。 */
  service(id: string, opts: { serviceId?: string; refresh?: boolean } = {}): Promise<OpsCatalogEntry> {
    return call('GET', `/ops/catalog/${enc(id)}${qs({ serviceId: opts.serviceId, refresh: opts.refresh ? '1' : undefined })}`)
  },
  /** probe: false 只列出连接，不向任何一家询问；serviceId 只问这一家。 */
  async overview(opts: { scope?: string; serviceId?: string; refresh?: boolean; probe?: boolean } = {}): Promise<OpsConnection[]> {
    const data = await call<OpsOverview>('GET', `/ops/overview${qs({ scope: opts.scope, serviceId: opts.serviceId, refresh: opts.refresh ? '1' : undefined, probe: opts.probe === false ? 'false' : undefined })}`)
    return data.connections ?? []
  },
  resources(serviceId: string, q: { kind?: string; cursor?: string } = {}): Promise<OpsResources> {
    return call('GET', `/ops/connections/${enc(serviceId)}/resources${qs(q)}`)
  },
  async calls(q: OpsCallsQuery = {}): Promise<OpsCallsPage> {
    const data = await call<Partial<OpsCallsPage>>('GET', `/ops/calls${qs({ ...q })}`)
    return { calls: data.calls ?? [], next: data.next }
  },
  connect(input: OpsConnectInput): Promise<OpsConnection> {
    return call('POST', '/ops/connections', input)
  },
  /** 云版第一步：不带凭据建一条「待绑定」的连接，拿到服务号给保管应用建绑定用；云服务器类还会拿到登录密钥对的持钥目标号。 */
  begin(input: Omit<OpsConnectInput, 'fields'>): Promise<OpsBegun> {
    return call('POST', '/ops/connections', input)
  },
  /** 云版第三步：绑定（和云服务器的登录密钥对）准备好后启用这条连接。 */
  activate(serviceId: string, input: { keytailBindingId: string; serverPublicKey?: string; replaceCredential?: boolean }): Promise<OpsConnection> {
    return call('POST', `/ops/connections/${enc(serviceId)}:activate`, input)
  },
  /** 弹框取消：只删还没启用的连接（已启用的服务端会拒绝）。 */
  discard(serviceId: string): Promise<void> {
    return call('DELETE', `/ops/connections/${enc(serviceId)}`)
  },
  /** 改「允许智能体做什么」：只影响之后的调用，已经在「等你决定」里的不变。 */
  setPolicy(serviceId: string, policy: OpsPolicy): Promise<OpsConnection> {
    return call('PATCH', `/ops/connections/${enc(serviceId)}/policy`, { policy, idempotencyKey: newKey() })
  },
  test(serviceId: string): Promise<OpsConnection> {
    return call('POST', `/ops/connections/${enc(serviceId)}/test`, {})
  },
  callTool(input: OpsCallInput): Promise<OpsCallResult> {
    return call('POST', '/ops/calls', input)
  },
  confirm(callId: string, previewHash: string): Promise<{ call: OpsCallView; result?: unknown }> {
    return call('POST', `/ops/calls/${enc(callId)}/confirm`, { previewHash })
  },
  reject(callId: string): Promise<OpsCallView> {
    return call('POST', `/ops/calls/${enc(callId)}/reject`, {})
  },
  // deleteDisks 只在可以选择系统盘去留时带（阿里云）；清单与预览哈希按这个选择算。
  releasePreview(serverId: string, deleteDisks?: boolean): Promise<OpsReleasePreview> {
    const q = deleteDisks === undefined ? '' : `?deleteDisks=${deleteDisks}`
    return call('GET', `/servers/${enc(serverId)}/release-preview${q}`)
  },
  release(serverId: string, input: { previewHash: string; deleteDisks?: boolean; idempotencyKey: string }): Promise<void> {
    return call('POST', `/servers/${enc(serverId)}/release`, input)
  },
  keepWaiting(serverId: string): Promise<void> {
    return call('POST', `/servers/${enc(serverId)}/keep-waiting`, {})
  },
}

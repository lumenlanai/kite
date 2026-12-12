// 「MCP 服务」「Skill」的 REST 客户端（类型见 mcpServices.ts，开发期示例数据见 mcpServicesMock.ts）。
//   GET    /v1/mcp/effective                       对我生效的服务与 Skill
//   GET    /v1/mcp/services?scope=&scopeId=        我可管理的服务
//   POST   /v1/mcp/services                        登记（先 confirm=false 检查，再 confirm=true 保存）
//   PATCH  /v1/mcp/services/:id · DELETE · POST /refresh
//   GET/DELETE /v1/mcp/services/:id/binding · POST /binding/token · POST /binding/start
//   POST   /v1/mcp/oauth/complete                  网页登录授权回调
//   GET    /v1/mcp/egress-machines · GET /v1/mcp/credentials     可选的出站电脑 / 保险箱里的凭据
//   GET/PUT /v1/mcp/limits                         调用上限（只部署管理员）
//   GET/POST/PATCH/DELETE /v1/skills[/:id]
// relay 只回码不回文案：这里只往外抛 McpApiError(code, field)，给人看的话由 mcpErrorText 按码查，认不得的码走兜底。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { locale, t, type MessageKey } from '../i18n'
import { formatDate } from '../util/datetime'
import type {
  MCPBindingStart,
  MCPBindingView,
  MCPCertProblem,
  MCPCredentialChoice,
  MCPEffectiveView,
  MCPEgressMachine,
  MCPErrorResponse,
  MCPLimitsView,
  MCPLimitValues,
  MCPOAuthInput,
  MCPServiceCheckResponse,
  MCPServiceInput,
  MCPServicePatch,
  MCPServiceView,
  OpsCredentialCountsReply,
  SkillDetail,
  SkillInput,
  SkillPatch,
} from './mcpServices'
import type { MCPSource } from '../wire/events'

/** 检查失败时服务端附带的诊断字段（与 MCPErrorResponse 同名同义）。 */
interface McpErrorDetail {
  cert?: MCPCertProblem
  suggestedAuthKind?: string
  chosenAuthKind?: string
  allowedScopes?: string[]
  target?: string
  guidance?: string
}

export class McpApiError extends Error {
  cert?: MCPCertProblem
  suggestedAuthKind = ''
  chosenAuthKind = ''
  allowedScopes: string[] = []
  target = ''
  guidance = ''
  constructor(
    public code: string,
    public status = 0,
    public field = '',
    public conflictScope?: MCPSource,
    public machineState = '',
    public limit = 0,
    detail: McpErrorDetail = {},
  ) {
    super(code)
    this.name = 'McpApiError'
    this.cert = detail.cert
    this.suggestedAuthKind = detail.suggestedAuthKind ?? ''
    this.chosenAuthKind = detail.chosenAuthKind ?? ''
    this.allowedScopes = detail.allowedScopes ?? []
    this.target = detail.target ?? ''
    this.guidance = detail.guidance ?? ''
  }
}

const BY_CODE: Record<string, MessageKey> = {
  mcp_endpoint_denied: 'mcp.err.endpoint_denied',
  mcp_endpoint_not_allowed: 'mcp.err.endpoint_not_allowed',
  mcp_endpoint_unreachable: 'mcp.err.endpoint_unreachable',
  mcp_endpoint_not_mcp: 'mcp.err.endpoint_not_mcp',
  mcp_name_taken: 'mcp.err.name_taken',
  skill_name_taken: 'skl.err.name_taken',
  skill_body_too_large: 'skl.err.too_large',
  mcp_input_invalid: 'mcp.err.invalid',
  mcp_vault_unavailable: 'mcp.err.vault',
  mcp_access_revoked: 'mcp.err.revoked',
  mcp_scope_forbidden: 'mcp.err.forbidden',
  mcp_service_not_found: 'mcp.err.notFound',
  mcp_auth_url_invalid: 'mcp.err.authUrl',
  mcp_catalog_needs_binding: 'mcp.err.catalog',
  mcp_binding_invalid: 'mcp.bind.tokenRejected',
  mcp_oauth_flow_expired: 'mcp.cb.expired',
  mcp_oauth_flow_mismatch: 'mcp.cb.mismatch',
  mcp_machine_unavailable: 'mcp.err.machine_unavailable',
  mcp_machine_egress_denied: 'mcp.err.machine_egress_denied',
  mcp_machine_not_owned: 'mcp.err.machine_not_owned',
  mcp_machine_shared_plaintext: 'mcp.err.machine_shared',
  mcp_endpoint_cert_untrusted: 'mcp.err.cert.unknown',
  mcp_auth_kind_unsupported: 'mcp.err.auth_unsupported',
  mcp_auth_kind_required: 'mcp.err.auth_required',
  mcp_trust_cert_private_key: 'mcp.err.trust_key',
  mcp_credential_not_found: 'mcp.err.credential_not_found',
  mcp_limits_stale: 'mcp.limits.stale',
}

/** 这几个层名要和部署的层级一一对应（org / team / user）；认不得的层名原样不显示。 */
const layerName = (k: string) => (k === 'org' || k === 'team' || k === 'user' ? t(`mcp.layer.${k}` as 'mcp.layer.org') : '')
const joinNames = (xs: string[]) => xs.join(locale.value === 'zh' ? '、' : ', ')
export const mcpLayersText = (scopes: readonly string[]) => joinNames(scopes.map(layerName).filter(Boolean))
const authName = (k: string) => (k === 'none' || k === 'token' || k === 'oauth' ? t(`mcp.dlg.auth.${k}` as 'mcp.dlg.auth.none') : k)

/** 说明文案需要、但错误本身给不出的上下文（来自登记弹框）。 */
interface McpErrorContext {
  /** 服务端没给 allowedScopes 时的回退（部署允许登记内网服务的层级）。 */
  scopeFallback?: readonly string[]
  /** 本人归属选项里、排在最前的允许层的名字；没有就是 undefined（改成请管理员登记的句式）。 */
  firstOwner?: string
  /** 登记在个人层：登录方式的提示不说「每位成员」。 */
  personal?: boolean
}

/** 错误码（加诊断字段）→ 用户语言的一句话；认不得的码、非本模块的错误一律走兜底。 */
export function mcpErrorText(e: unknown, ctx: McpErrorContext = {}): string {
  if (!(e instanceof McpApiError)) return t('mcp.err.generic')
  if (e.code === 'mcp_machine_unavailable' && e.machineState === 'egress_off') return t('mcp.err.machine_egress_off')
  if (e.code === 'mcp_service_limit') return t('mcp.limit.reached', { max: e.limit })
  if (e.code === 'mcp_endpoint_cert_untrusted' && e.cert) {
    const c = e.cert
    if (c.problem === 'name_mismatch') return c.names?.length ? t('mcp.err.cert.name_mismatch', { names: joinNames(c.names) }) : t('mcp.err.cert.name_missing')
    if (c.problem === 'expired') return t('mcp.err.cert.expired', { date: formatDate(c.notAfter) })
    return t(c.problem === 'self_signed' ? 'mcp.err.cert.self_signed' : 'mcp.err.cert.issuer_unknown')
  }
  if (e.code === 'mcp_endpoint_private_scope') {
    const scopes = e.allowedScopes.length ? e.allowedScopes : [...(ctx.scopeFallback ?? [])]
    const layers = mcpLayersText(scopes)
    if (!layers) return t('mcp.err.private_scope_plain')
    return ctx.firstOwner ? t('mcp.err.private_scope', { layers, first: ctx.firstOwner }) : t('mcp.err.private_scope_ask', { layers })
  }
  if (e.code === 'mcp_endpoint_not_allowed') {
    return t(BY_CODE[e.code], { target: e.target, guidance: e.guidance })
  }
  if (e.code === 'mcp_auth_kind_unsupported' && e.suggestedAuthKind) return t('mcp.err.auth_unsupported', { chosen: authName(e.chosenAuthKind), suggested: authName(e.suggestedAuthKind) })
  if (e.code === 'mcp_auth_kind_required') return t(ctx.personal ? 'mcp.err.auth_required_mine' : 'mcp.err.auth_required')
  if (e.code === 'mcp_input_invalid' && e.field.startsWith('auth.trustCerts')) return t('mcp.err.trust_invalid')
  return t(BY_CODE[e.code] ?? 'mcp.err.generic')
}

/** 功能被部署关闭：两块面板整体不出现。 */
export const isFeatureOff = (e: unknown) => e instanceof McpApiError && e.code === 'mcp_feature_off'

const mocked = () => import.meta.env.DEV && config.mock

async function call<T>(method: 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE', path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json', 'Accept-Language': locale.value },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
      signal,
    })
  } catch {
    // 调用方主动取消（切换服务、关弹框）：不是网络问题，单独一个码，调用方直接丢弃。
    throw new McpApiError(signal?.aborted ? 'aborted' : 'network')
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as Partial<MCPErrorResponse> & { error?: unknown; machineState?: unknown; limit?: unknown; target?: unknown; guidance?: unknown }
    const strs = (x: unknown) => (Array.isArray(x) ? x.filter((v): v is string => typeof v === 'string') : [])
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new McpApiError(code || `http_${resp.status}`, resp.status, typeof data.field === 'string' ? data.field : '', data.conflictScope, typeof data.machineState === 'string' ? data.machineState : '', typeof data.limit === 'number' ? data.limit : 0, {
      ...(data.cert && typeof data.cert === 'object' ? { cert: data.cert } : {}),
      suggestedAuthKind: typeof data.suggestedAuthKind === 'string' ? data.suggestedAuthKind : '',
      chosenAuthKind: typeof data.chosenAuthKind === 'string' ? data.chosenAuthKind : '',
      allowedScopes: strs(data.allowedScopes),
      target: typeof data.target === 'string' ? data.target : '',
      guidance: typeof data.guidance === 'string' ? data.guidance : '',
    })
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json().catch(() => ({}))) as T
}

const sid = encodeURIComponent
async function mock() {
  return (await import('./mcpServicesMock')).mockMcp
}

export const mcpApi = {
  async effective(): Promise<MCPEffectiveView> {
    if (mocked()) return (await mock()).effective()
    return call('GET', '/mcp/effective')
  },
  async managed(scope: MCPSource, scopeId = ''): Promise<MCPServiceView[]> {
    if (mocked()) return (await mock()).managed()
    return call('GET', `/mcp/services?${new URLSearchParams({ scope, ...(scopeId ? { scopeId } : {}) })}`)
  },
  async check(input: MCPServiceInput): Promise<MCPServiceCheckResponse> {
    if (mocked()) return (await mock()).check(input)
    return call('POST', '/mcp/services', { ...input, confirm: false })
  },
  async add(input: MCPServiceInput): Promise<MCPServiceView> {
    if (mocked()) return (await mock()).add(input)
    return call('POST', '/mcp/services', { ...input, confirm: true })
  },
  async patch(id: string, patch: MCPServicePatch): Promise<MCPServiceView> {
    if (mocked()) return (await mock()).patch(id, patch)
    return call('PATCH', `/mcp/services/${sid(id)}`, patch)
  },
  async refresh(id: string): Promise<MCPServiceView> {
    if (mocked()) return (await mock()).refresh(id)
    return call('POST', `/mcp/services/${sid(id)}/refresh`, {})
  },
  async remove(id: string): Promise<void> {
    if (mocked()) return (await mock()).remove(id)
    return call('DELETE', `/mcp/services/${sid(id)}`)
  },
  async binding(id: string): Promise<MCPBindingView> {
    if (mocked()) return (await mock()).binding(id)
    return call('GET', `/mcp/services/${sid(id)}/binding`)
  },
  async bindToken(id: string, token: string): Promise<MCPBindingView> {
    if (mocked()) return (await mock()).bindToken(id, token)
    return call('POST', `/mcp/services/${sid(id)}/binding/token`, { token })
  },
  /** 从保险箱选一条凭据绑定：令牌不经过浏览器。 */
  async bindCredential(id: string, credentialRef: string): Promise<MCPBindingView> {
    if (mocked()) return (await mock()).bindCredential(id, credentialRef)
    return call('POST', `/mcp/services/${sid(id)}/binding/token`, { credentialRef })
  },
  async egressMachines(): Promise<MCPEgressMachine[]> {
    if (mocked()) return (await mock()).egressMachines()
    return (await call<{ machines?: MCPEgressMachine[] }>('GET', '/mcp/egress-machines')).machines ?? []
  },
  async credentials(): Promise<MCPCredentialChoice[]> {
    if (mocked()) return (await mock()).credentials()
    return (await call<{ credentials?: MCPCredentialChoice[] }>('GET', '/mcp/credentials')).credentials ?? []
  },
  /**
   * 运维接入：某项服务在密钥保管应用里有几份可直接用的凭据；带 credentialId 时再核对那一份（智能体建议的）。
   * 参数放请求体（不进访问日志）。云鸢没连上保管应用回 ops_vault_not_connected，当前版本不支持回 ops_credentials_unsupported。
   */
  async opsCredentialCounts(catalogId: string, credentialId?: string, signal?: AbortSignal): Promise<OpsCredentialCountsReply> {
    if (mocked()) return (await mock()).opsCredentialCounts(catalogId, credentialId)
    return call('POST', '/ops/credentials', { catalogId, ...(credentialId ? { credentialId } : {}) }, signal)
  },
  async getLimits(): Promise<MCPLimitsView> {
    if (mocked()) return (await mock()).getLimits()
    return call('GET', '/mcp/limits')
  },
  async putLimits(version: number, values: MCPLimitValues): Promise<MCPLimitsView> {
    if (mocked()) return (await mock()).putLimits(version, values)
    return call('PUT', '/mcp/limits', { version, values })
  },
  async bindStart(id: string): Promise<MCPBindingStart> {
    if (mocked()) return (await mock()).bindStart(id)
    return call('POST', `/mcp/services/${sid(id)}/binding/start`, {})
  },
  async oauthComplete(input: MCPOAuthInput): Promise<{ serviceId: string }> {
    if (mocked()) return (await mock()).oauthComplete(input)
    return call('POST', '/mcp/oauth/complete', input)
  },
  async unbind(id: string): Promise<void> {
    if (mocked()) return (await mock()).unbind(id)
    return call('DELETE', `/mcp/services/${sid(id)}/binding`)
  },
  async skill(id: string): Promise<SkillDetail> {
    if (mocked()) return (await mock()).skill(id)
    return call('GET', `/skills/${sid(id)}`)
  },
  async addSkill(input: SkillInput): Promise<SkillDetail> {
    if (mocked()) return (await mock()).addSkill(input)
    return call('POST', '/skills', input)
  },
  async patchSkill(id: string, patch: SkillPatch): Promise<SkillDetail> {
    if (mocked()) return (await mock()).patchSkill(id, patch)
    return call('PATCH', `/skills/${sid(id)}`, patch)
  },
  async removeSkill(id: string): Promise<void> {
    if (mocked()) return (await mock()).removeSkill(id)
    return call('DELETE', `/skills/${sid(id)}`)
  },
}

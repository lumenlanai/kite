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
import { t, type MessageKey } from '../i18n'
import type {
  MCPBindingStart,
  MCPBindingView,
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
  SkillDetail,
  SkillInput,
  SkillPatch,
} from './mcpServices'
import type { MCPSource } from '../wire/events'

export class McpApiError extends Error {
  constructor(
    public code: string,
    public status = 0,
    public field = '',
    public conflictScope?: MCPSource,
    public machineState = '',
    public limit = 0,
  ) {
    super(code)
    this.name = 'McpApiError'
  }
}

const BY_CODE: Record<string, MessageKey> = {
  mcp_endpoint_denied: 'mcp.err.endpoint_denied',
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
  mcp_endpoint_cert_untrusted: 'mcp.err.cert_untrusted',
  mcp_credential_not_found: 'mcp.err.credential_not_found',
  mcp_limits_stale: 'mcp.limits.stale',
}

/** 错误码 → 用户语言的一句话；认不得的码、非本模块的错误一律走兜底。 */
export function mcpErrorText(e: unknown): string {
  if (e instanceof McpApiError && e.code === 'mcp_machine_unavailable' && e.machineState === 'egress_off') return t('mcp.err.machine_egress_off')
  if (e instanceof McpApiError && e.code === 'mcp_service_limit') return t('mcp.limit.reached', { max: e.limit })
  const key = e instanceof McpApiError ? BY_CODE[e.code] : undefined
  return t(key ?? 'mcp.err.generic')
}

/** 功能被部署关闭：两块面板整体不出现。 */
export const isFeatureOff = (e: unknown) => e instanceof McpApiError && e.code === 'mcp_feature_off'

const mocked = () => import.meta.env.DEV && config.mock

async function call<T>(method: 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE', path: string, body?: unknown): Promise<T> {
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
    throw new McpApiError('network')
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as Partial<MCPErrorResponse> & { error?: unknown; machineState?: unknown; limit?: unknown }
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new McpApiError(code || `http_${resp.status}`, resp.status, typeof data.field === 'string' ? data.field : '', data.conflictScope, typeof data.machineState === 'string' ? data.machineState : '', typeof data.limit === 'number' ? data.limit : 0)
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

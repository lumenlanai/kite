import type { MCPChangePreview, MCPSource } from '../wire/events'
import type { PluginMCPErrorFields } from '../wire/plugins'

export type MCPAuthKind = 'none' | 'token' | 'oauth'
export type MCPEntryState = 'enabled' | 'disabled'
export type MCPToolAccess = 'open' | 'grant' | 'blocked'
export type MCPToolMine = 'usable' | 'needs_binding' | 'needs_grant' | 'granted' | 'grant_revoked'
export type MCPServiceAccess = 'available' | 'unbound' | 'pending' | 'authorized' | 'expired' | 'revoked' | 'disabled' | 'shadowed'
export type MCPServiceSetup = 'catalog_needs_binding' | 'client_secret_required' | 'egress_hosts_required'
export type MCPEgressState = 'online' | 'offline' | 'outdated' | 'removed' | 'deployment_off' | 'shared'

export interface MCPToolInput {
  name: string
  access: MCPToolAccess
  readOnly: boolean
  /** 风险档（目录登记的服务才有；没有 = 没标级别，非只读的这类每次先问）。 */
  risk?: 'read' | 'write' | 'cost' | 'delete'
}

export interface MCPServiceInput {
  scope: MCPSource
  scopeId?: string
  name: string
  displayName: string
  endpoint: string
  auth: {
    kind: 'auto' | MCPAuthKind
    tokenHeader?: string
    tokenPrefix?: string
    oauthClientId?: string
    oauthClientSecret?: string
    /** 服务用内部证书时粘贴的证书原文（只对这个服务的地址生效）。 */
    trustCerts?: string
  }
  confirm?: boolean
  tools?: MCPToolInput[]
  /** 从哪台电脑访问；不给 = 经云鸢（只个人层）。 */
  egressMachineId?: string
  /** 本人在第二步确认的其他主机（检查结果 `extraHosts` 的子集）。 */
  egressHosts?: string[]
}

export interface MCPServicePatch {
  displayName?: string
  state?: MCPEntryState
  tools?: MCPToolInput[]
  oauthClientSecret?: string
  /** 空串 = 清除；只在和原值不同时才发送。 */
  trustCerts?: string
  /** `''` = 改回经云鸢访问。 */
  egressMachineId?: string
  egressHosts?: string[]
}

export interface MCPServiceToolView extends MCPToolInput {
  exposedName: string
  title?: string
  description: string
  mine: MCPToolMine
}

export interface MCPBindingView {
  access: MCPServiceAccess
  revokedBy?: string
  revokedAt?: number
}

export interface MCPServiceView extends MCPBindingView {
  id: string
  name: string
  displayName: string
  source: MCPSource
  sourceName: string
  authKind: MCPAuthKind
  state: MCPEntryState
  shadowedBy?: 'org' | 'team'
  manageable: boolean
  /** 从运维目录登记的服务才有；空 = 自定义 MCP 服务。 */
  catalogId?: string
  endpoint?: string
  catalogAt?: number
  /** 服务证书原文；只回给可管理者，https 直连的服务才可能有。 */
  trustCerts?: string
  setup?: MCPServiceSetup
  /** 仅绑定了电脑时出现（个人层条目，只有本人看得到）。 */
  egress?: { machineId: string; machineName: string; state: MCPEgressState; hosts: string[]; pendingHosts?: string[] }
  tools: MCPServiceToolView[]
}

export interface MCPServiceCheck {
  authKind: MCPAuthKind
  tools: MCPToolInput[]
  setup?: MCPServiceSetup
  /** 检查通过后的去向：ready 可直接使用；member_binding 要每位成员先绑定自己的账号。有待完成的设置时不给。 */
  outcome?: 'ready' | 'member_binding'
  /** 经电脑出站时，检查发现还要访问的其他主机（host:port）。 */
  extraHosts?: string[]
}

export interface MCPServiceCheckResponse {
  check: MCPServiceCheck
}

export interface MCPEgressMachine {
  id: string
  name: string
  state: 'online' | 'offline' | 'outdated'
}

/** 运维接入：密钥保管应用里可用于某项服务的凭据数量（没有值、没有原因）：matched 已标为该平台，untagged 没写平台。 */
export interface OpsCredentialCounts {
  matched: number
  untagged: number
}

/** 智能体建议的、或框里选好的那一份凭据：只有编号、名称和适用程度。 */
export interface OpsCredentialRef {
  id: string
  name: string
  fit: 'matched' | 'untagged'
}

/** POST /v1/ops/credentials 的回复：带了 credentialId 时才有 item（查不到、别人的、不适用的统一是 null）。 */
export interface OpsCredentialCountsReply {
  counts: OpsCredentialCounts
  item?: OpsCredentialRef | null
}

export interface MCPBindingStart {
  kind: 'oauth'
  authorizeUrl: string
}

/** 授权方带回来的内容：同意有 code，拒绝或出错有 error。issuerKey 是回调地址最后那一段，自建服务没有。 */
export interface MCPOAuthInput {
  state: string
  code?: string
  error?: string
  iss?: string
  issuerKey?: string
}
/** 只有 done 是连上了；其余：canceled、failed、scope_short、exchanging（同一次授权正在处理）。 */
export interface MCPOAuthResult { serviceId: string; installId?: string; outcome: string }

export interface SkillToolRefView {
  ref: string
  mine: MCPToolMine | 'unknown'
}

export interface SkillView {
  id: string
  name: string
  title: string
  summary: string
  source: MCPSource
  sourceName: string
  state: MCPEntryState
  effect: 'active' | 'disabled' | 'team_off' | 'shadowed'
  shadowedBy?: 'org' | 'team'
  publish?: 'required' | 'optional'
  manageable: boolean
  version: number
  toolRefs: SkillToolRefView[]
}

export interface SkillDetail extends SkillView {
  body: string
}

export interface SkillInput {
  scope: MCPSource
  scopeId?: string
  name: string
  title: string
  summary: string
  body: string
  toolRefs: string[]
}

export interface SkillPatch {
  title?: string
  summary?: string
  body?: string
  toolRefs?: string[]
  state?: MCPEntryState
}

export interface MCPEffectiveView {
  rev: string
  services: MCPServiceView[]
  skills: SkillView[]
  /** 个人层可登记服务数的上限与已用；只在上限大于 0 时给。 */
  limits?: { services?: { used: number; max: number } }
  /** 部署管理员才有：网页据此渲染「调用上限」按钮。 */
  limitsManageable?: true
}

// 调用上限（部署设置，0 = 不限）。与 wire/events.ts 的 MCPLimitValues 同形，核心库网页合入后以那一份为准。
export interface MCPLimitValues {
  maxUserServices: number
  bindingCallsPerMin: number
  userCallsPerMin: number
  userCallsPerDay: number
}
export interface MCPLimitsView {
  version: number
  values: MCPLimitValues
  /** 显示名；没有修改记录时不给。 */
  updatedBy?: string
  updatedAt?: number
  recommended: MCPLimitValues
  /** `milliCores` 是毫核，界面换算成「0.5 核」；读不到内存时不给 `memoryMiB`。 */
  basis: { milliCores: number; cpuFrom: 'quota' | 'host' | 'runtime'; memoryMiB?: number; estimated: true }
  ranges: Record<keyof MCPLimitValues, { min: number; max: number }>
}

// 待决卡片上本版新增的字段（wire/events.ts 的 MCPChangePreview 补齐后，这里的交叉类型自然退化为同一类型）。
export interface MCPChangeLimits {
  version: number
  before: MCPLimitValues
  after: MCPLimitValues
  recommended: MCPLimitValues
}
export type MCPChangeView = MCPChangePreview & {
  limits?: MCPChangeLimits
  egress?: { machine: string; before?: string; plain?: boolean }
  checkAfterConfirm?: boolean
  extraHosts?: string[]
}

/** 服务出示、但不被信任的证书（叶证书）。fingerprint 是 DER 的 SHA-256，形如 "AB:CD:…"；notAfter 是毫秒。 */
export interface MCPCertProblem {
  problem: 'self_signed' | 'issuer_unknown' | 'name_mismatch' | 'expired'
  subject: string
  fingerprint: string
  notAfter: number
  names?: string[]
}

export interface MCPErrorResponse extends PluginMCPErrorFields {
  code: string
  field?: string
  message: string
  conflictScope?: MCPSource
  cert?: MCPCertProblem
  /** 登录方式不符时：服务实际支持的方式 / 实际检查的方式。 */
  suggestedAuthKind?: string
  chosenAuthKind?: string
  /** 私网地址只能登记的层级（org / team / user，有序）。 */
  allowedScopes?: string[]
}

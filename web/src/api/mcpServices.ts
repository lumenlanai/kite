import type { MCPChangePreview, MCPSource } from '../wire/events'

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
  setup?: MCPServiceSetup
  /** 仅绑定了电脑时出现（个人层条目，只有本人看得到）。 */
  egress?: { machineId: string; machineName: string; state: MCPEgressState; hosts: string[]; pendingHosts?: string[] }
  tools: MCPServiceToolView[]
}

export interface MCPServiceCheck {
  authKind: MCPAuthKind
  tools: MCPToolInput[]
  setup?: MCPServiceSetup
  /** 经电脑出站时，检查发现还要访问的其他主机（host:port）。 */
  extraHosts?: string[]
}

export interface MCPServiceCheckResponse {
  check: MCPServiceCheck
}

export type MCPBindingTokenInput = { token: string } | { credentialRef: string }

export interface MCPEgressMachine {
  id: string
  name: string
  state: 'online' | 'offline' | 'outdated'
}

export interface MCPCredentialChoice {
  ref: string
  title: string
  updatedAt: number
}

export interface MCPBindingStart {
  kind: 'oauth'
  authorizeUrl: string
}

export interface MCPOAuthInput {
  state: string
  code: string
}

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

export interface MCPErrorResponse {
  code: string
  field?: string
  message: string
  conflictScope?: MCPSource
}

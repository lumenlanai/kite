import type { LocalText, MCPSource, OpsCredField, OpsEgress, OpsPolicy, OpsPreview } from './events'
import type { VaultRef } from './vault'

// ── 插件（/v1/plugins）：与 Go 一侧 wire/plugins.go 逐字段对齐 ─────────────────────────────

export type PluginSource = 'official' | 'builtin' | 'third_party' | 'custom'
export type PluginKind = 'package' | 'custom_tools' | 'custom_guide'

export interface PluginRunOn {
  kind: 'remote' | 'cloud' | 'machine'
  machineId?: string
  machineName?: string
  /** 处理文件的应用可以装在多台电脑上：指定几台，或全部（含以后接入的）。 */
  machineIds?: string[]
  allMachines?: boolean
  /** 各台电脑的状态，只读。 */
  targets?: PluginRunTarget[]
}

export interface PluginRunTarget {
  machineId: string
  machineName?: string
  state: 'waiting' | 'installing' | 'active' | 'disabled' | 'revoked' | 'broken' | 'failed'
  code?: string
  pendingVersion?: string
}

export interface PluginTool {
  name: string
  label: LocalText
  risk: 'read' | 'write' | 'cost' | 'delete' | 'unrated'
  confirmWrite?: boolean
}

export interface PluginPermissions {
  tools: PluginTool[]
  credentials?: PluginCredentials
  hosts: string[]
  runOptions: string[]
  /** 处理文件的应用：可以装在多台电脑上。 */
  multiMachine?: boolean
  /** 只有声明了连接账号的插件才有这两项。 */
  connectSite?: LocalText
  connect?: PluginConnectMethod[]
  /** 只有申请查看用户内容的应用才有这两项。 */
  app?: PluginAppPermission[]
  reach?: PluginReach[]
}

/** 应用申请看的一样东西，以及本人的选择。 */
export interface PluginAppPermission {
  id: 'conversations' | 'action_files' | 'ops_view' | 'ops_act' | 'flow_runs' | 'action_insights'
    | 'debug_manage' | 'container_manage' | 'dispatch_policy_manage' | 'rules_manage' | 'action_manage' | 'action_files_manage'
  name: LocalText
  detail: LocalText
  state: 'pending' | 'allowed' | 'denied'
  /** 升级时按原来能做的保留下来的允许，不是本人选的；本人选过就没有了。 */
  fromUpgrade?: boolean
}

/** 应用看到的内容可能去哪：联网地址、它自己的程序、别的插件。 */
export interface PluginReach {
  kind: 'host' | 'program' | 'plugin'
  /** 只在 kind=host 时有。 */
  host?: string
  /** 只在 kind=plugin 时有。 */
  name?: LocalText
}

/** 智能体装好应用后，权限还差本人什么。 */
export interface PluginPermissionAsk {
  status: 'needs_user' | 'denied'
  decisionId?: string
  message?: string
}

/** POST /v1/plugins/:id:set-permissions；网页安装请求也可带同样的 choices。 */
export interface PluginPermissionChoices {
  choices: Partial<Record<PluginAppPermission['id'], 'allow' | 'deny'>>
}

export interface PluginCredentials {
  fields: OpsCredField[]
  help: LocalText
}

export interface PluginRiskChange {
  tool: string
  field: 'risk' | 'confirmWrite' | 'previewTool' | 'subject' | 'argumentNames' | 'internal' | 'server'
  from: string
  to: string
}

export interface PluginDiff {
  added: PluginTool[]
  removed: PluginTool[]
  changed: PluginRiskChange[]
  credentialsChanged: boolean
  notifyChanged?: boolean
  hostsChanged: string[]
  serversChanged: boolean
  widens: boolean
  connectChanged?: boolean
  forwardsChanged?: LocalText[]
  createsChanged?: LocalText[]
  dependenciesAdded?: PluginDependency[]
  dependenciesChanged?: PluginDependency[]
  dependenciesRemoved?: LocalText[]
  /** 应用新申请 / 不再申请查看的内容（名称）。升级本身不会允许任何一项。 */
  permissionsAdded?: LocalText[]
  permissionsRemoved?: LocalText[]
  /** 更新后会缺能力的应用（只算请求者自己能看到的）。 */
  affectedApps?: PluginAffectedApp[]
  /** 新打开或提取的文件类型 / 不再打开或提取的。 */
  fileHandlersAdded?: PluginFileHandler[]
  fileHandlersRemoved?: PluginFileHandler[]
}

/** 卸载的结果；keptPlugins 是应用用到、仍然装着的插件。 */
export interface PluginRemoved {
  installId: string
  removed: boolean
  keptPlugins?: LocalText[]
}

export interface PluginDependencyRef {
  plugin: string
  name: LocalText
  optional: boolean
}

export interface PluginAffectedApp {
  installId: string
  name: LocalText
  effect: 'blocked' | 'limited'
  lostTools?: LocalText[]
}

export interface PluginPlanStep {
  plugin: string
  action: 'install' | 'upgrade' | 'update_first' | 'enable' | 'connect'
  optional: boolean
}

export interface PluginStep {
  plugin: string
  status: 'done' | 'skipped' | 'failed' | 'pending'
  code?: string
}

export interface PluginDependency {
  plugin: string
  name: LocalText
  minVersion: string
  optional: boolean
  state: 'not_in_catalog' | 'missing' | 'untrusted' | 'preparing' | 'outdated' | 'disabled' | 'failed'
    | 'machine_offline' | 'not_connected' | 'tools_missing' | 'ready'
  installId?: string
  version?: string
  machineName?: string
  missingTools?: LocalText[]
  purpose: LocalText
}

export interface PluginCard {
  id: string
  position: 'plugin_detail' | 'ops_connection'
  kind: 'status' | 'metric' | 'list' | 'actions'
  title: LocalText
}

export interface PluginAppView {
  name: string
  title: LocalText
}

export interface PluginApp {
  views: PluginAppView[]
  entry: string
  navDefault: 'shown' | 'hidden'
  uses: string[]
  opens: string
  /** 清单里列出的、这个应用能打开的其它应用。 */
  canOpen?: string[]
  needsMachine?: string
  /** 清单 app.layout（协议 1.6）；缺省 standard。 */
  layout?: 'standard' | 'workspace'
  /** 清单 app.placement（协议 1.6）：能承接的主入口。 */
  placement?: 'actions'[]
  /** 这个应用的视图能打开哪些类型的文件。 */
  fileHandlers?: PluginFileHandler[]
  /** 账号为这个应用选定的扩展名。 */
  selectedExtensions?: string[]
}

export interface PluginFileHandler {
  view: string
  extensions: string[]
  maxBytes: number
  /** 清单里的局部名。 */
  extractTool?: string
}

export type NotifyEvent = 'authz_pending' | 'delegation_done' | 'delegation_failed' | 'machine_offline'

/** 插件能投递通知；工具名是清单里的局部名。 */
export interface PluginNotify {
  sendTool: string
  testTool: string
  events: NotifyEvent[]
}

/** 一个能投递通知的已装插件，以及本人的订阅。 */
export interface NotifyChannelView {
  installId: string
  pluginName: string
  title: LocalText
  iconUrl?: string
  pluginState: PluginView['state']
  connected: boolean
  connectionLabel?: LocalText
  supportedEvents: NotifyEvent[]
  enabled: boolean
  events: NotifyEvent[]
  lastDeliveredAt?: string
  lastErrorCode?: string
  lastErrorAt?: string
  skippedTotal?: number
  lastSkippedAt?: string
  pendingMigration?: boolean
  pendingMigrationReason?: string
}

/** GET /v1/notify/channels */
export interface NotifyChannelList {
  channels: NotifyChannelView[]
  /** 没有带过来的旧渠道数。 */
  skippedDuplicates: number
  catalogHasNotify: boolean
}

export interface PluginView {
  installId: string
  kind: PluginKind
  name: string
  iconSha256?: string
  toolPrefix?: string
  displayName: LocalText
  description: LocalText
  category: string
  version?: string
  source: PluginSource
  publisher?: string
  scope: MCPSource
  state: 'installing' | 'active' | 'disabled' | 'revoked' | 'broken' | 'failed'
  code?: string
  runOn: PluginRunOn
  createdAtMs?: number
  /** 从哪台电脑的文件夹装的：文件只在那台电脑上。 */
  fromMachineId?: string
  serviceId?: string
  skillId?: string
  credentialState: 'ready' | 'needs_binding' | 'expired' | 'revoked' | 'none'
  credentialLabel?: LocalText
  policy?: OpsPolicy
  availableVersion?: string
  availableDiff?: PluginDiff
  /** 只在「检查更新」的结果里：确认这一次找到的新版本用。 */
  availablePreviewHash?: string
  /** 正在准备新版本。 */
  upgrading?: boolean
  missingTools?: string[]
  permissions: PluginPermissions
  cards: PluginCard[]
  lastUse?: PluginLastUse
  custom?: PluginCustom
  editable: boolean
  retryable?: boolean
  autoRetryAt?: string
  app?: PluginApp
  notify?: PluginNotify
  connection?: PluginConnection
  /** dependencies、appState 只在应用上有；usedBy 只在被应用用到的插件上有。 */
  dependencies?: PluginDependency[]
  appState?: 'ready' | 'limited' | 'blocked'
  usedBy?: PluginAffectedApp[]
}

export interface PluginLastUse {
  at: string
  tool: LocalText
  countToday: number
}

export interface PluginCustom {
  endpointHost?: string
  authKind?: 'none' | 'token' | 'oauth'
  egress?: OpsEgress
  audience: PluginAudience
  when?: string
  body?: string
  toolRefs?: PluginToolRef[]
}

export interface PluginAudience {
  scope: 'user' | 'team'
  name?: string
  members?: number
}

export interface PluginToolRef {
  plugin: LocalText
  tool: LocalText
  name: string
  ref: string
}

export interface PluginListing {
  name: string
  iconSha256?: string
  displayName: LocalText
  description: LocalText
  category: string
  version: string
  source: PluginSource
  installId?: string
  app?: boolean
  /** 要不要连接账号；不知道时不给。 */
  connects?: boolean
  fileExtensions?: string[]
  notifyEvents?: NotifyEvent[]
  dependencies?: PluginDependencyRef[]
}

export interface PluginInstallPreview {
  inspectId: string
  listing: PluginListing
  permissions: PluginPermissions
  signed: boolean
  sha256: string
  previewHash: string
  /** 安装会对依赖做什么的确认值，安装时带回；没有依赖时不给。 */
  planHash?: string
  dependencies?: PluginDependency[]
  plan?: PluginPlanStep[]
  /** 计划里的更新会让哪些已装应用缺能力。 */
  affectedApps?: PluginAffectedApp[]
}

export interface PluginCardData {
  id: string
  status: 'ok' | 'empty' | 'unreachable' | 'permission_denied' | 'unsupported'
  data?: unknown
  at: string
}

export interface PluginInstallResult {
  status: 'installed' | 'needs_confirmation' | 'already_installed' | 'upgraded' | 'incomplete'
  plugin?: PluginView
  callId?: string
  decisionIds?: string[]
  preview?: OpsPreview
  connectCard?: string
  permissions?: PluginPermissionAsk
  idempotencyKey?: string
  steps?: PluginStep[]
  dependencies?: PluginDependency[]
  plan?: PluginPlanStep[]
  affectedApps?: PluginAffectedApp[]
}

export interface PluginCatalogPage {
  items: PluginListing[]
  nextCursor?: string
  unconfigured?: boolean
}

export interface AddonHostHello {
  platform: string
  recipientPk: string
}

export interface AddonArtifact {
  url: string
  sha256: string
}

export interface AddonPrepare {
  installId: string
  prepareId: string
  name: string
  version: string
  manifestSha256: string
  artifact: AddonArtifact
  signed: boolean
}

export interface AddonReady {
  installId: string
  prepareId: string
  version: string
  tools: Record<string, unknown>
}

export interface AddonFailed {
  installId: string
  prepareId: string
  version: string
  code: string
  retryAfterSec?: number
}

export interface AddonSealedCredentials {
  suite: string
  enc: string
  ct: string
}

export interface AddonInvoke {
  reqId: string
  installId: string
  version: string
  server: string
  tool: string
  arguments: Record<string, unknown>
  meta: Record<string, unknown>
  sealedCredentials?: AddonSealedCredentials
  fetch?: AddonFetch
  timeoutMs: number
  budgetMs: number
}

export type AddonResult = { reqId: string; credentialRejected?: boolean } & (
  | { result: unknown; code?: never }
  | { result?: never; code: string; retryAfterSec?: number }
)

export interface AddonStop {
  installId: string
  version?: string
  remove: boolean
}

export interface AddonHeld {
  installId: string
  version: string
}

export interface AddonInventory {
  held: AddonHeld[]
  data: string[]
}

export interface PluginMCPServicesFields {
  addonTools?: string[]
  addonToolsComplete?: boolean
}

export interface PluginMCPServiceToolFields {
  plugin?: string
}

export interface PluginMCPErrorFields {
  usedBy?: { installId?: string; name: string }[]
  use?: string
  retryable?: boolean
  availableVersion?: string
}

export interface PluginOpsCatalogFields {
  pluginSource?: string
}

// ── 连接账号 ────────────────────────────────────────────────────────────────

/** 电脑端能力位：它能代插件带上令牌发请求。 */
export type CapAddonFetch = 'addon.fetch.v1'
/** 云端代跑服务在 /healthz 响应头里声明同一能力。 */
export type AddonRunnerCapsHeader = 'X-Kite-Runner-Caps'
export type AddonRunnerCapFetch = 'fetch.v1'

export interface AddonFetch {
  hosts: string[]
  header: string
  prefix: string
  sealed: AddonSealedCredentials
}

export interface PluginConnectMethod {
  id: string
  kind: 'oauth' | 'secret'
  label: LocalText
  help?: LocalText
  guide?: ConnectGuide
  scopes?: PluginScope[]
  recipients: PluginRecipient[]
  fields?: OpsCredField[]
  vaultType?: string
  checked?: boolean
  app?: PluginConnectApp
  unavailable?: 'connect_method_unavailable' | 'connect_host_update_required'
}

export interface PluginScope {
  label: LocalText
}

export interface PluginRecipient {
  kind: 'kite_signs' | 'kite_signs_third_party' | 'plugin_per_call' | 'service'
  hosts: string[]
}

export interface ConnectGuide {
  ways: GuideWay[]
}

export interface GuideWay {
  title: LocalText
  steps: GuideStep[]
}

export interface GuideStep {
  text: LocalText
  link?: GuideLink
  code?: LocalText
}

export interface GuideLink {
  label: LocalText
  url: string
}

export interface PluginConnectApp {
  ready: boolean
  canManage: boolean
  redirectUri?: string
  consoleUrl?: string
  steps?: LocalText[]
  clientId?: string
  installPage?: LocalText
}

export interface PluginConnection {
  status: 'not_connected' | 'authorizing' | 'connected' | 'expiring' | 'expired' | 'revoked'
  methodId?: string
  flowId?: string
  account?: string
  vaultItem?: VaultRef
  connectedAt?: string
  expiresAt?: string
  lastOutcome?: 'canceled' | 'failed' | 'timeout' | 'scope_short' | 'rejected' | 'renew_unknown'
  installPage?: PluginLink
}

export interface PluginLink {
  label: LocalText
  url: string
}

import type { LocalText, OpsConnection, OpsCredField, OpsPreview, OpsProvide, OpsToolView } from './events'
import type { PluginOpsCatalogFields } from './plugins'

export const TypeAppEvent = 'app.event'
export const TypeAppsChanged = 'apps.changed'
export const CapAppEventsV1 = 'app.events.v1'

export interface AppEvent {
  topic: 'debug' | 'container' | 'action' | 'decision' | 'fleet'
  id?: string
  installs?: string[]
  missed?: boolean
}

export interface AppViewTicket {
  url: string
  expiresAt: string
  sha256: string
  version: string
}
export interface AppCallRequest {
  view: string
  name: string
  arguments: unknown
  idempotencyKey: string
}
export interface AppCallReply {
  status: 'done' | 'needs_confirmation' | 'failed'
  result?: unknown
  callId?: string
  decision?: OpsNeedsConfirmation
  code?: string
  detail?: AppCallDetail
}
export interface AppCallDetail {
  source: 'plugin' | 'kite'
  message: string
  field?: string
  reason?: string
  vendorCode?: string
}
export interface OpsNeedsConfirmation {
  status: 'needs_confirmation'
  callId: string
  decisionIds: string[]
  preview: OpsPreview | null
}
export interface AppData {
  app: string
  values: Record<string, unknown>
  version: number
  linkKeys?: string[]
  links?: AppLinks
}
export interface AppLinks {
  sessions?: AppLinkedSession[]
  actions?: AppLinkedAction[]
  pulls?: AppLinkedPull[]
}
export interface AppLinkedSession { id: string; roles?: string[]; covers?: string[] }
export interface AppLinkedAction { id: string; lanes?: Record<string, string[]> }
export interface AppLinkedPull { repo: string; number: number; covers?: string[] }
export interface AppLinksChange { key: string; add: AppLinks; remove: AppLinks }
export interface LinkedWork {
  counts: LinkedCounts
  unmatchedByRole: Record<string, number>
  attention: LinkedAttention[]
  attentionTotal: number
  attentionMore: boolean
  unavailableSources: string[]
  observedAt: string
  sessions?: LinkedSession[]
  nextAfter?: string
  covers?: LinkedCover[]
  lanes?: LinkedLane[]
  pulls?: LinkedPull[]
}
export interface LinkedCounts {
  running: number
  waiting: number
  stalled: number
  offline: number
  inactive: number
  blockedLanes: number
}
export interface LinkedAttention {
  kind: 'decision' | 'waiting' | 'todo'
  title: string
  at: string
  decisionId?: string
  sessionId?: string
  actionId?: string
}
export interface LinkedSession {
  sessionId: string
  title?: string
  agent?: string
  machineName?: string
  roles?: string[]
  covers?: string[]
  lane?: LinkedLaneInfo
  state: 'unavailable' | 'ended' | 'offline' | 'waiting' | 'running' | 'stalled' | 'idle'
  waitingReason?: string
  since?: string
  summary?: string
}
export interface LinkedLaneInfo { title?: string; status?: string }
export interface LinkedCover {
  cover: string
  waiting: number
  running: number
  stopped: number
  lanesPlanned: number
  lanesOther: number
  pulls: number
}
export interface LinkedLane { actionId: string; title?: string; status: string; reportDoc?: string; sessionId?: string }
export interface LinkedPull { repo: string; number: number; url?: string; covers?: string[] }
export interface AppConversation {
  sessionId: string
  items: AppConversationItem[]
  olderSeq?: number
  lastSeq: number
}
export interface AppConversationItem {
  id: string
  seq: number
  kind: string
  text?: string
  tool?: string
  summary?: AppConversationSummary
  state?: string
  at?: number
}
export interface AppConversationSummary { desc?: string; server?: string; tool?: string }
export interface AppFileLayer { folders: AppFolder[]; files: AppFile[]; nextAfter?: string }
export interface AppFolder { name: string; path: string; count: number; bytes: number }
export interface AppFile { name: string; path: string; bytes: number; updatedAt?: string; version: number }
export interface AppStateView {
  state: unknown | null
  maxBytes: number
}
export interface AddonPackedView {
  file: string
  sha256: string
  bytes: number
}
export interface AppNavPrefs {
  order: string[]
  hidden: string[]
  home: string
}

export interface OpsCatalogEntry extends PluginOpsCatalogFields {
  id: string
  name: LocalText
  blurb: LocalText
  source: 'official' | 'kite'
  authKind: string
  fields: OpsCredField[]
  provides: OpsProvide[]
  tools: OpsToolView[]
  help: LocalText
  /** 能一键开云服务器的服务：连接时还要在保管应用里准备一份登录密钥对。 */
  cloudServers?: boolean
  /** 列出了但这次没读到它的资料。 */
  unread?: boolean
  /** 新连接的单项带这两项，提交时带回。 */
  version?: string
  previewHash?: string
}
export interface OpsCatalogItem { id: string; name: LocalText; blurb: LocalText; source?: 'official' | 'kite' }
export interface OpsOverview { connections: OpsConnection[]; catalog?: OpsCatalogItem[]; entries?: OpsCatalogEntry[]; catalogCode?: string }

export const APP_ERROR_CODES = {
  callRejected: 'ops_call_rejected',
  decisionDeferred: 'decision_deferred',
  toolUndeclared: 'app_tool_undeclared',
  permissionRequired: 'app_permission_required',
  notAllowed: 'app_not_allowed',
  opsNotAllowed: 'ops_not_allowed',
  unavailable: 'app_unavailable',
  busy: 'app_busy',
  callExpired: 'ops_call_expired',
  toolFailed: 'mcp_tool_failed',
  callInProgress: 'app_call_in_progress',
  callUnknown: 'app_call_unknown',
  rateLimited: 'app_rate_limited',
  notFound: 'app_not_found',
  disabled: 'app_disabled',
  viewUnavailable: 'app_view_unavailable',
  machineOffline: 'app_machine_offline',
  machineUpdateRequired: 'app_machine_update_required',
  packageMissing: 'app_package_missing',
  stateTooLarge: 'app_state_too_large',
  stateRateLimited: 'app_state_rate_limited',
  callNotFound: 'app_call_not_found',
  storeDown: 'app_store_down',
  left: 'app_left',
  noResponse: 'app_no_response',
  dataConflict: 'app_data_conflict',
  dataTooLarge: 'app_data_too_large',
  dataReserved: 'app_data_reserved',
  secretContent: 'secret_like_content',
} as const
export type AppErrorCode = (typeof APP_ERROR_CODES)[keyof typeof APP_ERROR_CODES]

export const APP_RPC_CODES = {
  callRejected: -32001,
  deferred: -32002,
  toolUndeclared: -32003,
  notAllowed: -32004,
  unavailable: -32005,
  busy: -32006,
  callExpired: -32007,
  toolFailed: -32008,
  callInProgress: -32009,
  rateLimited: -32010,
} as const

export const APP_RPC_METHODS = {
  initialize: 'ui/initialize',
  initialized: 'ui/notifications/initialized',
  toolsCall: 'tools/call',
  toolsList: 'tools/list',
  sizeChanged: 'ui/notifications/size-changed',
  hostContextChanged: 'ui/notifications/host-context-changed',
  openLink: 'ui/open-link',
  setViewState: 'ui/set-view-state',
  logMessage: 'notifications/message',
  navigate: 'kite/navigate',
  back: 'kite/back',
  hostOpen: 'kite/host.open',
  fileLoad: 'kite/file.load',
  fileReady: 'kite/file.ready',
  fileFailed: 'kite/file.failed',
  fileOpenLocal: 'kite/file.openLocal',
  port: 'kite/port',
} as const

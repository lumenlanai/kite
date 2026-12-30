// 应用与宿主之间的消息约定（JSON-RPC 2.0，握手后只走专属端口）。
// 名字与云鸢宿主一致；样式库作为独立附件分发，所以这里自带一份，不去引核心源码。

export const KITE_APP_UI_VERSION = '0.55.0'
export const PROTOCOL_VERSION = '2026-01-26'
/** hostContext 里放应用当前地址的扩展键。 */
export const ROUTE_KEY = 'com.lumenlan.kite/route'

export const METHODS = {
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

export interface JsonRpcMessage {
  jsonrpc: '2.0'
  id?: number | string
  method?: string
  params?: unknown
  result?: unknown
  error?: { code: number; message: string; data?: unknown }
}

/** 与 MCP Apps 的 ext-apps `App.connect(transport)` 所需的传输形状一致。 */
export interface Transport {
  start(): Promise<void>
  send(message: JsonRpcMessage, options?: { transfer?: Transferable[] }): Promise<void>
  close(): Promise<void>
  onclose?: () => void
  onerror?: (error: Error) => void
  onmessage?: (message: JsonRpcMessage, extra?: unknown) => void
  sessionId?: string
  setProtocolVersion?: (version: string) => void
}

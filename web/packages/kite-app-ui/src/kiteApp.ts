// 应用客户端：握手、调用工具、地址、打开宿主界面、私有存储。
// 默认经宿主交来的专属端口通信；测试或别的宿主可以传入自己的 HostLink。
import { acceptHostPort, PortTransport } from './portTransport'
import { KITE_APP_UI_VERSION, METHODS, PROTOCOL_VERSION, ROUTE_KEY, type JsonRpcMessage } from './protocol'

export { KITE_APP_UI_VERSION }

export interface HostLink {
  request(method: string, params?: unknown, options?: { transfer?: Transferable[] }): Promise<unknown>
  notify(method: string, params?: unknown, options?: { transfer?: Transferable[] }): void
  onNotification(handler: (method: string, params: unknown) => void): void
  close(): void
}

export interface KiteRoute {
  path: string
  query: Record<string, string>
}

export interface HostContext {
  theme?: 'light' | 'dark'
  locale?: string
  timeZone?: string
  styles?: { variables?: Record<string, string> }
  viewState?: unknown
  displayMode?: 'fullscreen' | 'inline'
  containerDimensions?: { width?: number; height?: number }
  /** 这个应用看得到的运行里，打开之后有过更新的。只说「第几版了」，内容自己重取。 */
  runs?: RunUpdate[]
  /** 变了就说明和云鸢的连接断过：开着的内容都重取一次。 */
  runsSync?: number
  /** 各类内容变过几次；ids 是上次以来变过的编号，空的表示全部重读。用 onChange 收。 */
  changes?: Partial<Record<AppTopic, { n: number; ids: string[] }>>
  /** 行动应用里可见的页签。 */
  pages?: string[]
  [key: string]: unknown
}

/** 会变的几类内容：调试页、云电脑、会话、等你决定的事、电脑与对话。 */
export type AppTopic = 'debug' | 'container' | 'action' | 'decision' | 'fleet'

export interface RunUpdate {
  runId: string
  rev: number
  state: string
  stepId?: string
}

export interface HostInit {
  hostInfo?: { name: string; version: string }
  hostCapabilities?: Record<string, unknown>
  hostContext: HostContext
  viewState: unknown
}

export interface ToolResult {
  content?: { type: string; text?: string }[]
  structuredContent?: unknown
  isError?: boolean
}

export interface ToolInfo {
  name: string
  description?: string
  inputSchema?: unknown
}

export interface AppFileLoad {
  name: string
  size: number
  maxBytes: number
  mimeType?: string
  buffer: ArrayBuffer
}

function isArrayBuffer(value: unknown): value is ArrayBuffer {
  return value instanceof ArrayBuffer || Object.prototype.toString.call(value) === '[object ArrayBuffer]'
}

export interface AppFileLocal {
  view: string
  name: string
  buffer: ArrayBuffer
  mimeType?: string
}

/** 能请云鸢打开的界面。flow.card（runId）是自己名下这次运行正在等用户的那张卡，flow.grant（runId）是允许智能体自己开始的弹框，flow.settle（runId）是这次运行停下后只能由用户处理的弹框，运行的 needsUser 为真时才有要处理的；都只负责打开，同意、授权与处理由用户在云鸢里做。
 * debug.open（id、path?）、debug.new（machineId?、port?）、debug.copy（id）是调试页的打开、新开与复制地址；container.new、container.start（id）是云电脑的新建对话与开机，费用由用户在云鸢里确认；action.new 是新建会话，action.upload（actionId、dir?）是往会话里传文件。 */
export type HostTarget = 'plugin' | 'plugin.add' | 'ops.connect' | 'ops.policy' | 'device' | 'server.terminal' | 'server.join' | 'server.release'
  | 'session' | 'action' | 'decision' | 'action.file' | 'session.new' | 'link.pick' | 'flow.card' | 'flow.grant' | 'flow.settle' | 'app.permissions' | 'app.open'
  | 'debug.open' | 'debug.new' | 'debug.copy' | 'container.new' | 'container.start' | 'action.new' | 'action.upload'

/** 为什么没收，已隐去像密钥的内容。只当纯文本显示，并写明是谁说的：plugin 是被调用的插件，kite 是云鸢。 */
export interface RefusalDetail {
  source: 'plugin' | 'kite'
  /** 只知道位置或原因时是空的。 */
  message: string
  field?: string
  reason?: string
  vendorCode?: string
}

/** 宿主回的错误：code 是错误码（如 ops_call_rejected），rpcCode 是 JSON-RPC 数字码。 */
export class KiteAppError extends Error {
  constructor(message: string, readonly code: string, readonly rpcCode: number, readonly data?: unknown) {
    super(message)
    this.name = 'KiteAppError'
  }

  get detail(): RefusalDetail | undefined {
    return (this.data as { detail?: RefusalDetail } | undefined)?.detail
  }
}

function toError(error: NonNullable<JsonRpcMessage['error']>): KiteAppError {
  const data = error.data as { code?: unknown } | undefined
  return new KiteAppError(error.message, typeof data?.code === 'string' ? data.code : `rpc_${error.code}`, error.code, error.data)
}

/** 把宿主给的变量、主题、语言写到根元素；宿主换主题或语言时再调一次。 */
export function applyHostContext(ctx: HostContext, root: HTMLElement = document.documentElement): void {
  for (const [name, value] of Object.entries(ctx.styles?.variables ?? {})) {
    if (name.startsWith('--') && typeof value === 'string') root.style.setProperty(name, value)
  }
  if (ctx.theme === 'light' || ctx.theme === 'dark') root.setAttribute('data-theme', ctx.theme)
  if (typeof ctx.locale === 'string' && ctx.locale) root.setAttribute('lang', ctx.locale)
}

/** 握手后的端口通道：ui/initialize 经窗口发给父窗口，其余一切（含它的应答）只经宿主交来的端口。 */
class PortLink implements HostLink {
  private transport?: PortTransport
  private nextId = 1
  private readonly pending = new Map<number | string, { resolve: (value: unknown) => void; reject: (error: Error) => void }>()
  private readonly handlers: ((method: string, params: unknown) => void)[] = []
  private readonly queue: { message: JsonRpcMessage; options?: { transfer?: Transferable[] } }[] = []

  constructor(private readonly parent: Window) {
    void acceptHostPort(window, parent).then((port) => {
      const transport = new PortTransport(port)
      transport.onmessage = (message) => this.receive(message)
      transport.onclose = () => this.failAll(new KiteAppError('closed', 'app_unavailable', -32005))
      this.transport = transport
      void transport.start()
      for (const item of this.queue.splice(0)) {
        void Promise.resolve(transport.send(item.message, item.options)).catch(() => { /* port closed before flush */ })
      }
    })
  }

  request(method: string, params?: unknown, options?: { transfer?: Transferable[] }): Promise<unknown> {
    const id = this.nextId++
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject })
      this.post({ jsonrpc: '2.0', id, method, params }, method === METHODS.initialize, options)
    })
  }

  notify(method: string, params?: unknown, options?: { transfer?: Transferable[] }): void {
    this.post({ jsonrpc: '2.0', method, params }, false, options)
  }

  onNotification(handler: (method: string, params: unknown) => void): void {
    this.handlers.push(handler)
  }

  close(): void {
    void this.transport?.close()
  }

  private post(message: JsonRpcMessage, viaWindow: boolean, options?: { transfer?: Transferable[] }) {
    if (this.transport) {
      void Promise.resolve(this.transport.send(message, options)).catch((error) => {
        this.failAll(error instanceof Error ? error : new KiteAppError('closed', 'app_unavailable', -32005))
      })
    } else if (viaWindow) this.parent.postMessage(message, '*', options?.transfer ?? [])
    else this.queue.push({ message, options })
  }

  private receive(message: JsonRpcMessage) {
    if (message.id !== undefined && message.method === undefined) {
      const waiter = this.pending.get(message.id)
      if (!waiter) return
      this.pending.delete(message.id)
      if (message.error) waiter.reject(toError(message.error))
      else waiter.resolve(message.result)
      return
    }
    if (message.method === undefined) return
    if (message.id !== undefined) {
      this.post({ jsonrpc: '2.0', id: message.id, error: { code: -32601, message: 'method not found' } }, false)
      return
    }
    for (const handler of this.handlers) handler(message.method, message.params)
  }

  private failAll(error: Error) {
    for (const waiter of this.pending.values()) waiter.reject(error)
    this.pending.clear()
  }
}

/** 离开云鸢单独打开时的链接：只回主题，工具与宿主动作都不可用；界面照常显示。 */
function standaloneLink(): HostLink {
  const dark = typeof matchMedia === 'function' && matchMedia('(prefers-color-scheme: dark)').matches
  return {
    request: (method) => (method === METHODS.initialize
      ? Promise.resolve({ hostContext: { theme: dark ? 'dark' : 'light', locale: navigator.language } })
      : Promise.reject(new KiteAppError('standalone', 'app_unavailable', -32005))),
    notify: () => {},
    onNotification: () => {},
    close: () => {},
  }
}

export interface KiteApp {
  /** 握手完成：宿主上下文与已存的界面状态。 */
  readonly ready: Promise<HostInit>
  readonly hostContext: HostContext
  readonly route: KiteRoute
  readonly locale: string
  readonly theme: 'light' | 'dark'
  callTool(name: string, args?: unknown): Promise<ToolResult>
  /** 调工具并取出结构化结果（没有就解析第一段文本）；工具自己报错时抛 KiteAppError。 */
  callJSON<T>(name: string, args?: unknown): Promise<T>
  listTools(): Promise<ToolInfo[]>
  navigate(to: { path: string; query?: Record<string, string>; replace?: boolean }): Promise<void>
  /** 退回应用里的上一处；没有上一处时换成 fallback。不会离开应用。 */
  back(fallback: { path: string; query?: Record<string, string> }): Promise<void>
  onRoute(handler: (route: KiteRoute) => void): () => void
  onHostContext(handler: (ctx: HostContext) => void): () => void
  /** 运行有更新时叫一声：runs 是版本变新了的那些；resync 为真时连接断过，开着的内容都重取。 */
  onRuns(handler: (runs: RunUpdate[], resync: boolean) => void): () => void
  /** 这一类内容变了时叫一声：ids 是变过的编号，空的表示全部重读。页面在后台时只记下，回到前台再叫一次。 */
  onChange(topic: AppTopic, handler: (ids: string[]) => void): () => void
  /** 打开宿主的界面；宿主弹框关上后返回，changed 为真表示里面改动了数据（应用据此重读）。 */
  hostOpen(target: HostTarget, params?: Record<string, unknown>): Promise<{ changed: boolean }>
  saveState(state: unknown): Promise<void>
  openLink(url: string): Promise<void>
  /** 宿主交来一个文件：内容经端口零拷贝传来（kite/file.load）。 */
  onFileLoad(handler: (file: AppFileLoad) => void): () => void
  /** 文件已渲染完成。 */
  fileReady(): void
  /** 文件渲染失败，code 由宿主映射为双语文案。 */
  fileFailed(code: string): void
  /** 预览主视图把本地选中的文件交给宿主切到对应格式视图。 */
  openLocal(file: AppFileLocal): Promise<void>
  close(): void
}

const EMPTY_ROUTE: KiteRoute = { path: '/', query: {} }

/** 创建客户端并立即握手。不传 link 时：在云鸢里走端口通道，单独打开时走离线预览。 */
export function createKiteApp(link?: HostLink, appInfo: { name: string; version: string } = { name: 'app', version: '0' }): KiteApp {
  document.documentElement.setAttribute('data-kite-ui', KITE_APP_UI_VERSION)
  const host = link ?? (window.parent !== window ? new PortLink(window.parent) : standaloneLink())
  let ctx: HostContext = {}
  let route: KiteRoute = EMPTY_ROUTE
  const routeHandlers = new Set<(route: KiteRoute) => void>()
  const ctxHandlers = new Set<(ctx: HostContext) => void>()

  function setRoute(next: KiteRoute | undefined) {
    if (!next) return
    route = { path: next.path || '/', query: { ...next.query } }
    for (const handler of routeHandlers) handler(route)
  }
  const runHandlers = new Set<(runs: RunUpdate[], resync: boolean) => void>()
  const fileHandlers = new Set<(file: AppFileLoad) => void>()
  const revs = new Map<string, number>()
  let synced = 0
  function takeRuns() {
    const newer = (ctx.runs ?? []).filter((run) => run.rev > (revs.get(run.runId) ?? -1))
    for (const run of newer) revs.set(run.runId, run.rev)
    const resync = (ctx.runsSync ?? 0) > synced
    synced = ctx.runsSync ?? synced
    if (newer.length || resync) for (const handler of runHandlers) handler(newer, resync)
  }
  const changeHandlers = new Map<AppTopic, Set<(ids: string[]) => void>>()
  const counts = new Map<AppTopic, number>()
  /** 还没叫到的变化；null 表示全部重读。 */
  const owed = new Map<AppTopic, Set<string> | null>()
  function takeChanges() {
    for (const [topic, change] of Object.entries(ctx.changes ?? {}) as [AppTopic, { n: number; ids: string[] }][]) {
      if (change.n === counts.get(topic)) continue
      counts.set(topic, change.n)
      const had = owed.get(topic)
      owed.set(topic, had === null || !change.ids.length ? null : new Set([...(had ?? []), ...change.ids]))
    }
    tellChanges()
  }
  function tellChanges() {
    if (document.hidden) return
    for (const [topic, ids] of [...owed]) {
      owed.delete(topic)
      for (const handler of changeHandlers.get(topic) ?? []) handler([...(ids ?? [])])
    }
  }
  document.addEventListener('visibilitychange', tellChanges)
  host.onNotification((method, params) => {
    if (method === METHODS.fileLoad) {
      if (!params || typeof params !== 'object') return
      const raw = params as Partial<AppFileLoad>
      if (typeof raw.name !== 'string' || !isArrayBuffer(raw.buffer)) return
      const file: AppFileLoad = {
        name: raw.name, size: typeof raw.size === 'number' ? raw.size : raw.buffer.byteLength,
        maxBytes: typeof raw.maxBytes === 'number' ? raw.maxBytes : raw.buffer.byteLength,
        ...(typeof raw.mimeType === 'string' ? { mimeType: raw.mimeType } : {}),
        buffer: raw.buffer,
      }
      for (const handler of fileHandlers) handler(file)
      return
    }
    if (method !== METHODS.hostContextChanged || !params) return
    const patch = params as HostContext
    ctx = { ...ctx, ...patch, styles: { variables: { ...ctx.styles?.variables, ...patch.styles?.variables } } }
    applyHostContext(ctx)
    for (const handler of ctxHandlers) handler(ctx)
    takeRuns()
    if (patch.changes) takeChanges()
    if (patch[ROUTE_KEY]) setRoute(patch[ROUTE_KEY] as KiteRoute)
  })

  const ready = host
    .request(METHODS.initialize, { protocolVersion: PROTOCOL_VERSION, appInfo, appCapabilities: {} })
    .then((raw) => {
      const init = raw as Partial<HostInit>
      ctx = init.hostContext ?? {}
      applyHostContext(ctx)
      takeRuns()
      // 应用这时还没读过内容：只记下数到几了。
      for (const [topic, change] of Object.entries(ctx.changes ?? {})) counts.set(topic as AppTopic, change.n)
      host.notify(METHODS.initialized)
      setRoute(ctx[ROUTE_KEY] as KiteRoute | undefined)
      return { ...init, hostContext: ctx, viewState: ctx.viewState ?? null } as HostInit
    })

  /** 握手后的请求都等 ready：宿主收到 initialized 之前的请求会被丢掉，不会有回应。 */
  const request: HostLink['request'] = async (method, params, options) => {
    await ready
    return host.request(method, params, options)
  }
  const callTool = (name: string, args?: unknown) => request(METHODS.toolsCall, { name, arguments: args ?? {} }) as Promise<ToolResult>
  return {
    ready,
    get hostContext() { return ctx },
    get route() { return route },
    get locale() { return ctx.locale ?? document.documentElement.lang },
    get theme() { return ctx.theme === 'dark' ? 'dark' : 'light' },
    callTool,
    async callJSON<T>(name: string, args?: unknown): Promise<T> {
      const result = await callTool(name, args)
      const text = result.content?.find((part) => part.type === 'text')?.text
      const data = result.structuredContent ?? (text ? JSON.parse(text) : undefined)
      if (result.isError) {
        const code = (data as { code?: unknown } | undefined)?.code
        throw new KiteAppError(text ?? 'tool failed', typeof code === 'string' ? code : 'mcp_tool_failed', -32008, data)
      }
      return data as T
    },
    async listTools() {
      const reply = (await request(METHODS.toolsList)) as { tools?: ToolInfo[] }
      return reply.tools ?? []
    },
    async navigate(to) {
      await request(METHODS.navigate, { path: to.path, query: to.query ?? {}, replace: !!to.replace })
    },
    async back(fallback) {
      await request(METHODS.back, { fallback: { path: fallback.path, query: fallback.query ?? {} } })
    },
    onRoute(handler) {
      routeHandlers.add(handler)
      return () => routeHandlers.delete(handler)
    },
    onHostContext(handler) {
      ctxHandlers.add(handler)
      return () => ctxHandlers.delete(handler)
    },
    onRuns(handler) {
      runHandlers.add(handler)
      return () => runHandlers.delete(handler)
    },
    onChange(topic, handler) {
      const handlers = changeHandlers.get(topic) ?? new Set<(ids: string[]) => void>()
      changeHandlers.set(topic, handlers.add(handler))
      return () => handlers.delete(handler)
    },
    async hostOpen(target, params) {
      const reply = (await request(METHODS.hostOpen, { target, ...params })) as { changed?: unknown } | undefined
      return { changed: reply?.changed === true }
    },
    async saveState(state) {
      await request(METHODS.setViewState, { state })
    },
    async openLink(url) {
      await request(METHODS.openLink, { url })
    },
    onFileLoad(handler) {
      fileHandlers.add(handler)
      return () => fileHandlers.delete(handler)
    },
    fileReady() {
      host.notify(METHODS.fileReady, {})
    },
    fileFailed(code) {
      host.notify(METHODS.fileFailed, { code })
    },
    async openLocal(file) {
      await request(METHODS.fileOpenLocal, { view: file.view, name: file.name, mimeType: file.mimeType, buffer: file.buffer }, { transfer: [file.buffer] })
    },
    close() {
      document.removeEventListener('visibilitychange', tellChanges)
      host.close()
    },
  }
}

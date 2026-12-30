// 应用界面 ⇄ 宿主的消息通道（D15 / P11）：不透明源的文档 origin 都是 "null"，宿主无法凭来源区分「原文档」和「它导航去的页面」，
// 所以把通道绑到一个文档上：
//   1. 来自本 iframe 窗口的第一条 ui/initialize 才受理，最晚到首次 load 之后 1 秒，其余窗口消息一律丢弃；
//      （消息和 load 走不同的路，应用在 load 之前发的也可能晚到。框架能打开的地址由 frameLimit.ts 限制。）
//   2. 宿主对 iframe 窗口只发一条不含数据的 kite/port，转移一个专属 MessagePort；此后（含 hostContext）一切消息只走这个端口；
//   3. iframe 任何第二次 load（应用把自己导航走了）立即关端口、丢弃挂起的结果，状态转 left；
//   4. 首次 load 之后 1 秒还没收到 ui/initialize，或 10 秒内没有 initialized：没有响应。
import { APP_ERROR_CODES, APP_RPC_CODES, APP_RPC_METHODS } from '../wire/apps'
import type { AppCallReply, AppEvent, OpsNeedsConfirmation } from '../wire/apps'
import type { OpsRisk } from '../wire/events'
import { AppApiError, type appsApi } from '../api/apps'
import { isHostReservedQuery } from '../router/hostQuery'
import type { FlowRunEvent } from '../wire/flows'
import type { PluginFileHandler } from '../wire/plugins'

export type BridgeStatus = 'ready' | 'left' | 'no_response'
export type ConfirmOutcome = 'settled' | 'deferred'

interface HostContextInput {
  theme: 'light' | 'dark'
  locale: 'zh-CN' | 'en-US'
  variables: Record<string, string>
  route: { path: string; query: Record<string, string> }
  size: { width: number; height: number }
  /** 只给自带应用：每台服务器现在开着几个终端会话（键是服务器编号）。 */
  terminals?: Record<string, number>
  /** 这个应用看得到的运行里，打开之后有过更新的。 */
  runs?: Omit<FlowRunEvent, 'installs'>[]
  /** 连接断过几次又接上：变了就说明可能漏过更新。 */
  runsSync?: number
  /** 各类内容变过几次、上次下发以来变过哪几个；编号为空表示全部重读。 */
  changes?: Partial<Record<AppEvent['topic'], { n: number; ids: string[] }>>
  /** 应用里可见的页签。 */
  pages?: string[]
}

interface BridgeOptions {
  frame: HTMLIFrameElement
  installId: string
  view: string
  api: Pick<typeof appsApi, 'call' | 'getCall' | 'getState' | 'putState'>
  hostVersion: string
  context: () => HostContextInput
  /** 应用声明过的工具（给 tools/list）。 */
  tools: () => { name: string; description: string }[]
  /** 宿主画浮层确认卡，用户处理（或「稍后」）后返回。 */
  confirm: (decision: OpsNeedsConfirmation) => Promise<ConfirmOutcome>
  /** 文件预览内联模式：只允许 UI 初始化、文件消息、外链与尺寸通知。 */
  displayMode?: 'fullscreen' | 'inline'
  /** 同一应用包声明的文件处理器，用于校验 kite/file.openLocal。 */
  fileHandlers?: PluginFileHandler[]
  onFileReady?: () => void
  onFileFailed?: (code: string) => void
  onOpenLocal?: (file: { view: string; name: string; mimeType?: string; buffer: ArrayBuffer }) => void | Promise<void>
  navigate: (path: string, query: Record<string, string>, replace: boolean) => void
  /** 退回应用里的上一处；没有上一处时换成给出的地址，不多出一条历史，也不离开应用。 */
  back: (path: string, query: Record<string, string>) => void
  /** 打开宿主自己的界面；目标或参数不对返回 null，这个应用不能用时以 AppApiError 拒绝，否则给出「有没有改动」。 */
  hostOpen: (target: string, params: Record<string, unknown>) => Promise<{ changed: boolean }> | null
  /** 浮层确认「将打开 {host}」；用户点打开才返回 true。 */
  openLink: (url: URL) => Promise<boolean>
  /** 一次操作被那家服务的权限挡住了（读取不算：应用会在后台读）。 */
  policyOff: (serviceId: string, risk: OpsRisk) => void
  /** 错误里「给用户的一句话」。 */
  errorText: (code: string) => string
  onStatus: (status: BridgeStatus) => void
  handshakeTimeoutMs?: number
  stateIntervalMs?: number
}

export interface AppBridge {
  /** 主题、语言、窗口尺寸、路由变化时再发一次 hostContext。 */
  pushContext: () => void
  /** 经专属端口把文件交给视图（ArrayBuffer 零拷贝转移）。 */
  loadFile: (file: { name: string; size: number; maxBytes: number; mimeType?: string; bytes: Uint8Array | ArrayBuffer }) => void
  /** 收尾：关端口、摘监听、丢挂起结果。 */
  dispose: () => void
}

/** 应用内子路径：以 / 开头，不含 ? # \ 与控制字符，不含 //；逐段解码后不能是 .、..，也不能含 / 。 */
export function cleanSubpath(path: string): boolean {
  if (!path.startsWith('/') || path.includes('//') || /[?#\\\u0000-\u001f\u007f]/.test(path)) return false
  for (const seg of path.slice(1).split('/')) {
    if (seg === '') continue
    let d: string
    try { d = decodeURIComponent(seg) } catch { return false }
    if (d === '.' || d === '..' || /[/\\\u0000-\u001f\u007f]/.test(d)) return false
  }
  return true
}

interface Rpc { jsonrpc?: string; id?: number | string; method?: string; params?: Record<string, unknown> }

const FAILED_RPC: Record<string, number> = {
  [APP_ERROR_CODES.callRejected]: APP_RPC_CODES.callRejected,
  [APP_ERROR_CODES.decisionDeferred]: APP_RPC_CODES.deferred,
  [APP_ERROR_CODES.toolUndeclared]: APP_RPC_CODES.toolUndeclared,
  [APP_ERROR_CODES.notAllowed]: APP_RPC_CODES.notAllowed,
  // 与「不能这样做」同一个数字码，靠 data.code 与 data.permission 区分：应用据此请用户去允许哪一项。
  [APP_ERROR_CODES.permissionRequired]: APP_RPC_CODES.notAllowed,
  [APP_ERROR_CODES.opsNotAllowed]: APP_RPC_CODES.notAllowed,
  [APP_ERROR_CODES.unavailable]: APP_RPC_CODES.unavailable,
  [APP_ERROR_CODES.notFound]: APP_RPC_CODES.unavailable,
  [APP_ERROR_CODES.disabled]: APP_RPC_CODES.unavailable,
  [APP_ERROR_CODES.busy]: APP_RPC_CODES.busy,
  [APP_ERROR_CODES.callExpired]: APP_RPC_CODES.callExpired,
  [APP_ERROR_CODES.callInProgress]: APP_RPC_CODES.callInProgress,
  [APP_ERROR_CODES.rateLimited]: APP_RPC_CODES.rateLimited,
}

class RpcFailure extends Error {
  constructor(public rpcCode: number, public code: string, message: string, public extra: Record<string, unknown> = {}) {
    super(message)
  }
}

async function idempotencyKey(openSeq: string, rpcId: number | string): Promise<string> {
  const bytes = new TextEncoder().encode(`${openSeq}:${JSON.stringify(rpcId)}`)
  const digest = await crypto.subtle.digest('SHA-256', bytes)
  const hex = [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, '0')).join('')
  return `app:${hex.slice(0, 56)}`
}

/** 首次 load 之后还等多久 ui/initialize。 */
const LATE_MS = 1000

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms))

export function createAppBridge(o: BridgeOptions): AppBridge {
  const { frame } = o
  // 这次打开在网页内存里的随机序号：同一次打开里的每个调用键不同，重新打开后互不相干。
  const openSeq = [...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, '0')).join('')
  let loads = 0
  let initReceived = false
  let initialized = false
  let closed = false
  let port: MessagePort | null = null
  let cardOpen = false
  let lastStateAt = 0
  let canSaveState = false
  const timers: ReturnType<typeof setTimeout>[] = []

  function shut(next: BridgeStatus) {
    if (closed) return
    closed = true
    port?.close()
    port = null
    for (const timer of timers) clearTimeout(timer)
    o.onStatus(next)
  }

  const post = (message: unknown, transfer?: Transferable[]) => {
    if (closed || !port) return
    if (transfer && transfer.length > 0) port.postMessage(message, transfer)
    else port.postMessage(message)
  }
  const reply = (id: number | string, result: unknown) => post({ jsonrpc: '2.0', id, result })
  const fail = (id: number | string, rpcCode: number, code: string, message: string, extra: Record<string, unknown> = {}) =>
    post({ jsonrpc: '2.0', id, error: { code: rpcCode, message, data: { code, ...extra } } })

  function contextPayload(viewState?: unknown) {
    const c = o.context()
    return {
      theme: c.theme,
      locale: c.locale,
      timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
      displayMode: o.displayMode ?? 'fullscreen',
      availableDisplayModes: [o.displayMode ?? 'fullscreen'],
      platform: 'web',
      containerDimensions: c.size,
      styles: { variables: c.variables },
      ...(canSaveState && viewState !== undefined ? { viewState } : {}),
      'com.lumenlan.kite/route': c.route,
      'com.lumenlan.kite/view': o.view,
      ...(o.fileHandlers ? { 'com.lumenlan.kite/fileHandlers': o.fileHandlers.map((handler) => ({
        view: handler.view, extensions: [...handler.extensions], maxBytes: handler.maxBytes,
        ...(handler.extractTool ? { extractTool: handler.extractTool } : {}),
      })) } : {}),
      ...(c.terminals ? { 'com.lumenlan.kite/terminals': c.terminals } : {}),
      ...(c.runs ? { runs: c.runs } : {}),
      ...(c.runsSync ? { runsSync: c.runsSync } : {}),
      ...(c.changes ? { changes: c.changes } : {}),
      ...(c.pages ? { pages: c.pages } : {}),
    }
  }

  async function initialize(id: number | string) {
    const inline = o.displayMode === 'inline'
    let viewState: unknown = null
    if (!inline) {
      try {
        viewState = (await o.api.getState(o.installId, o.view)).state ?? null
        canSaveState = true
      } catch {
        // 读私有存储失败：不宣告 viewState 能力，免得应用覆盖它没看见的状态。
      }
    }
    if (closed) return
    const capabilities: Record<string, unknown> = inline
      ? { openLinks: {}, logging: {} }
      : { serverTools: {}, openLinks: {}, logging: {}, ...(canSaveState ? { viewState: { maxBytes: 65536 } } : {}) }
    reply(id, {
      protocolVersion: '2026-01-26',
      hostInfo: { name: 'kite', version: o.hostVersion },
      hostCapabilities: capabilities,
      hostContext: contextPayload(viewState),
    })
  }

  function onWindowMessage(event: MessageEvent) {
    if (closed || loads > 1 || initReceived || event.source !== frame.contentWindow) return
    const m = event.data as Rpc
    if (m?.jsonrpc !== '2.0' || m.method !== APP_RPC_METHODS.initialize || m.id === undefined) return
    initReceived = true
    const channel = new MessageChannel()
    const boundPort = channel.port1
    port = boundPort
    boundPort.onmessage = (e: MessageEvent) => {
      // 旧端口关闭后即使还有排队消息也不受理。
      if (closed || port !== boundPort) return
      void onPortMessage(e.data as Rpc)
    }
    // 窗口上唯一一条消息：不带任何数据，只转移端口（目标只能写 "*"）。
    frame.contentWindow?.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.port }, '*', [channel.port2])
    timers.push(setTimeout(() => { if (!initialized) shut('no_response') }, o.handshakeTimeoutMs ?? 10_000))
    void initialize(m.id)
  }

  function onFrameLoad() {
    loads += 1
    if (closed) return
    if (loads >= 2) shut('left')
    else timers.push(setTimeout(() => { if (!initReceived) shut('no_response') }, LATE_MS))
  }

  async function onPortMessage(m: Rpc) {
    if (closed || m?.jsonrpc !== '2.0' || typeof m.method !== 'string') return
    if (m.method === APP_RPC_METHODS.initialized) {
      if (!initialized) { initialized = true; o.onStatus('ready') }
      return
    }
    if (!initialized) return
    const id = m.id
    const params = m.params ?? {}
    const inline = o.displayMode === 'inline'
    if (id === undefined) {
      if (m.method === APP_RPC_METHODS.fileReady) { o.onFileReady?.(); return }
      if (m.method === APP_RPC_METHODS.fileFailed) {
        o.onFileFailed?.(typeof params.code === 'string' ? params.code : '')
        return
      }
      if (inline && m.method !== APP_RPC_METHODS.initialized && m.method !== APP_RPC_METHODS.sizeChanged &&
        m.method !== APP_RPC_METHODS.logMessage) return
      if (m.method === APP_RPC_METHODS.logMessage && import.meta.env.DEV) console.debug('[app]', params)
      return
    }
    const inlineAllowed = m.method === APP_RPC_METHODS.openLink || m.method === APP_RPC_METHODS.fileReady ||
      m.method === APP_RPC_METHODS.fileFailed
    if (inline && !inlineAllowed) {
      fail(id, APP_RPC_CODES.notAllowed, APP_ERROR_CODES.notAllowed, o.errorText(APP_ERROR_CODES.notAllowed))
      return
    }
    try {
      switch (m.method) {
        case APP_RPC_METHODS.toolsCall: reply(id, await callTool(id, params)); return
        case APP_RPC_METHODS.toolsList: reply(id, { tools: o.tools().map((t) => ({ ...t, inputSchema: { type: 'object' } })) }); return
        case APP_RPC_METHODS.openLink: reply(id, await openLink(params)); return
        case APP_RPC_METHODS.setViewState: reply(id, await setViewState(params)); return
        case APP_RPC_METHODS.navigate: o.navigate(...placeOf(params), params.replace === true); reply(id, {}); return
        case APP_RPC_METHODS.back: o.back(...placeOf(params.fallback)); reply(id, {}); return
        case APP_RPC_METHODS.hostOpen: reply(id, await hostOpen(params)); return
        case APP_RPC_METHODS.fileReady: reply(id, {}); o.onFileReady?.(); return
        case APP_RPC_METHODS.fileFailed:
          reply(id, {})
          o.onFileFailed?.(typeof params.code === 'string' ? params.code : '')
          return
        case APP_RPC_METHODS.fileOpenLocal: reply(id, await openLocal(params)); return
        default: fail(id, -32601, 'method_not_found', o.errorText('method_not_found'))
      }
    } catch (e) {
      if (closed) return
      if (e instanceof RpcFailure) fail(id, e.rpcCode, e.code, e.message, e.extra)
      else fail(id, APP_RPC_CODES.toolFailed, APP_ERROR_CODES.toolFailed, o.errorText(APP_ERROR_CODES.toolFailed))
    }
  }

  const failure = (code: string, extra: Record<string, unknown> = {}) => {
    const rpc = FAILED_RPC[code]
    return rpc === undefined
      ? new RpcFailure(APP_RPC_CODES.toolFailed, APP_ERROR_CODES.toolFailed, o.errorText(code), { ...extra, toolCode: code })
      : new RpcFailure(rpc, code, o.errorText(code), extra)
  }

  async function callTool(rpcId: number | string, params: Record<string, unknown>): Promise<unknown> {
    const name = typeof params.name === 'string' ? params.name : ''
    if (!name) throw new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params'))
    const key = await idempotencyKey(openSeq, rpcId)
    let got: AppCallReply
    try {
      got = await o.api.call(o.installId, { view: o.view, name, arguments: params.arguments ?? {}, idempotencyKey: key })
    } catch (e) {
      throw failure(e instanceof AppApiError ? e.code : APP_ERROR_CODES.unavailable)
    }
    if (closed) return undefined
    if (got.status === 'needs_confirmation' && got.decision) got = await settleAfterCard(got.decision)
    if (closed) return undefined
    if (got.status === 'done') return got.result ?? {}
    const code = got.code ?? APP_ERROR_CODES.toolFailed
    const why = (got.result as { structuredContent?: { current?: unknown; references?: unknown; candidates?: unknown; permission?: unknown; serviceId?: unknown; risk?: unknown } } | undefined)?.structuredContent
    const permission = code === APP_ERROR_CODES.permissionRequired ? why?.permission : undefined
    if (code === APP_ERROR_CODES.opsNotAllowed && typeof why?.serviceId === 'string' && why.risk !== 'read') o.policyOff(why.serviceId, why.risk as OpsRisk)
    throw failure(code, { ...(typeof permission === 'string' ? { permission } : {}), ...(why?.current ? { current: why.current } : {}), ...(why?.references ? { references: why.references } : {}), ...(why?.candidates ? { candidates: why.candidates } : {}), ...(got.detail ? { detail: got.detail } : {}) })
  }

  // 需要确认：宿主画卡，卡落定（同意 / 不同意 / 别处处理）后取结果；「稍后」则卡留在「等你决定」。
  async function settleAfterCard(decision: OpsNeedsConfirmation): Promise<AppCallReply> {
    if (cardOpen) throw failure(APP_ERROR_CODES.busy)
    cardOpen = true
    let outcome: ConfirmOutcome
    try {
      outcome = await o.confirm(decision)
    } finally {
      cardOpen = false
    }
    if (closed) return { status: 'failed' }
    if (outcome === 'deferred') throw failure(APP_ERROR_CODES.decisionDeferred, { decisionId: decision.decisionIds[0] ?? '' })
    // 一直等到结果出来：不设自己的时限，调用到期服务端会回 ops_call_expired，应用离开则 closed。
    while (!closed) {
      let got: AppCallReply
      try {
        got = await o.api.getCall(o.installId, decision.callId)
      } catch (e) {
        throw failure(e instanceof AppApiError ? e.code : APP_ERROR_CODES.unavailable)
      }
      const pending = got.status === 'needs_confirmation' || got.code === APP_ERROR_CODES.callInProgress
      if (!pending) return got
      await sleep(500)
    }
    return { status: 'failed' }
  }

  async function openLink(params: Record<string, unknown>) {
    let url: URL
    try { url = new URL(String(params.url ?? '')) } catch { throw new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params')) }
    if (url.protocol !== 'https:') throw new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params'))
    if (await o.openLink(url)) window.open(url.href, '_blank', 'noopener,noreferrer')
    return {}
  }

  async function setViewState(params: Record<string, unknown>) {
    const state = params.state
    if (!canSaveState) throw new RpcFailure(-32601, 'method_not_found', o.errorText('method_not_found'))
    if (new TextEncoder().encode(JSON.stringify(state ?? null)).length > 65536) throw new RpcFailure(-32602, APP_ERROR_CODES.stateTooLarge, o.errorText(APP_ERROR_CODES.stateTooLarge))
    const now = Date.now()
    if (now - lastStateAt < (o.stateIntervalMs ?? 1000)) throw new RpcFailure(APP_RPC_CODES.rateLimited, APP_ERROR_CODES.stateRateLimited, o.errorText(APP_ERROR_CODES.stateRateLimited))
    lastStateAt = now
    try {
      await o.api.putState(o.installId, o.view, state)
    } catch (e) {
      const code = e instanceof AppApiError ? e.code : APP_ERROR_CODES.unavailable
      throw new RpcFailure(code === APP_ERROR_CODES.stateTooLarge ? -32602 : APP_RPC_CODES.unavailable, code, o.errorText(code))
    }
    return {}
  }

  async function openLocal(params: Record<string, unknown>) {
    // Only the application's main view may hand the host a local file, and
    // only for a view the same package declares for this extension.
    if (o.view !== 'main') throw new RpcFailure(APP_RPC_CODES.notAllowed, APP_ERROR_CODES.notAllowed, o.errorText(APP_ERROR_CODES.notAllowed))
    const view = typeof params.view === 'string' ? params.view : ''
    const name = typeof params.name === 'string' ? params.name : ''
    const buffer = params.buffer
    if (!view || !name || !(buffer instanceof ArrayBuffer) && Object.prototype.toString.call(buffer) !== '[object ArrayBuffer]') throw new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params'))
    const arrayBuffer = buffer as ArrayBuffer
    const base = name.split(/[\\/]/).pop() ?? ''
    const dot = base.lastIndexOf('.')
    const ext = dot > 0 ? base.slice(dot).toLowerCase() : ''
    const handler = (o.fileHandlers ?? []).find((item) => item.view === view && ext !== '' && item.extensions.some((e) => e.toLowerCase() === ext))
    if (!handler || view === o.view || !ext) throw new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params'))
    const limit = Math.min(handler.maxBytes, 50 << 20)
    if (arrayBuffer.byteLength > limit) throw new RpcFailure(-32602, APP_ERROR_CODES.stateTooLarge, o.errorText(APP_ERROR_CODES.stateTooLarge))
    if (!o.onOpenLocal) throw new RpcFailure(APP_RPC_CODES.unavailable, APP_ERROR_CODES.unavailable, o.errorText(APP_ERROR_CODES.unavailable))
    await o.onOpenLocal({
      view, name, buffer: arrayBuffer,
      ...(typeof params.mimeType === 'string' ? { mimeType: params.mimeType } : {}),
    })
    return {}
  }

  /** 应用要去的地方：路径不干净、带了宿主保留的参数，都整次拒绝。 */
  function placeOf(to: unknown): [string, Record<string, string>] {
    const { path: raw, query: asked } = (to ?? {}) as Record<string, unknown>
    const path = typeof raw === 'string' ? raw : ''
    const invalid = () => new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params'))
    if (!cleanSubpath(path)) throw invalid()
    const query: Record<string, string> = {}
    for (const [k, v] of Object.entries((asked ?? {}) as Record<string, unknown>)) {
      // 宿主用来打开自己界面的参数（设置、等你决定、插件深链等）应用不能带：带了整次导航拒绝。
      if (isHostReservedQuery(k)) throw invalid()
      if (typeof v === 'string') query[k] = v
    }
    return [path, query]
  }

  async function hostOpen(params: Record<string, unknown>) {
    const { target, ...rest } = params
    const done = typeof target === 'string' ? o.hostOpen(target, rest) : null
    if (!done) throw new RpcFailure(-32602, 'invalid_params', o.errorText('invalid_params'))
    try {
      return await done
    } catch (e) {
      if (e instanceof AppApiError) throw new RpcFailure(APP_RPC_CODES.notAllowed, e.code, o.errorText(e.code), e.data ?? {})
      throw e
    }
  }

  frame.addEventListener('load', onFrameLoad)
  window.addEventListener('message', onWindowMessage)

  return {
    pushContext() {
      if (closed || !initialized) return
      post({ jsonrpc: '2.0', method: APP_RPC_METHODS.hostContextChanged, params: contextPayload() })
    },
    loadFile(file) {
      if (closed || !port) return
      const bytes = Object.prototype.toString.call(file.bytes) === '[object ArrayBuffer]' ? new Uint8Array(file.bytes as ArrayBuffer) : file.bytes as Uint8Array
      // 精确切片后转移：视图拿到的是独立的一份，宿主保留原件随时重发。
      const copy = bytes.slice().buffer
      post({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileLoad, params: {
        name: file.name, size: file.size, maxBytes: file.maxBytes,
        ...(file.mimeType ? { mimeType: file.mimeType } : {}), buffer: copy,
      } }, [copy])
    },
    dispose() {
      frame.removeEventListener('load', onFrameLoad)
      window.removeEventListener('message', onWindowMessage)
      if (!closed) { closed = true; port?.close(); port = null; for (const timer of timers) clearTimeout(timer) }
    },
  }
}

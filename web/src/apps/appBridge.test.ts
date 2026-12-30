// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createAppBridge, type AppBridge } from './appBridge'
import { APP_ERROR_CODES, APP_RPC_METHODS } from '../wire/apps'
import type { PluginFileHandler } from '../wire/plugins'
interface Rpc { jsonrpc?: string; id?: number; method?: string; params?: Record<string, unknown>; result?: unknown; error?: { code: number; data?: Record<string, unknown> } }
let cleanup: (() => void) | null = null
function openBridge(over: Record<string, unknown> = {}) {
  const frame = document.createElement('iframe'); document.body.appendChild(frame)
  const win = { postMessage: vi.fn() }
  Object.defineProperty(frame, 'contentWindow', { value: win, configurable: true })
  const onStatus = vi.fn(), onFileReady = vi.fn(), onFileFailed = vi.fn(), onOpenLocal = vi.fn()
  const api = { call: vi.fn(), getCall: vi.fn(), getState: vi.fn(async () => ({ state: null, maxBytes: 65536 })), putState: vi.fn(async () => ({ ok: true })) }
  const bridge: AppBridge = createAppBridge({
    frame, installId: 'ad_1', view: 'main', api, hostVersion: '0.55.0',
    context: () => ({ theme: 'light', locale: 'zh-CN', variables: {}, route: { path: '/', query: {} }, size: { width: 400, height: 300 } }),
    tools: () => [], confirm: async () => 'settled', navigate: vi.fn(), back: vi.fn(), hostOpen: vi.fn(() => null),
    openLink: async () => false, policyOff: vi.fn(), errorText: (code) => code, onStatus, onFileReady, onFileFailed, onOpenLocal, ...over,
  })
  window.dispatchEvent(new MessageEvent('message', { data: { jsonrpc: '2.0', id: 1, method: APP_RPC_METHODS.initialize, params: {} }, source: win as unknown as MessageEventSource }))
  const port = win.postMessage.mock.calls[0][2][0] as MessagePort
  const inbox: Rpc[] = []; port.onmessage = (e) => inbox.push(e.data as Rpc)
  cleanup = () => { bridge.dispose(); port.close(); frame.remove() }
  return { bridge, port, win, inbox, onStatus, onFileReady, onFileFailed, onOpenLocal, api }
}
async function ready(b: ReturnType<typeof openBridge>) {
  await vi.waitFor(() => expect(b.inbox.find((m) => m.id === 1)).toBeTruthy())
  b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.initialized })
  await vi.waitFor(() => expect(b.onStatus).toHaveBeenCalledWith('ready'))
  return b
}
const reply = async (b: ReturnType<typeof openBridge>, id: number) => {
  await vi.waitFor(() => expect(b.inbox.find((m) => m.id === id)).toBeTruthy())
  return b.inbox.find((m) => m.id === id)!
}
afterEach(() => { cleanup?.(); cleanup = null; document.body.innerHTML = '' })
describe('appBridge inline 文件预览门禁', () => {
  it('inline 禁 tools/call 等与 openLocal（含 main），不宣告 serverTools/viewState 且不调 getState', async () => {
    const handlers: PluginFileHandler[] = [{ view: 'doc', extensions: ['.xyz'], maxBytes: 4 }]
    const b = await ready(openBridge({ displayMode: 'inline', view: 'doc', fileHandlers: handlers }))
    const init = b.inbox.find((m) => m.id === 1)!
    expect(init.result).toMatchObject({ hostContext: { displayMode: 'inline', 'com.lumenlan.kite/view': 'doc' } })
    expect((init.result as { hostCapabilities: unknown }).hostCapabilities).toEqual({ openLinks: {}, logging: {} })
    expect(b.api.getState).not.toHaveBeenCalled()
    for (const [id, method] of [[2, APP_RPC_METHODS.toolsCall], [3, APP_RPC_METHODS.setViewState], [4, APP_RPC_METHODS.navigate], [5, APP_RPC_METHODS.hostOpen]] as const) {
      b.port.postMessage({ jsonrpc: '2.0', id, method, params: {} }); expect((await reply(b, id)).error?.data?.code, method).toBe(APP_ERROR_CODES.notAllowed)
    }
    b.port.postMessage({ jsonrpc: '2.0', id: 6, method: APP_RPC_METHODS.openLink, params: { url: 'https://example.com' } })
    expect((await reply(b, 6)).result).toEqual({})
    b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileReady, params: {} })
    b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileFailed, params: { code: 'corrupt_file' } })
    await vi.waitFor(() => expect(b.onFileReady).toHaveBeenCalled()); await vi.waitFor(() => expect(b.onFileFailed).toHaveBeenCalledWith('corrupt_file'))
    for (const [id, mode, v] of [[7, 'inline', 'doc'], [8, 'inline', 'main']] as const) {
      const ib = await ready(openBridge({ displayMode: mode, view: v, fileHandlers: handlers }))
      ib.port.postMessage({ jsonrpc: '2.0', id, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.xyz', buffer: new ArrayBuffer(2) } })
      expect((await reply(ib, id)).error?.data?.code).toBe(APP_ERROR_CODES.notAllowed)
      expect(ib.onOpenLocal).not.toHaveBeenCalled()
      ib.port.close()
    }
  })
  it('仅 main 全屏可 openLocal：按 (view, ext) 命中、同包/限额/禁递归校验', async () => {
    const b = await ready(openBridge({ displayMode: 'fullscreen', view: 'main', fileHandlers: [
      { view: 'doc', extensions: ['.xyz'], maxBytes: 2 }, { view: 'doc', extensions: ['.ppt'], maxBytes: 20 },
    ] }))
    b.port.postMessage({ jsonrpc: '2.0', id: 2, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.ppt', buffer: new ArrayBuffer(12) } })
    expect((await reply(b, 2)).result).toEqual({})
    b.port.postMessage({ jsonrpc: '2.0', id: 3, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.xyz', buffer: new ArrayBuffer(3) } })
    expect((await reply(b, 3)).error).toBeTruthy()
    for (const [id, view, name] of [[4, 'other', 'a.ppt'], [5, 'doc', 'a.txt']] as const) {
      b.port.postMessage({ jsonrpc: '2.0', id, method: APP_RPC_METHODS.fileOpenLocal, params: { view, name, buffer: new ArrayBuffer(1) } })
      expect((await reply(b, id)).error).toBeTruthy()
    }
    const rec = await ready(openBridge({ displayMode: 'fullscreen', view: 'main', fileHandlers: [{ view: 'main', extensions: ['.xyz'], maxBytes: 4 }] }))
    rec.port.postMessage({ jsonrpc: '2.0', id: 2, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'main', name: 'a.xyz', buffer: new ArrayBuffer(3) } })
    expect((await reply(rec, 2)).error).toBeTruthy(); expect(rec.onOpenLocal).not.toHaveBeenCalled()
  })
})
describe('appBridge 文件传输与关闭旧端口', () => {
  it('loadFile 显式 transfer 独立切片（转移后发送侧 byteLength 为 0），原件不受影响', async () => {
    const b = await ready(openBridge({ view: 'doc' }))
    const original = Uint8Array.from([9, 8, 7])
    const post = vi.spyOn(MessagePort.prototype, 'postMessage')
    b.bridge.loadFile({ name: 'a.xyz', size: 3, maxBytes: 10, mimeType: 'application/x-test', bytes: original })
    await vi.waitFor(() => expect(b.inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)).toBeTruthy())
    const message = b.inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)!
    expect([...new Uint8Array(message.params!.buffer as ArrayBuffer)]).toEqual([9, 8, 7])
    const transferCall = post.mock.calls.find((call) => (call[0] as { method?: string })?.method === APP_RPC_METHODS.fileLoad)!
    const transferred = transferCall[1] as unknown as Transferable[]
    expect(transferred).toHaveLength(1)
    expect((transferred[0] as ArrayBuffer).byteLength).toBe(0)
    expect([...original]).toEqual([9, 8, 7])
  })

describe('appBridge 关闭旧端口', () => {
  it('dispose 关闭端口并丢弃旧端口后续消息', async () => {
    const b = await ready(openBridge({ view: 'doc' })); b.bridge.dispose()
    b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileReady, params: {} })
    b.port.postMessage({ jsonrpc: '2.0', id: 9, method: APP_RPC_METHODS.openLink, params: { url: 'https://example.com' } })
    await new Promise((r) => setTimeout(r, 20))
    expect(b.onFileReady).not.toHaveBeenCalled(); expect(b.inbox.find((m) => m.id === 9)).toBeUndefined()
  })
})

})

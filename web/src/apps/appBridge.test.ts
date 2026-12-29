// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createAppBridge, type AppBridge } from './appBridge'
import { APP_ERROR_CODES, APP_RPC_METHODS } from '../wire/apps'
import type { PluginFileHandler } from '../wire/plugins'

interface Rpc { jsonrpc?: string; id?: number; method?: string; params?: Record<string, unknown>; result?: unknown; error?: { code: number; data?: Record<string, unknown> } }
let cleanup: (() => void) | null = null

function openBridge(over: Record<string, unknown> = {}) {
  const frame = document.createElement('iframe')
  document.body.appendChild(frame)
  const win = { postMessage: vi.fn() }
  Object.defineProperty(frame, 'contentWindow', { value: win, configurable: true })
  const onStatus = vi.fn()
  const onFileReady = vi.fn()
  const onFileFailed = vi.fn()
  const onOpenLocal = vi.fn()
  const api = { call: vi.fn(), getCall: vi.fn(), getState: vi.fn(async () => ({ state: null, maxBytes: 65536 })), putState: vi.fn(async () => ({ ok: true })) }
  const bridge: AppBridge = createAppBridge({
    frame, installId: 'ad_1', view: 'main', api, hostVersion: '0.55.0',
    context: () => ({ theme: 'light', locale: 'zh-CN', variables: {}, route: { path: '/', query: {} }, size: { width: 400, height: 300 } }),
    tools: () => [], confirm: async () => 'settled', navigate: vi.fn(), back: vi.fn(), hostOpen: vi.fn(() => null),
    openLink: async () => false, policyOff: vi.fn(), errorText: (code) => code, onStatus,
    onFileReady, onFileFailed, onOpenLocal,
    ...over,
  })
  const fromWindow = (data: Rpc, source: unknown = win) => window.dispatchEvent(new MessageEvent('message', { data: { jsonrpc: '2.0', ...data }, source: source as MessageEventSource }))
  fromWindow({ id: 1, method: APP_RPC_METHODS.initialize, params: {} })
  const port = win.postMessage.mock.calls[0][2][0] as MessagePort
  const inbox: Rpc[] = []
  port.onmessage = (e) => inbox.push(e.data as Rpc)
  cleanup = () => { bridge.dispose(); port.close(); frame.remove() }
  return { bridge, port, win, inbox, onStatus, onFileReady, onFileFailed, onOpenLocal, api, fromWindow }
}

async function ready(b: ReturnType<typeof openBridge>) {
  await vi.waitFor(() => expect(b.inbox.find((m) => m.id === 1)).toBeTruthy())
  b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.initialized })
  await vi.waitFor(() => expect(b.onStatus).toHaveBeenCalledWith('ready'))
}

const reply = async (b: ReturnType<typeof openBridge>, id: number) => {
  await vi.waitFor(() => expect(b.inbox.find((m) => m.id === id)).toBeTruthy())
  return b.inbox.find((m) => m.id === id)!
}

afterEach(() => { cleanup?.(); cleanup = null; document.body.innerHTML = '' })

describe('appBridge inline 文件预览门禁', () => {
  it('inline 禁 tools/call、set-view-state、navigate、host.open 与 openLocal，放行文件消息和外链', async () => {
    const handlers: PluginFileHandler[] = [{ view: 'doc', extensions: ['.xyz'], maxBytes: 4 }]
    const b = openBridge({ displayMode: 'inline', view: 'doc', fileHandlers: handlers })
    await ready(b)
    const init = b.inbox.find((m) => m.id === 1)!
    expect(init.result).toMatchObject({ hostContext: { displayMode: 'inline', 'com.lumenlan.kite/view': 'doc' } })
    expect((init.result as { hostCapabilities?: Record<string, unknown> }).hostCapabilities).not.toHaveProperty('serverTools')
    expect((init.result as { hostCapabilities?: Record<string, unknown> }).hostCapabilities).not.toHaveProperty('viewState')
    expect(b.api.getState).not.toHaveBeenCalled()
    for (const [id, method] of [
      [2, APP_RPC_METHODS.toolsCall], [3, APP_RPC_METHODS.setViewState], [4, APP_RPC_METHODS.navigate], [5, APP_RPC_METHODS.hostOpen],
    ] as const) {
      b.port.postMessage({ jsonrpc: '2.0', id, method, params: {} })
      const got = await reply(b, id)
      expect(got.error?.data?.code, method).toBe(APP_ERROR_CODES.notAllowed)
    }
    b.port.postMessage({ jsonrpc: '2.0', id: 6, method: APP_RPC_METHODS.openLink, params: { url: 'https://example.com' } })
    expect((await reply(b, 6)).result).toEqual({})
    b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileReady, params: {} })
    b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileFailed, params: { code: 'corrupt_file' } })
    await vi.waitFor(() => expect(b.onFileReady).toHaveBeenCalled())
    await vi.waitFor(() => expect(b.onFileFailed).toHaveBeenCalledWith('corrupt_file'))
    b.port.postMessage({ jsonrpc: '2.0', id: 7, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.xyz', buffer: new ArrayBuffer(2) } })
    expect((await reply(b, 7)).error?.data?.code).toBe(APP_ERROR_CODES.notAllowed)
    expect(b.onOpenLocal).not.toHaveBeenCalled()
    // 即使 view=main，inline 也绝不把 openLocal 放给应用。
    const inlineMain = openBridge({ displayMode: 'inline', view: 'main', fileHandlers: handlers })
    await ready(inlineMain)
    inlineMain.port.postMessage({ jsonrpc: '2.0', id: 8, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.xyz', buffer: new ArrayBuffer(2) } })
    expect((await reply(inlineMain, 8)).error?.data?.code).toBe(APP_ERROR_CODES.notAllowed)
    expect(inlineMain.onOpenLocal).not.toHaveBeenCalled()
  })

  it('仅 main 视图可 openLocal：同包声明、扩展名、maxBytes 与禁递归都校验', async () => {
    const handlers: PluginFileHandler[] = [{ view: 'doc', extensions: ['.xyz'], maxBytes: 4 }]
    const b = openBridge({ displayMode: 'fullscreen', view: 'main', fileHandlers: handlers })
    await ready(b)
    const okBuffer = Uint8Array.from([1, 2, 3, 4]).buffer
    b.port.postMessage({ jsonrpc: '2.0', id: 2, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.xyz', buffer: okBuffer } })
    expect((await reply(b, 2)).result).toEqual({})
    expect(b.onOpenLocal).toHaveBeenCalledTimes(1)
    expect(b.onOpenLocal.mock.calls[0]![0]).toMatchObject({ view: 'doc', name: 'a.xyz' })
    expect(b.onOpenLocal.mock.calls[0]![0].buffer.byteLength).toBe(4)
    // 超过 maxBytes
    b.port.postMessage({ jsonrpc: '2.0', id: 3, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.xyz', buffer: new ArrayBuffer(5) } })
    expect((await reply(b, 3)).error).toBeTruthy()
    // 非本包声明的视图 / 扩展名不符
    b.port.postMessage({ jsonrpc: '2.0', id: 4, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'other', name: 'a.xyz', buffer: new ArrayBuffer(1) } })
    expect((await reply(b, 4)).error).toBeTruthy()
    b.port.postMessage({ jsonrpc: '2.0', id: 5, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'doc', name: 'a.txt', buffer: new ArrayBuffer(1) } })
    expect((await reply(b, 5)).error).toBeTruthy()
    expect(b.onOpenLocal).toHaveBeenCalledTimes(1)
    // 递归打开自己也被拒
    const recursive = openBridge({ displayMode: 'fullscreen', view: 'main', fileHandlers: [{ view: 'main', extensions: ['.xyz'], maxBytes: 4 }] })
    await ready(recursive)
    recursive.port.postMessage({ jsonrpc: '2.0', id: 2, method: APP_RPC_METHODS.fileOpenLocal, params: { view: 'main', name: 'a.xyz', buffer: new ArrayBuffer(3) } })
    expect((await reply(recursive, 2)).error).toBeTruthy()
    expect(recursive.onOpenLocal).not.toHaveBeenCalled()
  })
})

describe('appBridge 文件传输与关闭旧端口', () => {
  it('loadFile 经端口转移独立切片，视图收到完整字节', async () => {
    const b = openBridge({ view: 'doc' })
    await ready(b)
    const original = Uint8Array.from([9, 8, 7])
    b.bridge.loadFile({ name: 'a.xyz', size: 3, maxBytes: 10, mimeType: 'application/x-test', bytes: original })
    await vi.waitFor(() => expect(b.inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)).toBeTruthy())
    const message = b.inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)!
    const buffer = message.params!.buffer as ArrayBuffer
    expect([...new Uint8Array(buffer)]).toEqual([9, 8, 7])
    expect(message.params).toMatchObject({ name: 'a.xyz', size: 3, maxBytes: 10, mimeType: 'application/x-test' })
    new Uint8Array(buffer)[0] = 0
    expect([...original]).toEqual([9, 8, 7])
  })

  it('dispose 关闭端口并丢弃旧端口后续消息', async () => {
    const b = openBridge({ view: 'doc' })
    await ready(b)
    b.bridge.dispose()
    b.port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileReady, params: {} })
    b.port.postMessage({ jsonrpc: '2.0', id: 9, method: APP_RPC_METHODS.openLink, params: { url: 'https://example.com' } })
    await new Promise((r) => setTimeout(r, 20))
    expect(b.onFileReady).not.toHaveBeenCalled()
    expect(b.inbox.find((m) => m.id === 9)).toBeUndefined()
  })
})

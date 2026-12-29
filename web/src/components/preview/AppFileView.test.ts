// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import AppFileView from './AppFileView.vue'
import { appsApi } from '../../api/apps'
import { APP_RPC_METHODS } from '../../wire/apps'
import { limitFrames } from '../../apps/frameLimit'

const gateOpen = vi.hoisted(() => vi.fn())
vi.mock('../../stores/linkGate', () => ({ useLinkGateStore: () => ({ open: gateOpen }) }))
vi.mock('../../apps/frameLimit', () => ({ limitFrames: vi.fn(async () => true) }))

interface Rpc { id?: number; method?: string; params?: Record<string, unknown>; result?: unknown; error?: { data?: { code?: string } } }
afterEach(() => { vi.restoreAllMocks(); gateOpen.mockReset(); document.body.innerHTML = '' })

describe('AppFileView 内联文件视图', () => {
  it('握手后发文件，外链只走宿主确认门禁且只放行 https', async () => {
    setActivePinia(createPinia())
    vi.spyOn(appsApi, 'openView').mockResolvedValue({ url: '/v1/apps/views/t1', expiresAt: '', sha256: '', version: '1.0.0' })
    const bytes = Uint8Array.from([4, 5, 6])
    const w = mount(AppFileView, {
      props: { installId: 'ad_1', view: 'doc', name: 'a.docx', bytes, maxBytes: 10, fileHandlers: [{ view: 'doc', extensions: ['.docx'], maxBytes: 10 }] },
      attachTo: document.body,
    })
    await vi.waitFor(() => expect(document.querySelector('iframe')).toBeTruthy(), { timeout: 3000 })
    const frame = document.querySelector('iframe') as HTMLIFrameElement
    const win = { postMessage: vi.fn() }
    Object.defineProperty(frame, 'contentWindow', { value: win, configurable: true })
    window.dispatchEvent(new MessageEvent('message', { data: { jsonrpc: '2.0', id: 1, method: 'ui/initialize', params: {} }, source: win as unknown as MessageEventSource }))
    await vi.waitFor(() => expect(win.postMessage.mock.calls.length).toBeGreaterThan(0), { timeout: 3000 })
    const port = win.postMessage.mock.calls[0][2][0] as MessagePort
    const inbox: Rpc[] = []
    port.onmessage = (e) => inbox.push(e.data as Rpc)
    await vi.waitFor(() => expect(inbox.find((m) => m.id === 1)).toBeTruthy(), { timeout: 3000 })
    port.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/initialized' })
    await vi.waitFor(() => expect(inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)).toBeTruthy(), { timeout: 3000 })
    const load = inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)!
    expect([...new Uint8Array(load.params!.buffer as ArrayBuffer)]).toEqual([4, 5, 6])
    expect(load.params).toMatchObject({ name: 'a.docx', size: 3, maxBytes: 10 })
    port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileReady, params: {} })
    await vi.waitFor(() => expect(w.emitted('ready')).toBeTruthy(), { timeout: 3000 })
    const winOpen = vi.spyOn(window, 'open').mockImplementation(() => null)
    port.postMessage({ jsonrpc: '2.0', id: 2, method: APP_RPC_METHODS.openLink, params: { url: 'https://example.com/a' } })
    await vi.waitFor(() => expect(inbox.find((m) => m.id === 2)).toBeTruthy(), { timeout: 3000 })
    expect(inbox.find((m) => m.id === 2)!.result).toEqual({})
    expect(gateOpen).toHaveBeenCalledWith('https://example.com/a', expect.anything())
    expect(winOpen).not.toHaveBeenCalled()
    port.postMessage({ jsonrpc: '2.0', id: 3, method: APP_RPC_METHODS.openLink, params: { url: 'http://example.com/b' } })
    await vi.waitFor(() => expect(inbox.find((m) => m.id === 3)).toBeTruthy(), { timeout: 3000 })
    expect(inbox.find((m) => m.id === 3)!.error).toBeTruthy()
    expect(gateOpen).toHaveBeenCalledTimes(1)
    port.close()
    w.unmount()
    await flushPromises()
  })
  it('limitFrames 拒绝时失败且不挂 iframe', async () => {
    setActivePinia(createPinia())
    vi.spyOn(appsApi, 'openView').mockResolvedValue({ url: '/v1/apps/views/t1', expiresAt: '', sha256: '', version: '1.0.0' })
    vi.mocked(limitFrames).mockResolvedValueOnce(false)
    const w = mount(AppFileView, {
      props: { installId: 'ad_1', view: 'doc', name: 'a.docx', bytes: new Uint8Array([1]), maxBytes: 10, fileHandlers: [] },
      attachTo: document.body,
    })
    await vi.waitFor(() => expect(w.emitted('failed')).toBeTruthy(), { timeout: 3000 })
    expect(w.emitted('failed')![0]).toEqual(['failed'])
    expect(document.querySelector('iframe')).toBeNull()
    w.unmount()
  })

})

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
async function mountView(props: Record<string, unknown>) {
  setActivePinia(createPinia())
  vi.spyOn(appsApi, 'openView').mockResolvedValue({ url: '/v1/apps/views/t1', expiresAt: '', sha256: '', version: '1.0.0' })
  const w = mount(AppFileView, { props: { installId: 'ad_1', view: 'doc', name: 'a.docx', bytes: new Uint8Array([4, 5, 6]), maxBytes: 10, ...props } as never, attachTo: document.body })
  await vi.waitFor(() => expect(document.querySelector('iframe')).toBeTruthy(), { timeout: 3000 })
  const win = { postMessage: vi.fn() }
  Object.defineProperty(document.querySelector('iframe')!, 'contentWindow', { value: win, configurable: true })
  window.dispatchEvent(new MessageEvent('message', { data: { jsonrpc: '2.0', id: 1, method: 'ui/initialize', params: {} }, source: win as unknown as MessageEventSource }))
  await vi.waitFor(() => expect(win.postMessage.mock.calls.length).toBeGreaterThan(0), { timeout: 3000 })
  const port = win.postMessage.mock.calls[0][2][0] as MessagePort
  const inbox: Rpc[] = []
  port.onmessage = (e) => inbox.push(e.data as Rpc)
  await vi.waitFor(() => expect(inbox.find((m) => m.id === 1)).toBeTruthy(), { timeout: 3000 })
  port.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/initialized' })
  return { w, win, port, inbox }
}
const fileLoad = (inbox: Rpc[]) => inbox.find((m) => m.method === APP_RPC_METHODS.fileLoad)
describe('AppFileView 内联文件视图', () => {
  it('握手后发文件，外链只走宿主确认门禁且只放行 https', async () => {
    const { w, port, inbox } = await mountView({ view: 'doc', name: 'a.docx', fileHandlers: [{ view: 'doc', extensions: ['.docx'], maxBytes: 10 }] })
    await vi.waitFor(() => expect(fileLoad(inbox)).toBeTruthy(), { timeout: 3000 })
    const load = fileLoad(inbox)!
    expect([...new Uint8Array(load.params!.buffer as ArrayBuffer)]).toEqual([4, 5, 6])
    port.postMessage({ jsonrpc: '2.0', method: APP_RPC_METHODS.fileReady, params: {} })
    await vi.waitFor(() => expect(w.emitted('ready')).toBeTruthy(), { timeout: 3000 })
    vi.spyOn(window, 'open').mockImplementation(() => null)
    port.postMessage({ jsonrpc: '2.0', id: 2, method: APP_RPC_METHODS.openLink, params: { url: 'https://example.com/a' } })
    await vi.waitFor(() => expect(inbox.find((m) => m.id === 2)).toBeTruthy(), { timeout: 3000 })
    expect(inbox.find((m) => m.id === 2)!.result).toEqual({})
    expect(gateOpen).toHaveBeenCalledWith('https://example.com/a', expect.anything())
    port.postMessage({ jsonrpc: '2.0', id: 3, method: APP_RPC_METHODS.openLink, params: { url: 'http://example.com/b' } })
    await vi.waitFor(() => expect(inbox.find((m) => m.id === 3)).toBeTruthy(), { timeout: 3000 })
    expect(inbox.find((m) => m.id === 3)!.error).toBeTruthy()
    port.close()
    w.unmount()
    await flushPromises()
  })
  it('main 作为唯一 fileHandler 时也交付文件；limitFrames 拒绝时不挂 iframe', async () => {
    const { w, port, inbox } = await mountView({ view: 'main', name: 'a.docx', fileHandlers: [{ view: 'main', extensions: ['.docx'], maxBytes: 10 }] })
    await vi.waitFor(() => expect(fileLoad(inbox)).toBeTruthy(), { timeout: 3000 })
    expect(fileLoad(inbox)!.params).toMatchObject({ name: 'a.docx', size: 3, maxBytes: 10 })
    port.close()
    w.unmount()
    vi.mocked(limitFrames).mockResolvedValueOnce(false)
    const denied = mount(AppFileView, {
      props: { installId: 'ad_1', view: 'doc', name: 'a.docx', bytes: new Uint8Array([1]), maxBytes: 10, fileHandlers: [] },
      attachTo: document.body,
    })
    await vi.waitFor(() => expect(denied.emitted('failed')).toBeTruthy(), { timeout: 3000 })
    expect(document.querySelector('iframe')).toBeNull()
    denied.unmount()
  })
})

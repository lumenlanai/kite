import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { defineComponent, h, ref } from 'vue'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { applyHostContext, createKiteApp, KiteAppError, type HostLink } from './src/kiteApp'
import { PortTransport } from './src/portTransport'
import { METHODS, ROUTE_KEY, type JsonRpcMessage } from './src/protocol'
import { APP_RPC_METHODS } from '../../src/wire/apps'
import KRail from './src/components/KRail.vue'
import KRailItem from './src/components/KRailItem.vue'
import KTable from './src/components/KTable.vue'

// 样式表按文本读（vitest 对 css 的 ?raw 可能给空串）
const tokens = readFileSync(resolve(process.cwd(), 'packages/kite-app-ui/src/tokens.css'), 'utf8')

function fakeHost() {
  let push: (method: string, params: unknown) => void = () => {}
  const context = { theme: 'dark', locale: 'zh-CN', styles: { variables: { '--color-text-primary': '#111111' } }, [ROUTE_KEY]: { path: '/x', query: { a: '1' } } }
  const link: HostLink = {
    request: vi.fn(async (method: string) => (method === METHODS.initialize ? { hostContext: context } : {})),
    notify: vi.fn(),
    onNotification: (handler) => { push = handler },
    close: vi.fn(),
  }
  return { link, push: (method: string, params: unknown) => push(method, params) }
}

describe('kite-app-ui', () => {
  it('令牌：每个 --k-* 都带标准变量回退；宿主给了变量就写到根元素', () => {
    const palette = [...tokens.matchAll(/(--k-[a-z0-9-]+):\s*([^;]+);/g)].filter(([, name]) => !/^--k-(s-|fs-|z-|ease-|scrim|scrollbar)/.test(name))
    expect(palette.length).toBeGreaterThan(60)
    for (const [, name, value] of palette) expect(value, name).toMatch(/^var\(--[a-z-]+, .+\)$/)
    // 没有宿主变量时的默认值取自云鸢当前的浅色与深色主题：页面底 #F4F7FA / #121A26
    expect([...tokens.matchAll(/--k-bg: var\(--color-background-primary, (#[0-9A-F]+)\)/g)].map((m) => m[1])).toEqual(['#F4F7FA', '#121A26'])
    applyHostContext({ styles: { variables: { '--color-background-primary': '#010203', color: 'red' } } })
    expect(document.documentElement.style.getPropertyValue('--color-background-primary')).toBe('#010203')
    expect(document.documentElement.style.getPropertyValue('color')).toBe('')
    document.documentElement.removeAttribute('style')
  })

  it('客户端：握手后写变量、主题、语言，host-context-changed 后更新，地址交给 onRoute', async () => {
    const { link, push } = fakeHost()
    const app = createKiteApp(link)
    const routes: string[] = []
    app.onRoute((r) => routes.push(`${r.path}?${new URLSearchParams(r.query)}`))
    const init = await app.ready
    const root = document.documentElement
    expect(init.hostContext.theme).toBe('dark')
    expect([root.getAttribute('data-theme'), root.getAttribute('lang'), root.getAttribute('data-kite-ui')]).toEqual(['dark', 'zh-CN', '0.55.0'])
    expect(root.style.getPropertyValue('--color-text-primary')).toBe('#111111')
    expect(link.notify).toHaveBeenCalledWith(APP_RPC_METHODS.initialized)
    push(APP_RPC_METHODS.hostContextChanged, { theme: 'light', locale: 'en-US', styles: { variables: { '--color-text-primary': '#222222' } }, [ROUTE_KEY]: { path: '/y', query: {} } })
    expect([root.getAttribute('data-theme'), root.getAttribute('lang'), app.theme, app.locale]).toEqual(['light', 'en-US', 'light', 'en-US'])
    expect(root.style.getPropertyValue('--color-text-primary')).toBe('#222222')
    expect(routes).toEqual(['/x?a=1', '/y?'])
    // 运行更新：只报版本变新的；连接断过叫一次重取
    const heard: unknown[] = []
    app.onRuns((runs, resync) => heard.push([runs.length, resync]))
    for (const patch of [{ runs: [{ runId: 'rn_1', rev: 2, state: 'running' }] }, { theme: 'light', runsSync: 1 }]) push(APP_RPC_METHODS.hostContextChanged, patch)
    expect(heard).toEqual([[1, false], [0, true]])
    // 内容变化：一次听一类；页面在后台时只记下，回到前台合成一次；全部重读盖过具体编号
    const told: unknown[] = []
    const off = app.onChange('debug', (ids) => told.push(ids))
    const change = (n: number, ids: string[]) => push(APP_RPC_METHODS.hostContextChanged, { changes: { debug: { n, ids }, fleet: { n, ids: [] } } })
    change(1, ['t1'])
    change(1, [])
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true)
    change(2, ['t2'])
    change(3, ['t3'])
    expect(told).toEqual([['t1']])
    hidden.mockReturnValue(false)
    document.dispatchEvent(new Event('visibilitychange'))
    expect(told).toEqual([['t1'], ['t2', 't3']])
    change(4, [])
    off()
    change(5, ['t5'])
    expect(told).toEqual([['t1'], ['t2', 't3'], []])
    hidden.mockRestore()
    await app.back({ path: '/list' })
    expect(link.request).toHaveBeenLastCalledWith('kite/back', { fallback: { path: '/list', query: {} } })
    const detail = { source: 'plugin', message: '不能这样写' }
    expect(new KiteAppError('failed', 'invalid_params', -32008, { detail }).detail).toEqual(detail)
    root.removeAttribute('style')
  })

  it('握手没完成前的请求先等着：宿主收到 initialized 之后才发出，结果照常返回；握手失败就跟着失败', async () => {
    const sent: string[] = []
    const settle: { ok: (value: unknown) => void; fail: (error: Error) => void }[] = []
    const slowHost = (): HostLink => ({
      request: (method) => {
        sent.push(method)
        if (method === METHODS.initialize) return new Promise((ok, fail) => settle.push({ ok, fail }))
        return Promise.resolve({ structuredContent: { items: [1] } })
      },
      notify: (method) => { sent.push(method) },
      onNotification: () => {},
      close: () => {},
    })
    const app = createKiteApp(slowHost())
    const early = [app.callTool('list'), app.callJSON('list'), app.navigate({ path: '/a' }), app.saveState({ a: 1 }), app.openLink('https://example.com')]
    await new Promise((resolve) => setTimeout(resolve))
    expect(sent).toEqual([METHODS.initialize])
    settle[0]!.ok({ hostContext: {} })
    expect((await Promise.all(early)).slice(0, 2)).toEqual([{ structuredContent: { items: [1] } }, { items: [1] }])
    expect(sent).toEqual([METHODS.initialize, METHODS.initialized, METHODS.toolsCall, METHODS.toolsCall, METHODS.navigate, METHODS.setViewState, METHODS.openLink])

    sent.length = 0
    const broken = createKiteApp(slowHost())
    const failed = [expect(broken.ready).rejects.toThrow('refused'), expect(broken.callTool('list')).rejects.toThrow('refused')]
    settle[1]!.fail(new Error('refused'))
    await Promise.all(failed)
    expect(sent).toEqual([METHODS.initialize])
  })

  it('左栏：选中块与亮珠随选中项移动', async () => {
    const wrapper = mount(defineComponent({
      setup() {
        const sel = ref('a')
        return () => h(KRail, { modelValue: sel.value, 'onUpdate:modelValue': (v: string) => { sel.value = v } },
          () => [h(KRailItem, { value: 'a' }, () => 'A'), h(KRailItem, { value: 'b' }, () => 'B')])
      },
    }), { attachTo: document.body })
    const item = (key: string) => wrapper.find(`[data-key="${key}"]`)
    for (const [key, top] of [['a', 0], ['b', 80]] as const) {
      Object.defineProperty(item(key).element, 'offsetTop', { value: top })
      Object.defineProperty(item(key).element, 'offsetHeight', { value: 36 })
    }
    const ind = wrapper.find('[data-testid="k-rail-ind"]').element as HTMLElement
    const bead = wrapper.find('.k-rail-bead').element as HTMLElement
    expect(item('a').classes()).toContain('is-on')
    await item('b').trigger('click')
    expect(item('b').classes()).toContain('is-on')
    expect(item('a').classes()).not.toContain('is-on')
    expect([ind.style.opacity, ind.style.height, ind.style.transform]).toEqual(['1', '36px', 'translateY(80px)'])
    expect(bead.style.transform).toBe('translateY(95px)')
    wrapper.unmount()
  })

  it('表格：滚到底只取一次下一页；能点的行也能用键盘打开', async () => {
    const columns = [{ key: 'name', label: 'Name' }]
    const rows = Array.from({ length: 30 }, (_, i) => ({ id: String(i), name: `row ${i}` }))
    const wrapper = mount(KTable, { props: { columns, rows, hasMore: true } })
    const scroller = wrapper.find('[data-testid="k-table-scroll"]')
    for (const [name, value] of [['clientHeight', 300], ['scrollHeight', 1000], ['scrollTop', 700]] as const) {
      Object.defineProperty(scroller.element, name, { value, configurable: true })
    }
    await scroller.trigger('scroll')
    await scroller.trigger('scroll')
    expect(wrapper.emitted('more')).toHaveLength(1)
    await wrapper.setProps({ rows: [...rows, { id: '30', name: 'row 30' }] })
    await scroller.trigger('scroll')
    expect(wrapper.emitted('more')).toHaveLength(2)
    expect(wrapper.findAll('[data-testid="k-table-row"]')).toHaveLength(31)
    // 行能点时用键盘也能走到、按回车触发一次；不能点的行不可聚焦，回车没有反应
    const row = wrapper.find('[data-testid="k-table-row"]')
    expect(row.attributes('tabindex')).toBeUndefined()
    await row.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('rowClick')).toBeUndefined()
    await wrapper.setProps({ clickable: true })
    expect(row.attributes('tabindex')).toBe('0')
    // 同一次按键不再落到打开后得到焦点的按钮上
    expect(row.element.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', cancelable: true }))).toBe(false)
    await row.trigger('keydown', { key: 'Enter', repeat: true })
    expect(wrapper.emitted('rowClick')).toEqual([[rows[0]]])
  })

  it('端口传输：只经端口收发，窗口上不发数据；协议常量与宿主一致', async () => {
    const channel = new MessageChannel()
    const windowPost = vi.spyOn(window, 'postMessage')
    const transport = new PortTransport(channel.port1)
    const received: JsonRpcMessage[] = []
    transport.onmessage = (message) => received.push(message)
    await transport.start()
    const atOtherEnd = new Promise<unknown>((resolve) => { channel.port2.onmessage = (event) => resolve(event.data) })
    await transport.send({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'x' } })
    expect(await atOtherEnd).toEqual({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'x' } })
    channel.port2.postMessage({ jsonrpc: '2.0', id: 1, result: { ok: true } })
    await vi.waitFor(() => expect(received).toEqual([{ jsonrpc: '2.0', id: 1, result: { ok: true } }]))
    expect(windowPost).not.toHaveBeenCalled()
    await transport.close()
    await expect(transport.send({ jsonrpc: '2.0', method: 'x' })).rejects.toThrow()
    channel.port2.close()
    expect(METHODS).toEqual(APP_RPC_METHODS)
  })

  it('端口传输：显式透传 transfer，关闭后拒收旧端口消息', async () => {
    const channel = new MessageChannel()
    const transport = new PortTransport(channel.port1)
    const received: JsonRpcMessage[] = []
    transport.onmessage = (message) => received.push(message)
    await transport.start()
    const incoming = new Promise<MessageEvent>((resolve) => { channel.port2.onmessage = (event) => resolve(event) })
    const buffer = new ArrayBuffer(4)
    new Uint8Array(buffer).set([1, 2, 3, 4])
    await transport.send({ jsonrpc: '2.0', method: METHODS.fileLoad, params: { buffer } }, { transfer: [buffer] })
    const event = await incoming
    expect((event.data as { params: { buffer: ArrayBuffer } }).params.buffer.byteLength).toBe(4)
    expect(buffer.byteLength).toBe(0)
    await transport.close()
    // 旧端口关闭后，再往它发的回复不会再交给已摘掉的处理函数。
    channel.port2.postMessage({ jsonrpc: '2.0', id: 9, result: {} })
    await new Promise((r) => setTimeout(r, 20))
    expect(received).toEqual([])
    channel.port2.close()
  })

  it('客户端：kite/file.load 经端口收文件，可回 ready/failed 与 openLocal', async () => {
    const { link, push } = fakeHost()
    const app = createKiteApp(link)
    await app.ready
    const got: { name: string; size: number; text: string }[] = []
    const stop = app.onFileLoad((file) => {
      expect(file.maxBytes).toBe(1024)
      got.push({ name: file.name, size: file.size, text: new TextDecoder().decode(file.buffer) })
    })
    const buffer = new TextEncoder().encode('file body').buffer
    push(METHODS.fileLoad, { name: 'a.xyz', size: buffer.byteLength, maxBytes: 1024, buffer })
    expect(got).toEqual([{ name: 'a.xyz', size: 9, text: 'file body' }])
    stop()
    app.fileReady(); app.fileFailed('corrupt_file')
    expect(vi.mocked(link.notify)).toHaveBeenCalledWith(METHODS.fileReady, {})
    expect(vi.mocked(link.notify)).toHaveBeenCalledWith(METHODS.fileFailed, { code: 'corrupt_file' })
    const local = new TextEncoder().encode('local').buffer
    await app.openLocal({ view: 'doc', name: 'b.xyz', buffer: local })
    expect(vi.mocked(link.request)).toHaveBeenLastCalledWith(METHODS.fileOpenLocal, { view: 'doc', name: 'b.xyz', mimeType: undefined, buffer: local }, { transfer: [local] })
  })

})

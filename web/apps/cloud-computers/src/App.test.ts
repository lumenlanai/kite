// @vitest-environment jsdom
import { afterEach, expect, it } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, KiteAppError, type HostLink } from '../../../packages/kite-app-ui/src'
import { dismissToast, toastItems } from '../../../packages/kite-app-ui/src/toast'
import App from './App.vue'
import type { Computer } from './computers'

const computer = (id: string, state: string, over: Partial<Computer> = {}): Computer => ({ containerId: id, name: `电脑 ${id}`, agent: 'codex', channel: 'platform', purpose: 'interactive', state, ...over })
const ALL = ['starting', 'running', 'idle', 'saving', 'stopped', 'archived', 'start_failed'].map((s) => computer(s, s))
const h = { list: ALL, calls: [] as { name: string; args: Record<string, unknown> }[], opens: [] as Record<string, unknown>[], links: [] as string[], fail: {} as Record<string, string>, wait: undefined as Promise<void> | undefined }
let page: VueWrapper
let notify: (method: string, params: unknown) => void

const link: HostLink = {
  async request(method, params) {
    const body = (params ?? {}) as Record<string, unknown>
    if (method === 'ui/initialize') return { hostContext: { locale: 'zh-CN' } }
    if (method === 'kite/host.open') { h.opens.push(body); return { changed: body.target === 'container.start' } }
    if (method === 'ui/open-link') { h.links.push(String(body.url)); return {} }
    if (method !== 'tools/call') return {}
    const name = String(body.name)
    const args = body.arguments as Record<string, unknown>
    h.calls.push({ name, args })
    await h.wait
    // 工具自己的错误码由宿主放在 toolCode 里，宿主的码直接在 code 上。
    const code = h.fail[name]
    if (code) throw code === 'decision_deferred' ? new KiteAppError('', code, -32002, { code }) : new KiteAppError('', 'app_tool_failed', -32008, { code: 'app_tool_failed', toolCode: code })
    if (name === 'kite_list_containers') return { structuredContent: { containers: h.list } }
    if (name === 'kite_export_container') return { structuredContent: { url: 'https://files.example/a.zip' } }
    return { structuredContent: { container: h.list.find((c) => c.containerId === args.containerId) } }
  },
  notify() {},
  onNotification(handler) { notify = handler },
  close() {},
}
async function start(list = ALL) {
  h.list = list
  page = mount(App, { props: { app: createKiteApp(link) }, attachTo: document.body })
  await flushPromises()
}
const get = (id: string) => page.get(`[data-testid="${id}"]`)
const has = (id: string) => page.find(`[data-testid="${id}"]`).exists()
const rowsOf = () => page.findAll('[data-testid="k-table-row"]')
const names = () => h.calls.map((c) => c.name)
const click = async (id: string) => { await get(id).trigger('click'); await flushPromises() }
const toasts = () => toastItems.value.map((x) => x.message)
afterEach(() => { page.unmount(); toastItems.value.forEach((x) => dismissToast(x.id)); Object.assign(h, { calls: [], opens: [], links: [], fail: {}, wait: undefined }) })

it('首屏只读一次列表；点开一行才读那一台', async () => {
  await start()
  expect(h.calls).toEqual([{ name: 'kite_list_containers', args: {} }])
  await rowsOf()[4].trigger('click')
  await flushPromises()
  expect(h.calls.slice(1)).toEqual([{ name: 'kite_get_container', args: { containerId: 'stopped' } }])
  expect(get('cc-facts').text()).toContain('平台提供')
})

it.each([
  ['starting', '正在开机', ['改名']],
  ['running', '已开机', ['关机', '重启', '改名']],
  ['idle', '已开机', ['关机', '重启', '改名']],
  ['saving', '正在保存', ['改名']],
  ['stopped', '已关机', ['开机', '改名', '导出', '删除']],
  ['archived', '已归档', ['恢复', '导出', '删除']],
  ['start_failed', '已关机', ['刷新']],
])('%s 显示为「%s」，行菜单与抽屉只出能做的', async (state, label, ops) => {
  await start([computer('a', state)])
  expect(rowsOf()[0].text()).toContain(label)
  await click('cc-more')
  expect(get('cc-menu').findAll('button').map((b) => b.text())).toEqual(ops)
  await rowsOf()[0].trigger('click')
  expect(get('cc-drawer').findAll('footer button').map((b) => b.text())).toEqual(ops)
  expect(page.text()).not.toMatch(/start_failed|kite_/)
})

it('没有云电脑服务时整屏空态，不出新建；去设备页交给宿主', async () => {
  h.fail.kite_list_containers = 'mcp_tool_unknown'
  await start()
  expect(get('cc-no-service').text()).toContain('没有可用的云电脑服务')
  expect(has('cc-new')).toBe(false)
  await click('cc-devices')
  expect(h.opens).toEqual([{ target: 'device' }])
})

it('开机与新建走宿主目标，不调开机与新建工具', async () => {
  await start([computer('a', 'stopped')])
  await click('cc-more')
  await click('cc-menu-start')
  await click('cc-new')
  expect(h.opens).toEqual([{ target: 'container.start', id: 'a' }, { target: 'container.new' }])
  expect(names()).toEqual(['kite_list_containers', 'kite_get_container'])
})

it('操作前、进行中、做完，行的结构不变，页面里不多出提示条', async () => {
  await start([computer('a', 'running'), computer('b', 'stopped')])
  const shape = () => [page.get('.cc-body').element.children.length, ...rowsOf().map((r) => [r.element.children.length, r.element.querySelectorAll('*').length])]
  const before = shape()
  let release = () => {}
  h.wait = new Promise((r) => { release = r })
  await click('cc-more')
  await click('cc-menu-stop')
  expect(shape()).toEqual(before)
  h.list = [computer('a', 'saving'), computer('b', 'stopped')]
  release()
  await flushPromises()
  expect(rowsOf()[0].text()).toContain('正在保存')
  expect(shape()).toEqual(before)
})

it('点「稍后」只弹浮层，状态不变；失败按原因说话，不出错误码', async () => {
  h.fail = { kite_remove_container: 'decision_deferred', kite_export_container: 'not_found' }
  await start([computer('a', 'stopped')])
  await click('cc-more')
  await click('cc-menu-remove')
  expect(toasts()).toEqual(['已放进“等你决定”'])
  expect(rowsOf()[0].text()).toContain('已关机')
  await click('cc-more')
  await click('cc-menu-export')
  expect(toasts()[1]).toBe('还没有可以导出的文件')
})

it('导出地址交给宿主打开；改名在弹框里做，重名时弹框不关', async () => {
  await start([computer('a', 'stopped')])
  await click('cc-more')
  await click('cc-menu-export')
  expect(h.links).toEqual(['https://files.example/a.zip'])
  await click('cc-more')
  await click('cc-menu-rename')
  await get('cc-rename-input').setValue(' 写作助手 ')
  h.fail.kite_rename_container = 'container_name_taken'
  await click('cc-rename-save')
  expect(toasts()).toEqual(['已经有一台叫这个名字了'])
  h.fail = {}
  await click('cc-rename-save')
  expect(h.calls.filter((c) => c.name === 'kite_rename_container').at(-1)!.args).toEqual({ containerId: 'a', name: '写作助手' })
  expect(has('k-dialog')).toBe(false)
})

it('有编号只重读那一台，没有编号重读列表；删掉的从列表消失', async () => {
  await start([computer('a', 'running'), computer('b', 'stopped')])
  const push = async (n: number, ids: string[]) => { notify('ui/notifications/host-context-changed', { changes: { container: { n, ids } } }); await flushPromises() }
  h.list = [computer('a', 'running'), computer('b', 'released')]
  await push(1, ['b'])
  expect(h.calls.slice(1)).toEqual([{ name: 'kite_get_container', args: { containerId: 'b' } }])
  expect(rowsOf()).toHaveLength(1)
  await push(2, [])
  expect(names().slice(2)).toEqual(['kite_list_containers'])
})

it('超过 100 台先列 100 行，点「显示更多」再出其余', async () => {
  await start(Array.from({ length: 130 }, (_, i) => computer(`c${i}`, 'stopped')))
  expect(rowsOf()).toHaveLength(100)
  await click('cc-show-more')
  expect(rowsOf()).toHaveLength(130)
  expect(h.calls).toHaveLength(1)
})

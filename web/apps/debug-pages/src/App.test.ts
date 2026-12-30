// @vitest-environment jsdom
import { afterEach, expect, it } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, KiteAppError, type HostLink } from '../../../packages/kite-app-ui/src'
import { dismissToast, toastItems } from '../../../packages/kite-app-ui/src/toast'
import App from './App.vue'
import type { Page } from './pages'

type Args = Record<string, unknown>
const soon = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString()
const WAITING: Page = { id: 'vw_1', machine: '书房台式机', machineId: 'm1', agent: 'Claude', port: 5173, path: '/login', title: '登录页改版', requestedAt: soon(-3), reviewFocus: { items: [{ text: '手机宽度下按钮有没有换行', path: '/login?w=390' }] } }
const OPEN: Page = { id: 'tn_1', requestId: 'vw_opened', machine: '书房台式机', machineId: 'm1', agent: 'Codex', port: 3000, title: '官网预览', openedAt: soon(-10), expiresAt: soon(41.5) }
const past = (n: number, over: Partial<Page> = {}): Page => ({ id: `vw_old${n}`, machine: '笔记本', machineId: 'm2', port: 4000 + n, title: `旧页 ${n}`, handledAt: soon(-60 - n), outcome: 'opened', ...over })
const FIRST = { groups: ['waiting', 'open'] }
const h = {
  waiting: [WAITING], open: [OPEN], ended: Array.from({ length: 50 }, (_, i) => past(i)), route: {} as Record<string, string>,
  calls: [] as { name: string; args: Args }[], opens: [] as Args[], fail: {} as Record<string, string>, changed: false,
}
const fresh = { ...h }
let page: VueWrapper
let notify: (method: string, params: unknown) => void

const link: HostLink = {
  async request(method, params) {
    const body = (params ?? {}) as Args
    if (method === 'ui/initialize') return { hostContext: { locale: 'zh-CN', timeZone: 'Asia/Shanghai', 'com.lumenlan.kite/route': { path: '/', query: h.route } } }
    if (method === 'kite/host.open') { h.opens.push(body); return { changed: h.changed } }
    if (method !== 'tools/call') return {}
    const name = String(body.name)
    const args = body.arguments as Args
    h.calls.push({ name, args })
    // 工具自己的错误码由宿主放在 toolCode 里，宿主的码直接在 code 上。
    const code = h.fail[name]
    if (code) throw code.startsWith('app_') ? new KiteAppError('', code, -32001, { code }) : new KiteAppError('', 'mcp_tool_failed', -32008, { code: 'mcp_tool_failed', toolCode: code })
    if (name === 'kite_renew_debug_page') return { structuredContent: { pageId: args.pageId, expiresAt: '2030-01-01T04:30:00Z' } }
    if (name !== 'kite_list_debug_pages') return { structuredContent: {} }
    const groups = args.groups as string[]
    if (!groups.includes('ended')) return { structuredContent: { waiting: h.waiting, open: h.open, ended: [] } }
    const from = Number(args.after ?? 0)
    const to = from + Number(args.limit)
    return { structuredContent: { waiting: [], open: [], ended: h.ended.slice(from, to), ...(to < h.ended.length ? { nextAfter: String(to) } : {}) } }
  },
  notify() {},
  onNotification(handler) { notify = handler },
  close() {},
}
const settle = async () => { for (let i = 0; i < 4; i++) await flushPromises() }
async function start() {
  page = mount(App, { props: { app: createKiteApp(link) }, attachTo: document.body })
  await settle()
}
const has = (id: string) => page.find(`[data-testid="${id}"]`).exists()
const click = async (id: string) => { await page.get(`[data-testid="${id}"]`).trigger('click'); await settle() }
const names = (group: string) => page.findAll(`[data-group="${group}"]`).map((x) => x.get('b').text())
const lists = () => h.calls.filter((c) => c.name === 'kite_list_debug_pages').map((c) => c.args)
const toasts = () => toastItems.value.map((x) => x.message)
const title = () => page.get('[data-testid="k-main-title"]').text()
let version = 0
const announce = async () => { notify('ui/notifications/host-context-changed', { changes: { debug: { n: ++version, ids: ['tn_1'] } } }); await settle() }
afterEach(() => { page.unmount(); toastItems.value.forEach((x) => dismissToast(x.id)); Object.assign(h, fresh, { calls: [], opens: [], fail: {} }) })

it('首屏只调一次且不含「已结束」；点选不再请求', async () => {
  await start()
  expect(h.calls).toEqual([{ name: 'kite_list_debug_pages', args: FIRST }])
  expect([names('waiting'), names('open'), names('ended')]).toEqual([['登录页改版'], ['官网预览'], []])
  expect(page.get('[data-testid="dp-detail"]').text()).toContain('Claude · 书房台式机 · 3 分钟前')
  expect(page.get('[data-testid="dp-focus"]').text()).toContain('手机宽度下按钮有没有换行')
  await page.get('[data-key="tn_1"]').trigger('click')
  expect(page.get('[data-testid="dp-detail"]').text()).toContain('还剩 42 分钟')
  expect(h.calls).toHaveLength(1)
})

it('展开「已结束」才取，滚到底按 nextAfter 翻页，满 50 条停止', async () => {
  await start()
  await click('dp-ended')
  expect(lists().slice(1)).toEqual([{ groups: ['ended'], limit: 20 }])
  const box = page.get('.k-rail-scroll')
  Object.defineProperties(box.element, { clientHeight: { value: 400 }, scrollHeight: { value: 400 } })
  for (let i = 0; i < 4; i++) { await box.trigger('scroll'); await settle() }
  expect(lists().slice(2)).toEqual([{ groups: ['ended'], limit: 20, after: '20' }, { groups: ['ended'], limit: 20, after: '40' }])
  expect(names('ended')).toHaveLength(50)
})

it('内容变了只重读一次首屏；「已结束」展开过才一起重读，条数不缩短', async () => {
  await start()
  await announce()
  expect(lists()).toEqual([FIRST, FIRST])
  await click('dp-ended')
  await announce()
  expect(lists().slice(3)).toEqual([FIRST, { groups: ['ended'], limit: 20 }])
})

it('提示出现前后，列表与详情的结构和各行内容不变；提示在浮层里', async () => {
  await start()
  await page.get('[data-key="tn_1"]').trigger('click')
  h.fail.kite_renew_debug_page = 'machine.offline'
  // 选中条的过渡样式首帧后才放开，与提示无关，不参与比较。
  const shell = () => page.get('[data-testid="k-shell"]').html().replace(/transition: none; /g, '')
  const before = shell()
  await click('dp-do-renew')
  expect(toasts()).toEqual(['这台电脑不在线'])
  expect(shell()).toBe(before)
  expect(page.get('[data-testid="k-shell"]').find('[data-testid="k-toast"]').exists()).toBe(false)
})

it('延长、关闭、不用看了走工具；打开、复制、新开交给云鸢', async () => {
  await start()
  await page.get('[data-key="tn_1"]').trigger('click')
  await click('dp-do-renew')
  await click('dp-do-copy')
  await click('dp-do-open')
  await click('dp-do-close')
  expect(names('open')).toEqual([])
  await page.get('[data-testid="dp-focus"] button').trigger('click')
  await settle()
  await click('dp-new')
  await click('dp-do-dismiss')
  expect(h.calls.slice(1)).toEqual([
    { name: 'kite_renew_debug_page', args: { pageId: 'tn_1' } },
    { name: 'kite_close_debug_page', args: { pageId: 'tn_1' } },
    { name: 'kite_dismiss_debug_request', args: { requestId: 'vw_1' } },
  ])
  expect(h.opens).toEqual([{ target: 'debug.copy', id: 'tn_1' }, { target: 'debug.open', id: 'tn_1' }, { target: 'debug.open', id: 'vw_1', path: '/login?w=390' }, { target: 'debug.new' }])
  expect(toasts()).toEqual(['已延长到 12:30', '已关闭', '已忽略'])
  expect(page.get('[data-testid="dp-empty"]').text()).toBe('没有调试页打开页面')
})

it('打开等你看的那一条之后，选中跟到已打开的同一页', async () => {
  await start()
  Object.assign(h, { changed: true, waiting: [], open: [OPEN, { ...WAITING, id: 'tn_2', expiresAt: soon(60) }] })
  await click('dp-do-open')
  expect(page.get('[data-key="tn_2"]').classes()).toContain('is-on')
  expect(has('dp-do-renew')).toBe(true)
})

it.each([
  { ask: 'tn_1', shown: '官网预览', reads: 1, said: [] },
  { ask: 'vw_opened', shown: '官网预览', reads: 1, said: [] },
  { ask: 'vw_old25', shown: '旧页 25', reads: 3, said: [] },
  { ask: 'vw_none', shown: '登录页改版', reads: 4, said: ['这一页已经不在了'] },
])('地址带 ask=$ask：定位到那一条，找不到弹提示', async ({ ask, shown, reads, said }) => {
  h.route = { ask }
  await start()
  await settle()
  expect([title(), lists().length, toasts()]).toEqual([shown, reads, said])
})

it('没给权限、读不到、有旧内容时读不到，各有各的样子', async () => {
  h.fail.kite_list_debug_pages = 'app_permission_required'
  await start()
  expect(page.get('[data-testid="dp-denied"]').text()).toBe('允许“调试页”管理你的调试页后才能使用去允许')
  Object.assign(h, { changed: true, fail: { kite_list_debug_pages: 'request_unavailable' } })
  await click('dp-allow')
  expect(h.opens).toEqual([{ target: 'app.permissions' }])
  expect(page.get('[data-testid="k-failed"]').text()).toBe('没读到，再试一次重试')
  h.fail = {}
  await page.get('[data-testid="k-failed"] button').trigger('click')
  await settle()
  h.fail = { kite_list_debug_pages: 'request_unavailable' }
  await announce()
  expect([names('waiting'), toasts()]).toEqual([['登录页改版'], ['没读到，再试一次']])
})

it('取不到电脑名和标题时用通用说法，不出编号；结果各有说法', async () => {
  Object.assign(h, { waiting: [], open: [], ended: ['opened', 'ignored', 'expired', 'withdrawn', 'closed'].map((outcome, i) => past(i, { outcome, title: '', machine: 'm2' })) })
  await start()
  await click('dp-ended')
  expect(page.findAll('[data-group="ended"]').map((x) => x.text())).toEqual(['看过了', '没看', '过期了', '已撤回', '已关闭'].map((end, i) => `端口 ${4000 + i} 上的页面一台电脑 · ${end}`))
})

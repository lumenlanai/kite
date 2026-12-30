// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { t } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import SettingsNotify from './SettingsNotify.vue'
import NotifyChannelDialog from './NotifyChannelDialog.vue'
import { confirmNotifyDuplicates, listNotifyChannels, patchNotifyChannel, testNotifyChannel, type NotifyChannel, type NotifyChannelList } from '../../api/notifyChannels'

vi.mock('../../api/notifyChannels', async (orig) => ({
  ...(await orig<object>()), listNotifyChannels: vi.fn(), patchNotifyChannel: vi.fn(), testNotifyChannel: vi.fn(), confirmNotifyDuplicates: vi.fn(),
}))

vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))

// 暂停那条用例走真实的请求函数，开发态默认的 mock 要关掉。
vi.mock('../../api/config', async (orig) => { const real = await orig<typeof import('../../api/config')>(); return { ...real, config: { ...real.config, mock: false } } })

const lt = (zh: string, en = zh) => ({ zh, en })
const channel = (over: Partial<NotifyChannel> = {}): NotifyChannel => ({
  installId: 'nc_1', pluginName: 'notifier', title: lt('团队通知', 'Team notify'), pluginState: 'active', connected: true,
  supportedEvents: ['authz_pending', 'delegation_done'], enabled: true, events: ['authz_pending'], ...over,
})
const listing = (channels: NotifyChannel[], over: Partial<NotifyChannelList> = {}): NotifyChannelList => ({ channels, skippedDuplicates: 0, catalogHasNotify: true, ...over })
const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const $$ = (sel: string) => [...document.querySelectorAll<HTMLElement>(sel)]
const toasts = () => useToasts().items.value.map((x) => x.message)
const click = async (sel: string) => { $(sel)!.click(); await flushPromises() }
const toggle = async (sel: string) => { const el = $<HTMLInputElement>(sel)!; el.checked = !el.checked; el.dispatchEvent(new Event('change', { bubbles: true })); await flushPromises() }

let wrapper: VueWrapper | null = null
let router: Router
async function mountNotify(res: NotifyChannelList | Error) {
  router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/')
  if (res instanceof Error) vi.mocked(listNotifyChannels).mockRejectedValueOnce(res)
  else vi.mocked(listNotifyChannels).mockResolvedValueOnce(res)
  wrapper = mount(SettingsNotify, { global: { plugins: [router] }, attachTo: document.body })
  await flushPromises()
  return wrapper
}
beforeEach(() => { vi.clearAllMocks(); document.body.innerHTML = '' })
afterEach(() => {
  wrapper?.unmount(); wrapper = null
  for (const item of [...useToasts().items.value]) dismissToast(item.id)
  document.body.innerHTML = ''
})

it('挂载只读一次，渲染名称/状态/事件并上报数量', async () => {
  const w = await mountNotify(listing([
    channel({ installId: 'a' }),
    channel({ installId: 'b', title: lt('值班通知', 'On-call'), connected: false, enabled: false, events: [] }),
    channel({ installId: 'c', title: lt('失败渠道', 'Failing'), lastErrorCode: 'notify.unavailable', events: ['delegation_failed'] }),
  ]))
  expect(listNotifyChannels).toHaveBeenCalledTimes(1)
  expect(w.emitted('count')).toEqual([[3]])
  const rows = $$('[data-testid="notify-channel-row"]')
  expect(rows).toHaveLength(3)
  expect(rows[0]!.textContent).toContain('团队通知')
  expect(rows[0]!.textContent).toContain(t('notify.channels.state.active'))
  expect(rows[1]!.textContent).toContain(t('notify.channels.state.needsConnect'))
  expect(rows[1]!.querySelector('[data-testid="notify-connect"]')).not.toBeNull()
  expect(rows[2]!.textContent).toContain(t('notify.channels.state.error'))
})

it('读取失败上报 error 并显示错误状态', async () => {
  const w = await mountNotify(new Error('boom'))
  expect(w.emitted('count')).toEqual([['error']])
  expect($('[data-testid="notify-error"]')!.textContent).toBe(t('notify.channels.err.load'))
  expect($('[data-testid="notify-empty"]')).toBeNull()
})

it('配置弹框预填、提交 enabled/events 并处理成功与失败', async () => {
  const ch = channel({ enabled: false, events: ['delegation_done'], supportedEvents: ['authz_pending', 'delegation_done'] })
  const saved: NotifyChannel = { ...ch, enabled: true, events: ['authz_pending'] }
  vi.mocked(patchNotifyChannel).mockResolvedValueOnce(saved)
  const w = await mountNotify(listing([ch]))
  expect($('[data-testid="notify-channel-dialog"]')).toBeNull()
  await click('[data-testid="notify-configure"]')
  expect($('[data-testid="notify-channel-dialog"]')!.getAttribute('role')).toBe('dialog')
  expect($<HTMLInputElement>('[data-testid="notify-channel-enabled"]')!.checked).toBe(false)
  await toggle('[data-testid="notify-channel-enabled"]')
  await toggle('[data-testid="notify-channel-event-authz_pending"]')
  await toggle('[data-testid="notify-channel-event-delegation_done"]')
  await click('[data-testid="notify-channel-save"]')
  expect(patchNotifyChannel).toHaveBeenCalledWith(ch.installId, { enabled: true, events: ['authz_pending'] })
  expect(w.findComponent(NotifyChannelDialog).emitted('saved')).toEqual([[saved]])
  expect($('[data-testid="notify-channel-dialog"]')).toBeNull()
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.event.authz_pending'))
  vi.mocked(patchNotifyChannel).mockRejectedValueOnce('channel_not_connected')
  await click('[data-testid="notify-configure"]')
  await click('[data-testid="notify-channel-save"]')
  expect($('[data-testid="notify-channel-error"]')!.textContent).toBe(t('notify.channels.err.notConnected'))
  expect($('[data-testid="notify-channel-dialog"]')).not.toBeNull()
})

it('测试按钮调接口并同步本地投递错误与提示', async () => {
  vi.mocked(testNotifyChannel).mockResolvedValueOnce({ ok: true })
  await mountNotify(listing([channel({ lastErrorCode: 'notify.unavailable', lastErrorAt: '2026-01-01T00:00:00Z' })]))
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.state.error'))
  await click('[data-testid="notify-test"]')
  expect(toasts()).toContain(t('notify.channels.testOk'))
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.state.active'))
  vi.mocked(testNotifyChannel).mockResolvedValueOnce({ ok: false, errorCode: 'delivery_failed' })
  await click('[data-testid="notify-test"]')
  expect(toasts()).toContain(t('notify.channels.err.delivery'))
})

it('已连接但关闭优先显示 off，空列表可去插件页，重复项可确认', async () => {
  await mountNotify(listing([channel({ enabled: false, lastErrorCode: 'notify.unavailable' })], { skippedDuplicates: 2 }))
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.state.off'))
  expect($('[data-testid="notify-skipped"]')!.textContent).toContain(t('notify.channels.skippedDuplicates', { n: 2 }))
  vi.mocked(confirmNotifyDuplicates).mockResolvedValueOnce(2)
  await click('[data-testid="notify-confirm-duplicates"]')
  expect($('[data-testid="notify-skipped"]')).toBeNull()
  wrapper?.unmount(); document.body.innerHTML = ''
  await mountNotify(listing([channel({ pendingMigration: true, pendingMigrationReason: 'connect_method_unavailable' })]))
  expect($('[data-testid="notify-pending-migration"]')!.textContent).toContain(t('notify.channels.pendingUnsupported'))
  wrapper?.unmount(); document.body.innerHTML = ''
  await mountNotify(listing([]))
  expect($('[data-testid="notify-empty"]')!.textContent).toContain(t('notify.channels.empty'))
  await click('[data-testid="notify-install-plugin"]')
  expect(router.currentRoute.value.query.settings).toBe('plugins')
})

it('有未发送的通知才显示累计条数', async () => {
  await mountNotify(listing([channel({ installId: 'a', skippedTotal: 3 }), channel({ installId: 'b', skippedTotal: 0 })]))
  const rows = $$('[data-testid="notify-channel-row"]')
  expect(rows[0]!.querySelector('[data-testid="notify-skipped-total"]')!.textContent).toBe(t('notify.channels.skippedTotal', { n: 3 }))
  expect(rows[1]!.querySelector('[data-testid="notify-skipped-total"]')).toBeNull()
})

it('发送暂停时测试按钮说明原因', async () => {
  const { testNotifyChannel: real } = await vi.importActual<typeof import('../../api/notifyChannels')>('../../api/notifyChannels')
  vi.mocked(testNotifyChannel).mockImplementationOnce(real)
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ ok: false, code: 'notify_paused', errorCode: 'notify_paused' }), { status: 503 })))
  await mountNotify(listing([channel()]))
  await click('[data-testid="notify-test"]')
  expect(toasts()).toContain(t('notify.channels.err.paused'))
  vi.unstubAllGlobals()
})

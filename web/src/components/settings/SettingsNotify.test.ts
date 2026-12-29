// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { t } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import SettingsNotify from './SettingsNotify.vue'
import NotifyChannelDialog from './NotifyChannelDialog.vue'
import {
  listNotifyChannels,
  patchNotifyChannel,
  testNotifyChannel,
  type NotifyChannel,
  type NotifyChannelList,
} from '../../api/notifyChannels'

vi.mock('../../api/notifyChannels', async (orig) => ({
  ...(await orig<object>()),
  listNotifyChannels: vi.fn(),
  patchNotifyChannel: vi.fn(),
  testNotifyChannel: vi.fn(),
}))

const lt = (zh: string, en = zh) => ({ zh, en })
const channel = (over: Partial<NotifyChannel> = {}): NotifyChannel => ({
  installId: 'nc_1',
  pluginName: 'notifier',
  title: lt('团队通知', 'Team notify'),
  pluginState: 'active',
  connected: true,
  supportedEvents: ['authz_pending', 'delegation_done'],
  enabled: true,
  events: ['authz_pending'],
  ...over,
})
const listing = (channels: NotifyChannel[], over: Partial<NotifyChannelList> = {}): NotifyChannelList => ({
  channels,
  skippedDuplicates: 0,
  catalogHasNotify: true,
  ...over,
})

const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const $$ = (sel: string) => [...document.querySelectorAll<HTMLElement>(sel)]
const toastMessages = () => useToasts().items.value.map((x) => x.message)
const click = async (sel: string) => {
  const el = $(sel)
  expect(el, sel).not.toBeNull()
  el!.click()
  await flushPromises()
}
const toggle = async (sel: string) => {
  const el = $<HTMLInputElement>(sel)
  expect(el, sel).not.toBeNull()
  el!.checked = !el!.checked
  el!.dispatchEvent(new Event('change', { bubbles: true }))
  await flushPromises()
}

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

beforeEach(() => {
  vi.clearAllMocks()
  document.body.innerHTML = ''
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  for (const item of [...useToasts().items.value]) dismissToast(item.id)
  document.body.innerHTML = ''
})

it('挂载只读一次渠道列表，渲染名称 / 状态 / 事件并上报数量', async () => {
  const rows = [
    channel({ installId: 'a', events: ['authz_pending'] }),
    channel({ installId: 'b', title: lt('值班通知', 'On-call'), connected: false, enabled: false, events: [] }),
    channel({ installId: 'c', title: lt('失败渠道', 'Failing'), lastErrorCode: 'notify.unavailable', events: ['delegation_failed'] }),
  ]
  const w = await mountNotify(listing(rows))
  expect(listNotifyChannels).toHaveBeenCalledTimes(1)
  expect(w.emitted('count')).toEqual([[3]])
  const trs = $$('[data-testid="notify-channel-row"]')
  expect(trs).toHaveLength(3)
  expect(trs[0]!.textContent).toContain('团队通知')
  expect(trs[0]!.textContent).toContain(t('notify.channels.state.active'))
  expect(trs[0]!.textContent).toContain(t('notify.channels.event.authz_pending'))
  expect(trs[1]!.textContent).toContain(t('notify.channels.state.needsConnect'))
  expect(trs[1]!.querySelector('[data-testid="notify-connect"]')).not.toBeNull()
  expect(trs[1]!.querySelector('[data-testid="notify-configure"]')).toBeNull()
  expect(trs[2]!.textContent).toContain(t('notify.channels.state.error'))
})

it('读取失败时上报 error 并显示错误状态', async () => {
  const w = await mountNotify(new Error('boom'))
  expect(w.emitted('count')).toEqual([['error']])
  expect($('[data-testid="notify-error"]')!.textContent).toBe(t('notify.channels.err.load'))
  expect($('[data-testid="notify-empty"]')).toBeNull()
})

it('点配置打开模态框并预填开关与事件', async () => {
  const ch = channel({ enabled: false, events: ['delegation_done'], supportedEvents: ['authz_pending', 'delegation_done'] })
  const w = await mountNotify(listing([ch]))
  expect($('[data-testid="notify-channel-dialog"]')).toBeNull()
  expect(w.find('[data-testid="notify-channel-dialog"]').exists()).toBe(false)
  await click('[data-testid="notify-configure"]')
  const dlg = $('[data-testid="notify-channel-dialog"]')
  expect(dlg).not.toBeNull()
  expect(dlg!.getAttribute('role')).toBe('dialog')
  expect(dlg!.getAttribute('aria-modal')).toBe('true')
  expect($<HTMLInputElement>('[data-testid="notify-channel-enabled"]')!.checked).toBe(false)
  expect($<HTMLInputElement>('[data-testid="notify-channel-event-authz_pending"]')!.checked).toBe(false)
  expect($<HTMLInputElement>('[data-testid="notify-channel-event-delegation_done"]')!.checked).toBe(true)
})

it('保存时提交 enabled / events，成功更新行并关闭弹框', async () => {
  const ch = channel({ events: ['authz_pending'], supportedEvents: ['authz_pending', 'delegation_done'] })
  const saved: NotifyChannel = { ...ch, enabled: false, events: ['delegation_done'] }
  vi.mocked(patchNotifyChannel).mockResolvedValueOnce(saved)
  const w = await mountNotify(listing([ch]))
  await click('[data-testid="notify-configure"]')
  await toggle('[data-testid="notify-channel-enabled"]')
  await toggle('[data-testid="notify-channel-event-authz_pending"]')
  await toggle('[data-testid="notify-channel-event-delegation_done"]')
  await click('[data-testid="notify-channel-save"]')
  expect(patchNotifyChannel).toHaveBeenCalledWith(ch.installId, { enabled: false, events: ['delegation_done'] })
  expect(w.findComponent(NotifyChannelDialog).emitted('saved')).toEqual([[saved]])
  expect($('[data-testid="notify-channel-dialog"]')).toBeNull()
  const row = $('[data-testid="notify-channel-row"]')!
  expect(row.textContent).toContain(t('notify.channels.state.off'))
  expect(row.textContent).toContain(t('notify.channels.event.delegation_done'))
  expect(row.textContent).not.toContain(t('notify.channels.event.authz_pending'))
})

it('保存失败时在弹框内显示错误并保留弹框', async () => {
  vi.mocked(patchNotifyChannel).mockRejectedValueOnce('channel_not_connected')
  await mountNotify(listing([channel()]))
  await click('[data-testid="notify-configure"]')
  await click('[data-testid="notify-channel-save"]')
  expect($('[data-testid="notify-channel-dialog"]')).not.toBeNull()
  expect($('[data-testid="notify-channel-error"]')!.textContent).toBe(t('notify.channels.err.notConnected'))
})

it('只在点击测试时调用测试接口，显示成功与失败提示', async () => {
  const ch = channel()
  await mountNotify(listing([ch]))
  expect(testNotifyChannel).not.toHaveBeenCalled()
  let done!: (v: { ok: boolean }) => void
  vi.mocked(testNotifyChannel).mockReturnValueOnce(new Promise((resolve) => { done = resolve }))
  await click('[data-testid="notify-test"]')
  expect($<HTMLButtonElement>('[data-testid="notify-test"]')!.disabled).toBe(true)
  done({ ok: true })
  await flushPromises()
  expect(testNotifyChannel).toHaveBeenCalledWith(ch.installId)
  expect(toastMessages()).toContain(t('notify.channels.testOk'))
  expect($<HTMLButtonElement>('[data-testid="notify-test"]')!.disabled).toBe(false)
  for (const item of [...useToasts().items.value]) dismissToast(item.id)
  vi.mocked(testNotifyChannel).mockResolvedValueOnce({ ok: false, errorCode: 'delivery_failed' })
  await click('[data-testid="notify-test"]')
  expect(testNotifyChannel).toHaveBeenCalledTimes(2)
  expect(toastMessages()).toContain(t('notify.channels.err.delivery'))
})

it('空列表显示安装插件并跳到插件设置，重复渠道给出提示', async () => {
  await mountNotify(listing([], { skippedDuplicates: 2 }))
  expect($('[data-testid="notify-skipped"]')!.textContent).toContain(t('notify.channels.skippedDuplicates', { n: 2 }))
  expect($('[data-testid="notify-empty"]')!.textContent).toContain(t('notify.channels.empty'))
  await click('[data-testid="notify-install-plugin"]')
  expect(router.currentRoute.value.query.settings).toBe('plugins')
})

it('已连接但关闭的渠道优先显示关闭，测试成功后清本地投递错误', async () => {
  const ch = channel({ enabled: false, lastErrorCode: 'notify.unavailable', lastErrorAt: '2026-01-01T00:00:00Z' })
  await mountNotify(listing([ch]))
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.state.off'))
  const failing = channel({ enabled: true, lastErrorCode: 'notify.unavailable', lastErrorAt: '2026-01-01T00:00:00Z' })
  wrapper?.unmount()
  await mountNotify(listing([failing]))
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.state.error'))
  vi.mocked(testNotifyChannel).mockResolvedValueOnce({ ok: true })
  await click('[data-testid="notify-test"]')
  expect($('[data-testid="notify-channel-row"]')!.textContent).toContain(t('notify.channels.state.active'))
  expect($('[data-testid="notify-channel-row"]')!.textContent).not.toContain(t('notify.channels.state.error'))
})

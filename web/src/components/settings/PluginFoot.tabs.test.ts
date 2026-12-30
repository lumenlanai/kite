// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../../api/config'
import { installTestAuth } from '../../test/auth.fixture'
import { useSettingsUiStore } from '../../stores/settingsUi'

const reply = (status: number, data: unknown = {}) => ({
  ok: status < 400, status, headers: { get: (k: string) => (k.toLowerCase() === 'content-type' ? 'application/json' : null) },
  json: async () => JSON.parse(JSON.stringify(data)), text: async () => JSON.stringify(data), blob: async () => new Blob(['x']),
}) as unknown as Response
const tid = (id: string) => `[data-testid="${id}"]`
const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const click = async (sel: string) => {
  const el = $(sel)
  expect(el, sel).not.toBeNull()
  el!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  await flushPromises()
}

let wrapper: VueWrapper | undefined
beforeEach(() => {
  config.mock = false
  installTestAuth('tok')
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    const path = url.replace(/^\/api/, '').split('?')[0]
    if (path === '/plugins') return reply(200, [])
    if (path === '/plugins/catalog') return reply(200, { items: [] })
    return reply(200, {})
  }))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('IntersectionObserver', class { observe() {} unobserve() {} disconnect() {} })
  Element.prototype.scrollIntoView = () => {}
  HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) { this.setAttribute('open', '') }
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  vi.unstubAllGlobals()
})

it('跨 v-show 页签：隐藏插件页的底栏危险/主操作按钮不会 Teleport 泄漏到当前应用页', async () => {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }, { path: '/apps', component: { template: '<div />' } }] })
  await router.push('/')
  const pinia = createPinia()
  setActivePinia(pinia)
  useSettingsUiStore().openAt('plugins')
  const { default: SettingsDialog } = await import('./SettingsDialog.vue')
  wrapper = mount(SettingsDialog, { global: { plugins: [pinia, router] }, attachTo: document.body })
  await vi.waitFor(() => expect($(tid('plugins-ready'))).not.toBeNull())
  await click(tid('plugins-add'))
  await click(tid('plugins-add-service'))
  await vi.waitFor(() => expect($(tid('plugin-service-form'))).not.toBeNull())
  expect($(tid('plugin-check'))).not.toBeNull()
  expect($('.sd-foot')!.contains($(tid('plugin-check')))).toBe(true)

  // 插件页只是 v-show 隐藏，仍挂载着；切到应用页时它的底栏按钮必须消失，不能漏进应用页底栏。
  await click(tid('settings-tab-apps'))
  await vi.waitFor(() => expect($(tid('apps-ready'))).not.toBeNull())
  expect($(tid('plugin-check'))).toBeNull()
  expect($('.sd-foot')!.querySelector('[data-testid="plugin-check"]')).toBeNull()
  expect($(tid('plugin-service-form'))).not.toBeNull() // 仍保留编辑态

  // 切回插件页，流程还在，动作栏按钮也回到当前底栏。
  await click(tid('settings-tab-plugins'))
  await vi.waitFor(() => expect($(tid('plugin-check'))).not.toBeNull())
  expect($('.sd-foot')!.contains($(tid('plugin-check')))).toBe(true)
})

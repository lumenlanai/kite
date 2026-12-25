// @vitest-environment jsdom
// 调试页在没开通远程查看的站点上：只用一句话说明怎样才能用，不再另说「没有需要你看的页面」、也不引去看电脑。
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import { config } from '../api/config'
import DebugHubView from './DebugHubView.vue'

vi.mock('vue-router', () => ({ useRoute: () => ({ path: '/debug', query: {} }) }))
vi.mock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
afterEach(() => vi.unstubAllGlobals())

it('没开通远程查看时只说一句怎样才能用', async () => {
  locale.value = 'zh'
  config.mock = false
  setActivePinia(createPinia())
  vi.stubGlobal('fetch', vi.fn(async (url: string) => new Response(JSON.stringify(String(url).includes('/debug-tunnels') ? { tunnels: [], enabled: false } : { decisions: [], kinds: ['view'] }), { status: 200 })))
  const w = mount(DebugHubView, { global: { directives: { rail: {} }, stubs: { RouterLink: true } } })
  await flushPromises()
  await vi.waitFor(() => expect(w.find('[data-testid="dbg-empty"]').exists()).toBe(true))
  expect(w.get('.wb-main').text().replace(/^调试/, '')).toBe('智能体请你看的页面，现在还打不开：需要部署云鸢的人按部署说明开通「远程查看页面」。')
  expect(w.find('[data-testid="dbg-empty"] router-link-stub').exists()).toBe(false)
  w.unmount()
})

import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { routerKey } from 'vue-router'
import { createKiteApp, kiteRouterOf, type AuthProvider } from '@lumenlanai/kite-web'
import { SURFACE, settingsTabVisible, surfaceVisible } from '@lumenlanai/kite-web/surface'
import { soloPlugin } from './plugin'
import { targetStatusLabel } from '../../views/actionCenter/labels'
import { useAppsStore } from '../../stores/apps'
import { useAuthStore } from '../../stores/auth'
import { useConsentStore } from '../../stores/consent'
import { useNotifyStore, visibleTabs } from '../../stores/notify'
import { useUiModeStore } from '../../stores/uiMode'
import { useUiModeGate } from '../../composables/useUiModeGate'
import Topbar from '../../components/Topbar.vue'
import UserMenu from '../../components/UserMenu.vue'

const auth: AuthProvider = {
  bootstrap: async () => null,
  login: async () => {},
  logout: async () => {},
  accessToken: async () => 'app-token',
}

it('个人版：核心页面加一张设备页与初始化页，登录页是自带的管理员登录；顶栏只有行动 / 自动 / 调试 / 知识 / 设备 / 安全；头像菜单是修改登录密码、没有会员中心；收起的设置分页在个人部署后端确实没有接口', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 404 })))
  const app = createKiteApp({ auth, plugins: [soloPlugin] })
  const router = kiteRouterOf(app)
  const names = router.getRoutes().map((r) => r.name)
  expect(targetStatusLabel({ reason: 'account_concurrency_limit' })).toBe('这个账号的执行名额已满')
  expect(names).toContain('devices')
  // 自带的管理员登录：初始化页公开、不带控制台外壳；登录页换成个人版那一页，演示时也不带外壳。
  const login = router.getRoutes().find((r) => r.name === 'login')
  expect([router.resolve('/setup').name, router.resolve('/setup').meta, login?.components?.default === soloPlugin.routeComponents?.login, login?.meta.gate]).toEqual(['solo-setup', { gate: true, public: true }, true, true])
  expect(names.filter(Boolean).sort()).toEqual(['actions', 'agent-access', 'agent-auth', 'app', 'apps', 'audit', 'authz', 'automations', 'callback', 'debug', 'debug-unavailable', 'devices', 'home', 'invite', 'knowledge', 'login', 'machine-files', 'mcp-oauth-callback', 'solo-setup', 'trust'])

  expect([SURFACE.platformAnnouncements, SURFACE.notifyAuthority, SURFACE.notifyCategory, SURFACE.agentAccessEco].map(surfaceVisible)).toEqual([false, false, false, false])
  expect(visibleTabs()).toEqual(['session', 'system', 'share', 'security'])
  const notify = useNotifyStore()
  notify.applyUnread({ total: 7, byCategory: { session: 2, other: 1, 'plugin-category': 4 } })
  expect(notify.unreadTotal).toBe(3)

  const top = mount(Topbar, { global: { plugins: [router] } })
  expect(top.findAll('nav.nav-tabs > a').map((a) => a.attributes('data-testid'))).toEqual(['nav-actions', 'nav-automations', 'nav-debug', 'nav-knowledge', 'nav-devices', 'nav-authz'])
  top.unmount()
  // 装了应用：排在核心各页之后，第一个应用格带分隔线；偏好里不显示的不出现、停用的不出现
  const view = (name: string, state = 'active') => ({ installId: `ad_${name}`, name, kind: 'package', state, displayName: { zh: name, en: name }, source: 'builtin', app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${name}` } }) as never
  useAppsStore().setPlugins([view('ops'), view('cal'), view('old', 'disabled')])
  useUiModeStore().appNav = { order: ['cal', 'ops'], hidden: [], home: '' }
  const withApps = mount(Topbar, { global: { plugins: [router] } })
  expect(withApps.findAll('nav.nav-tabs > a').map((a) => a.attributes('data-testid'))).toEqual(['nav-actions', 'nav-automations', 'nav-debug', 'nav-knowledge', 'nav-devices', 'nav-authz', 'nav-app-cal', 'nav-app-ops'])
  expect(withApps.findAll('nav.nav-tabs > a.nav-app-first').map((a) => a.attributes('data-testid'))).toEqual(['nav-app-cal'])
  withApps.unmount()
  useAppsStore().setPlugins([])
  useUiModeStore().appNav = null

  useAuthStore().user = { id: 'me', nickname: 'Me' } as never
  const consent = useConsentStore()
  consent.$patch({ loaded: true })
  expect(consent.needsConsent).toBe(true)
  useUiModeStore().loaded = true
  app.provide(routerKey, router)
  const { consentGateVisible, focusGateVisible } = app.runWithContext(() => useUiModeGate(() => 'home'))
  expect(consentGateVisible.value).toBe(false)
  expect(focusGateVisible.value).toBe(true)

  const menu = mount(UserMenu, { attachTo: document.body, global: { plugins: [router] } })
  await menu.get('[data-testid="user-menu"]').trigger('click')
  await flushPromises()
  expect(document.querySelector('[data-testid="profile-menu-entry"]')?.textContent).toBe('修改登录密码')
  expect([...document.querySelectorAll('[data-testid="user-menu-list"] button')].map(b => b.getAttribute('data-testid') ?? b.classList.contains('logout'))).toEqual(['profile-menu-entry', true])
  menu.unmount()

  // 收起的分页对应的接口个人部署确实没有：后端补回来时这里会红，提醒把分页放出来（连接一页的内容来自公网插件，不对接口）。
  const soloRoutes: string[] = JSON.parse(readFileSync(resolve(process.cwd(), '../contracts/relay-routes-solo.json'), 'utf8'))
  const endpoint = { sayHi: '/v1/agent-say-hi', notify: '/v1/notify/channels', privacy: '/v1/consents' }
  for (const [tab, path] of Object.entries(endpoint)) {
    expect(settingsTabVisible(tab), tab).toBe(false)
    expect(soloRoutes.filter((r) => r.split(' ')[1].startsWith(path)), tab).toEqual([])
  }
  expect([settingsTabVisible('connections'), settingsTabVisible('dispatchPolicy'), settingsTabVisible('security')]).toEqual([false, true, true])
  expect(vi.mocked(fetch).mock.calls.some(([url]) => String(url).includes('/v1/notify/channels'))).toBe(false)
  vi.unstubAllGlobals()
})

import { expect, it } from 'vitest'
import { createKiteApp, kiteRouterOf, type AuthProvider, type KitePlugin } from '@lumenlanai/kite-web'
import { registryFor } from '../router/routeRegistry'
import { SURFACE, pluginSettingsTab, surfaceVisible } from '@lumenlanai/kite-web/surface'
import { accessToken } from '@lumenlanai/kite-web/auth'

const auth: AuthProvider = {
  bootstrap: async () => null,
  login: async () => {},
  logout: async () => {},
  accessToken: async () => 'app-token',
}

const plugin: KitePlugin = {
  id: 'test',
  routes: [{ name: 'plugin-page', path: '/plugin-page', component: { render: () => null } }],
  registry: [{ key: 'plugin-page', kind: 'page', entry: { via: 'link' } }],
}

it('装配插件路由并合并登记表', async () => {
  const app = createKiteApp({ auth, plugins: [plugin] })
  // 接口层取令牌走的是这一次装进来的身份提供方
  await expect(accessToken()).resolves.toBe('app-token')
  expect(kiteRouterOf(app).resolve('/plugin-page').name).toBe('plugin-page')
  expect(registryFor([plugin])).toContainEqual(plugin.registry?.[0])
  expect(registryFor([]).find((row) => row.key === 'plugin-page')).toBeUndefined()
})

it('拒绝重复插件编号和重复路由名称', () => {
  expect(() => createKiteApp({ auth, plugins: [plugin, plugin] })).toThrow('Duplicate Kite plugin id: test')
  const other: KitePlugin = {
    id: 'other',
    routes: [{ name: 'plugin-page', path: '/other-page', component: { render: () => null } }],
  }
  expect(() => createKiteApp({ auth, plugins: [plugin, other] })).toThrow('Duplicate Kite route name: plugin-page')
  // 插件登记的地址不许与核心或别的插件重复；登记的页面要有名字（重定向可以没有）
  expect(() => createKiteApp({ auth, plugins: [{ id: 'p', routes: [{ name: 'p', path: '/actions', component: { render: () => null } }] }] })).toThrow('Duplicate Kite route path: /actions')
  expect(() => createKiteApp({ auth, plugins: [{ id: 'q', routes: [{ path: '/q', component: { render: () => null } }] }] })).toThrow('Kite plugin route needs a name: /q')

  // 插槽与设置分页：同一插槽两个插件、同 id 分页两个插件、不是核心已有的分页 id 都当场抛错
  const hide: KitePlugin = { id: 'hide', surfaces: { [SURFACE.analytics]: { hidden: true } } }
  expect(() => createKiteApp({ auth, plugins: [hide, { id: 'hide2', surfaces: { [SURFACE.analytics]: { hidden: true } } }] })).toThrow('Duplicate Kite surface slot')
  const tab = { id: 'agents', component: { render: () => null } }
  expect(() => createKiteApp({ auth, plugins: [{ id: 'a', settingsTabs: [tab] }, { id: 'b', settingsTabs: [tab] }] })).toThrow('Duplicate Kite settings tab: agents')
  expect(() => createKiteApp({ auth, plugins: [{ id: 'c', settingsTabs: [{ id: 'no-such-tab', component: tab.component }] }] })).toThrow('Unknown Kite settings tab: no-such-tab')
  // 换页只认核心表里的路由名，同一个名字只许一个插件换
  const lazy = { login: () => Promise.resolve(tab.component) }
  expect(() => createKiteApp({ auth, plugins: [{ id: 'd', routeComponents: { nope: lazy.login } }] })).toThrow('Unknown Kite route name: nope')
  expect(() => createKiteApp({ auth, plugins: [{ id: 'e', routeComponents: lazy }, { id: 'f', routeComponents: lazy }] })).toThrow('Duplicate Kite route component: login')
  // 实时帧按帧类型合并，同一帧类型只许一个插件处理；会话流的帧归核心，插件登记不了
  const frame = { realtime: { frames: { 'release.updated': () => {} } } }
  expect(() => createKiteApp({ auth, plugins: [{ id: 'g', ...frame }, { id: 'h', ...frame }] })).toThrow('Duplicate Kite realtime frame: release.updated')
  expect(() => createKiteApp({ auth, plugins: [{ id: 'i', realtime: { frames: { 'session.done': () => {} } } }] })).toThrow('Kite realtime frame not open to plugins: session.done')

  // 注册表不跨次累加：连续两次创建，第二次不抛错，生效的是第二次；没人注册的插槽照常出现
  createKiteApp({ auth, plugins: [hide] })
  expect(surfaceVisible(SURFACE.analytics)).toBe(false)
  createKiteApp({ auth, plugins: [{ id: 'with-tab', settingsTabs: [tab] }] })
  expect(surfaceVisible(SURFACE.analytics)).toBe(true)
  expect(pluginSettingsTab('agents')).toBe(tab.component)
  createKiteApp({ auth, plugins: [] })
  expect(pluginSettingsTab('agents')).toBeUndefined()
})

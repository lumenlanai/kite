// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { defineComponent, type PropType } from 'vue'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { config } from '../../api/config'
import { pluginsApi, type PluginView } from '../../api/plugins'
import { useAppsStore } from '../../stores/apps'
import { usePluginsHub, type HubMode, type ListTab } from './usePluginsHub'

const plugin = (name: string, over: Record<string, unknown> = {}): PluginView => ({
  installId: `ad_${name}`, kind: 'package', name, displayName: { zh: name, en: name }, description: { zh: '', en: '' },
  category: 'other', version: '1.0.0', source: 'official', scope: 'user', state: 'active', runOn: { kind: 'remote' },
  credentialState: 'none', permissions: { tools: [], hosts: [], runOptions: [] }, cards: [], editable: true, ...over,
} as never)
const appPlugin = (name: string) => plugin(name, { app: { views: [{ name: 'main', title: { zh: '主页', en: 'Main' } }], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${name}` } })

const Harness = defineComponent({
  props: { mode: { type: String as PropType<HubMode>, required: true }, initialTab: { type: String as PropType<ListTab>, default: 'all' } },
  setup(props) {
    const hub = usePluginsHub({ mode: props.mode, initialTab: props.initialTab })
    return { hub }
  },
  template: '<div />',
})
let wrapper: VueWrapper | undefined
let pinia: ReturnType<typeof createPinia>
beforeEach(() => {
  config.mock = false
  pinia = createPinia()
  setActivePinia(pinia)
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  vi.restoreAllMocks()
})
async function mountHub(mode: HubMode, initialTab: ListTab = 'all') {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/')
  await router.isReady()
  wrapper = mount(Harness, { props: { mode, initialTab }, global: { plugins: [pinia, router] } })
  await flushPromises()
  return (wrapper.vm as unknown as { hub: ReturnType<typeof usePluginsHub> }).hub
}

it('插件页 mode=plugin 拉 kind=plugin 且绝不写 appsStore；应用 mode=app 拉 kind=app 并同步应用缓存', async () => {
  const apps = useAppsStore()
  apps.setPlugins([appPlugin('ops')])
  const setPlugins = vi.spyOn(apps, 'setPlugins')
  const list = vi.spyOn(pluginsApi, 'list')
  list.mockResolvedValue([plugin('plain')])
  const pluginHub = await mountHub('plugin')
  await pluginHub.load()
  expect(list).toHaveBeenLastCalledWith({ kind: 'plugin' })
  expect(setPlugins).not.toHaveBeenCalled()
  expect(apps.apps.map((a) => a.name)).toEqual(['ops'])
  expect(pluginHub.list.value?.map((p) => p.name)).toEqual(['plain'])

  wrapper?.unmount()
  list.mockResolvedValue([appPlugin('board')])
  const appHub = await mountHub('app')
  await appHub.load()
  expect(list).toHaveBeenLastCalledWith({ kind: 'app' })
  expect(setPlugins).toHaveBeenCalledTimes(1)
  expect(apps.apps.map((a) => a.name)).toEqual(['board'])
})

it('强刷遇在途请求只排队挂起一次后续重取，不吞掉最新装卸变更', async () => {
  const list = vi.spyOn(pluginsApi, 'list')
  list.mockResolvedValueOnce([plugin('one')])
  let release!: (value: PluginView[]) => void
  const held = new Promise<PluginView[]>((go) => { release = go })
  list.mockReturnValueOnce(held)
  list.mockResolvedValueOnce([plugin('one'), plugin('two')])
  const hub = await mountHub('plugin')
  await hub.load()
  expect(hub.list.value?.map((p) => p.name)).toEqual(['one'])
  const refreshing = hub.refresh()
  const forced1 = hub.load()
  const forced2 = hub.load()
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(2)
  release([plugin('old')])
  await Promise.all([refreshing, forced1, forced2])
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(3)
  expect(hub.list.value?.map((p) => p.name)).toEqual(['one', 'two'])
})

it('appsStore.load 只拉 kind=app 的已安装应用', async () => {
  const list = vi.spyOn(pluginsApi, 'list').mockResolvedValue([appPlugin('ops')])
  const apps = useAppsStore()
  await apps.load()
  expect(list).toHaveBeenCalledWith({ kind: 'app' })
  expect(apps.apps.map((a) => a.name)).toEqual(['ops'])
})

it('应用详情依赖行点启用：直接 setState(active) 并刷新应用列表/详情', async () => {
  const dep = plugin('dep', { state: 'disabled', serviceId: 'svc_dep' })
  const board = appPlugin('board')
  const list = vi.spyOn(pluginsApi, 'list').mockResolvedValue([board])
  const setState = vi.spyOn(pluginsApi, 'setState').mockResolvedValue({ ...dep, state: 'active' })
  const hub = await mountHub('app')
  await hub.load()
  const before = list.mock.calls.length
  await hub.onDep({ plugin: 'dep', minVersion: '1.0.0', optional: false, state: 'disabled', installId: 'ad_dep', name: { zh: '依赖', en: 'Dep' }, purpose: { zh: '', en: '' } } as never, 'enable')
  expect(setState).toHaveBeenCalledWith('ad_dep', 'active')
  expect(list.mock.calls.length).toBe(before + 1)
  expect(list).toHaveBeenLastCalledWith({ kind: 'app' })
})

it('插件页变更带 usedBy 的插件后强刷 appsStore.load(true)', async () => {
  const apps = useAppsStore()
  vi.spyOn(pluginsApi, 'list').mockResolvedValue([])
  const load = vi.spyOn(apps, 'load').mockResolvedValue()
  const hub = await mountHub('plugin')
  await hub.load()
  hub.replace(plugin('plain', { usedBy: [{ installId: 'ad_app', name: { zh: '应用', en: 'App' }, effect: 'blocked' }] }))
  expect(load).toHaveBeenCalledWith(true)
})

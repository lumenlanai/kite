// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises } from '@vue/test-utils'
import { pluginsApi, type PluginView } from '../api/plugins'
import { useAppsStore } from './apps'

const app = (name: string): PluginView => ({
  installId: `ad_${name}`, kind: 'package', name, displayName: { zh: name, en: name }, description: { zh: '', en: '' },
  category: 'other', version: '1.0.0', source: 'official', scope: 'user', state: 'active', runOn: { kind: 'remote' },
  credentialState: 'none', permissions: { tools: [], hosts: [], runOptions: [] }, cards: [], editable: true,
  app: { views: [{ name: 'main', title: { zh: '主页', en: 'Main' } }], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${name}` },
} as never)

beforeEach(() => {
  setActivePinia(createPinia())
})
afterEach(() => {
  vi.restoreAllMocks()
})

it('load 在途时收到 force=true 只排队一次后续重取，最终用新结果', async () => {
  let releaseFirst!: (v: PluginView[]) => void
  let releaseSecond!: (v: PluginView[]) => void
  const first = new Promise<PluginView[]>((go) => { releaseFirst = go })
  const second = new Promise<PluginView[]>((go) => { releaseSecond = go })
  const list = vi.spyOn(pluginsApi, 'list').mockReturnValueOnce(first).mockReturnValueOnce(second)
  const store = useAppsStore()
  const pending = store.load()
  const forced1 = store.load(true)
  const forced2 = store.load(true)
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(1)
  releaseFirst([app('old')])
  await vi.waitFor(() => expect(list).toHaveBeenCalledTimes(2))
  expect(store.apps.map((a) => a.name)).toEqual(['old'])
  releaseSecond([app('old'), app('new')])
  await Promise.all([pending, forced1, forced2])
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(2)
  expect(store.apps.map((a) => a.name)).toEqual(['old', 'new'])
})

it('旧 load 返回时不覆盖更新的 setPlugins(fresh)', async () => {
  let release!: (v: PluginView[]) => void
  const held = new Promise<PluginView[]>((go) => { release = go })
  const list = vi.spyOn(pluginsApi, 'list').mockReturnValueOnce(held)
  const store = useAppsStore()
  const loading = store.load()
  store.setPlugins([app('fresh')])
  release([app('stale')])
  await loading
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(1)
  expect(store.apps.map((a) => a.name)).toEqual(['fresh'])
})

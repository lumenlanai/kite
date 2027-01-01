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

it('旧 load 返回时不覆盖更新的 setPlugins(fresh)，再读一次取最新；一直被更新时最多重读 3 次', async () => {
  let release!: (v: PluginView[]) => void
  let releaseAgain!: (v: PluginView[]) => void
  const list = vi.spyOn(pluginsApi, 'list')
    .mockReturnValueOnce(new Promise((go) => { release = go }))
    .mockReturnValueOnce(new Promise((go) => { releaseAgain = go }))
  const store = useAppsStore()
  const loading = store.load()
  store.setPlugins([app('fresh')])
  release([app('stale')])
  await flushPromises()
  expect(list).toHaveBeenCalledTimes(2)
  expect(store.apps.map((a) => a.name)).toEqual(['fresh'])
  releaseAgain([app('fresh'), app('latest')])
  await loading
  expect(list).toHaveBeenCalledTimes(2)
  expect(store.apps.map((a) => a.name)).toEqual(['fresh', 'latest'])

  list.mockClear()
  list.mockImplementation(async () => { store.setPlugins([app('local')]); return [app('stale')] })
  await store.load(true)
  expect(list).toHaveBeenCalledTimes(4)
  expect(store.apps.map((a) => a.name)).toEqual(['local'])
})

const viewer = (installId: string, createdAtMs: number, source = 'third_party'): PluginView => {
  const p = app(installId)
  return { ...p, installId, source: source as never, createdAtMs, app: { ...p.app!, fileHandlers: [{ view: 'main', extensions: ['.docx'], maxBytes: 8, extractTool: 'x' }] } }
}

it('处理器：最新安装的优先、再按安装号；插件页刷新列表后仍按账号保存的选择', async () => {
  const prefs = vi.spyOn(pluginsApi, 'fileHandlerPreferences').mockResolvedValue([{ extension: '.docx', installId: 'ad_a' }])
  const store = useAppsStore()
  store.setPlugins([viewer('ad_a', 1), viewer('ad_c', 5), viewer('ad_b', 5)])
  expect(store.handlersForExt('docx').map((h) => h.app.installId)).toEqual(['ad_b', 'ad_c', 'ad_a'])
  expect(prefs).not.toHaveBeenCalled()
  await store.loadPreferences()
  expect(store.handlerForExt('docx')?.app.installId).toBe('ad_a')
})

it('选定没存上就退回原来的；存之前发出的读取不盖掉新选择', async () => {
  let release!: (v: { extension: string; installId: string }[]) => void
  vi.spyOn(pluginsApi, 'fileHandlerPreferences').mockReturnValueOnce(new Promise((go) => { release = go }))
  const set = vi.spyOn(pluginsApi, 'setFileHandlerPreference').mockResolvedValueOnce(undefined as never).mockRejectedValueOnce(new Error('offline'))
  const store = useAppsStore()
  store.setPlugins([viewer('ad_a', 1), viewer('ad_b', 2)])
  const stale = store.loadPreferences()
  store.setHandlerForExt('docx', 'ad_a')
  release([{ extension: '.docx', installId: 'ad_b' }])
  await stale
  expect(store.handlerForExt('docx')?.app.installId).toBe('ad_a')
  store.setHandlerForExt('docx', 'ad_b')
  await flushPromises()
  expect(set).toHaveBeenCalledTimes(2)
  expect(store.handlerForExt('docx')?.app.installId).toBe('ad_a')
})

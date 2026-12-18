// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { dismissToast, useToasts } from '../composables/useToast'
import { locale, t } from '../i18n'
import { treeCache } from '../util/fileTreeCache'
import type { DirListResponse, FileTreeResponse, Frame } from '../wire/events'
import DirPicker from './DirPicker.vue'
import FileDrawer from './FileDrawer.vue'
import ToastHost from './ToastHost.vue'

vi.mock('../api/config', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/config')>()
  return { ...actual, config: { ...actual.config, mock: false } }
})

interface BrowseRequest {
  reqId: string
  machineId: string
  path?: string
  root?: string
  relPath?: string
}

beforeEach(() => {
  const pinia = createPinia()
  setActivePinia(pinia)
  kite.init(pinia)
})
afterEach(() => {
  useToasts().items.value.forEach(({ id }) => dismissToast(id))
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  locale.value = 'zh'
  document.documentElement.removeAttribute('data-theme')
  document.body.innerHTML = ''
})

it.each([
  {
    lang: 'zh', narrow: false, theme: 'light', unavailable: '这台电脑暂时连不上，稍后再试',
    drawerDenied: '没有权限打开这个位置', pickerDenied: '这台机器没有把这个目录开放给云鸢。',
    drawerPath: '这个位置打不开', pickerPath: '这个路径不对。',
  },
  {
    lang: 'en', narrow: true, theme: 'dark', unavailable: "This computer can't be reached right now. Try again shortly.",
    drawerDenied: "You don't have access to this location.", pickerDenied: 'This folder has not been opened to Kite on that machine.',
    drawerPath: "This location can't be opened.", pickerPath: 'That path is not valid.',
  },
] as const)('$lang: folder errors replace the listing inside the existing panel', async (words) => {
  locale.value = words.lang
  document.documentElement.setAttribute('data-theme', words.theme)
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: words.narrow && query === '(max-width: 760px)' }))
  const transport = vi.spyOn(kite as unknown as { send(frame: Frame): boolean }, 'send').mockReturnValue(true)
  const respond = (type: 'file.tree.response' | 'dir.list.response', response: Partial<FileTreeResponse> | Partial<DirListResponse>) => {
    const request = transport.mock.lastCall?.[0]
    expect(request?.type).toBe(type.replace('.response', '.request'))
    const { reqId, machineId, root, relPath, path } = request?.payload as BrowseRequest
    kite['dispatch'](JSON.stringify({ type, payload: { reqId, machineId, root, relPath, path, entries: [], ...response } }))
  }
  const rejects = [
    { payload: { errorCode: 'machine_unavailable' }, drawer: words.unavailable, picker: words.unavailable },
    { payload: { errorCode: 'not_authorized', error: 'Connector detail' }, drawer: words.drawerDenied, picker: words.pickerDenied },
    { payload: { errorCode: 'bad_path' }, drawer: words.drawerPath, picker: words.pickerPath },
    { payload: { error: 'Connector detail' }, drawer: 'Connector detail', picker: 'Connector detail' },
  ]
  const drawer = mount(FileDrawer, { props: { machineId: 'm1', root: '/ws', active: true, split: true }, attachTo: document.body })
  respond('file.tree.response', {})
  const picker = mount(DirPicker, { props: { machineId: 'm1', modal: true }, attachTo: document.body })
  const toasts = mount(ToastHost, { attachTo: document.body })
  try {
    respond('dir.list.response', { path: '/ws', entries: [{ name: 'src', isDir: true }] })
    await flushPromises()
    const pickerBody = picker.get('.dp-body').element
    const pickerHeader = picker.get('.dp-head').element
    const pickerFooter = picker.get('.dp-foot').element
    for (const { payload, picker: label } of rejects) {
      await picker.get('.dp-body .dp-row').trigger('click')
      respond('dir.list.response', payload)
      await flushPromises()
      expect(picker.get('.dp-body .dp-err').text()).toBe(label)
      expect(picker.find('.dp-body .dp-row').exists()).toBe(false)
      expect(picker.get('.dp-body').element).toBe(pickerBody)
      expect(picker.get('.dp-head').element).toBe(pickerHeader)
      expect(picker.get('.dp-foot').element).toBe(pickerFooter)
      await picker.get('[data-testid="dp-retry"]').trigger('click')
      respond('dir.list.response', { entries: [{ name: 'src', isDir: true }] })
      await flushPromises()
    }

    const drawerBody = drawer.get('.fd-drop').element
    const drawerTools = drawer.get('[data-testid="file-tools"]').element
    const previewPane = '[data-testid="file-preview-pane"]'
    expect(drawer.find(previewPane).exists()).toBe(!words.narrow)
    const drawerPreview = words.narrow ? null : drawer.get(previewPane).element
    const refresh = () => drawer.get('.fd-reload').trigger('click')
    const listing = () => ({ rows: drawer.findAll('.fd-drop .fd-row').map(row => row.text()), height: drawer.get('.fd-drop').element.getBoundingClientRect().height })
    for (const [index, { payload, drawer: label }] of rejects.entries()) {
      await refresh()
      respond('file.tree.response', { entries: [{ name: 'src', isDir: true, size: 0, mtime: 1 }] })
      await flushPromises()
      const before = listing()
      expect(before.rows[0]).toContain('src')
      await refresh()
      respond('file.tree.response', payload)
      await flushPromises()
      expect(toasts.findAll('[data-testid="toast"].warn').at(index)?.text()).toContain(t('files.refreshFailed'))
      expect(listing()).toEqual(before)
      treeCache.clear()
      await refresh()
      respond('file.tree.response', payload)
      await flushPromises()
      expect(drawer.get('.fd-drop .fd-err').text()).toBe(label)
      expect(drawer.find('.fd-drop .fd-row').exists()).toBe(false)
      expect(drawer.get('.fd-drop').element).toBe(drawerBody)
      expect(drawer.get('[data-testid="file-tools"]').element).toBe(drawerTools)
      expect(drawer.find(previewPane).exists()).toBe(!words.narrow)
      if (drawerPreview) expect(drawer.get(previewPane).element).toBe(drawerPreview)
    }
  } finally {
    for (const wrapper of [toasts, picker, drawer]) wrapper.unmount()
  }
})

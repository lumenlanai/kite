// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { pluginsApi, previewAppForExt } from '../api/plugins'
import { useAppsStore } from '../stores/apps'
import { locale } from '../i18n'
import FilePreview from './FilePreview.vue'

vi.mock('../api/plugins', async (orig) => {
  const m = await orig<typeof import('../api/plugins')>()
  return { ...m, previewAppForExt: vi.fn() }
})
const rawBytes = Uint8Array.from([0x50, 0x4b, 0x03, 0x04, 0x00, 1, 2, 3])
const pluginView = (handlers = [{ view: 'doc', extensions: ['.docx'], maxBytes: 8, extractTool: 'extract' }]) => ({
  installId: 'ad_viewer', kind: 'package', name: 'viewer', displayName: { zh: '文档查看', en: 'Viewer' },
  description: { zh: '', en: '' }, category: 'other', version: '1.0.0', source: 'official', scope: 'user',
  state: 'active', runOn: { kind: 'cloud' }, permissions: { tools: [], hosts: [], runOptions: [] },
  app: { views: [{ name: 'main', title: { zh: '主', en: 'Main' } }, { name: 'doc', title: { zh: '文档', en: 'Doc' } }], entry: 'main',
    navDefault: 'shown', uses: [], opens: '/apps/viewer', fileHandlers: handlers },
}) as never
const StubView = defineComponent({
  props: ['installId', 'view', 'name', 'bytes', 'maxBytes', 'fileHandlers'], emits: ['ready', 'failed'],
  template: '<div data-testid="app-file-stub">{{ view }} {{ name }} {{ bytes.length }} {{ maxBytes }}</div>',
})
const StubDialog = defineComponent({
  props: ['listing'], emits: ['close', 'installed'],
  template: '<button type="button" data-testid="preview-install-dialog" @click="$emit(\'installed\', \'ad_viewer\')">install</button>',
})
let send: ReturnType<typeof vi.spyOn>
let fetchMock: ReturnType<typeof vi.fn>
const ok = () => ({ reqId: 'r', machineId: 'm1', status: 'ok', name: 'report.docx', size: rawBytes.length, mode: 'presigned', ref: 'ref', getUrl: 'https://oss.example.com/f', digest: 'd' })

function serve() {
  send = vi.spyOn(kite, 'sendFileRequest').mockResolvedValue(ok() as never)
  fetchMock = vi.fn(async () => new Response(rawBytes))
  vi.stubGlobal('fetch', fetchMock)
}

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  vi.mocked(previewAppForExt).mockReset()
  if (!URL.createObjectURL) Object.assign(URL, { createObjectURL: () => 'blob:test', revokeObjectURL: () => {} })
})
afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

describe('FilePreview 文件处理应用扩展槽', () => {
  it('已装处理器：按 rawMaxBytes 取原始字节，交 AppFileView，不再带 officeKinds', async () => {
    useAppsStore().setPlugins([pluginView()])
    serve()
    const w = mount(FilePreview, {
      props: { machineId: 'm1', root: '/ws', relPath: 'report.docx', name: 'report.docx', embedded: true },
      global: { stubs: { AppFileView: StubView } },
    })
    await vi.waitFor(() => expect(w.find('[data-testid="app-file-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(w.get('[data-testid="app-file-stub"]').text()).toBe(`doc report.docx ${rawBytes.length} 8`)
    expect(send.mock.calls[0]![1]).toMatchObject({ rawMaxBytes: 8, maxBytes: 8 })
    expect(send.mock.calls[0]![1]).not.toHaveProperty('officeKinds')
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('未装处理器：按 ext 查一次目录，点安装弹框，装好后 appsStore.load(true) 原位刷新', async () => {
    const apps = useAppsStore()
    apps.setPlugins([])
    vi.mocked(previewAppForExt).mockResolvedValue({
      name: 'viewer', displayName: { zh: '文档查看', en: 'Viewer' }, description: { zh: '', en: '' }, category: 'other',
      version: '1.0.0', source: 'official', app: true, fileExtensions: ['.docx'],
    } as never)
    const list = vi.spyOn(pluginsApi, 'list').mockResolvedValue([pluginView() as never])
    serve()
    const w = mount(FilePreview, {
      props: { machineId: 'm1', root: '/ws', relPath: 'report.docx', name: 'report.docx', embedded: true },
      global: { stubs: { AppFileView: StubView, PreviewInstallDialog: StubDialog } },
    })
    await vi.waitFor(() => expect(w.find('[data-testid="preview-fallback-install"]').exists()).toBe(true), { timeout: 3000 })
    expect(w.get('[data-testid="preview-fallback-text"]').text()).toContain('文档查看')
    expect(previewAppForExt).toHaveBeenCalledWith('docx')
    expect(send).not.toHaveBeenCalled()
    await w.get('[data-testid="preview-fallback-install"]').trigger('click')
    expect(w.find('[data-testid="preview-install-dialog"]').exists()).toBe(true)
    await w.get('[data-testid="preview-install-dialog"]').trigger('click')
    await vi.waitFor(() => expect(w.find('[data-testid="app-file-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(list).toHaveBeenCalledWith()
    expect(w.get('[data-testid="app-file-stub"]').text()).toContain('doc report.docx')
  })

  it('视图失败码映射双语提示，永久失败不出现重试', async () => {
    useAppsStore().setPlugins([pluginView()])
    serve()
    const download = vi.fn()
    const w = mount(FilePreview, {
      props: { machineId: 'm1', root: '/ws', relPath: 'report.docx', name: 'report.docx', embedded: true, download },
      global: { stubs: { AppFileView: StubView } },
    })
    await vi.waitFor(() => expect(w.findComponent(StubView).exists()).toBe(true), { timeout: 3000 })
    w.findComponent(StubView).vm.$emit('failed', 'ooxml_encrypted')
    await flushPromises()
    expect(w.get('[data-testid="preview-fallback-text"]').text()).toBe('加密文件不支持预览')
    expect(w.find('[data-testid="preview-fallback-retry"]').exists()).toBe(false)
    expect(w.find('[data-testid="preview-fallback-download"]').exists()).toBe(true)
  })
  it('任意二进制扩展名（.epub）未装处理器时也按 ext 查目录并出安装卡', async () => {
    const apps = useAppsStore()
    apps.setPlugins([])
    vi.mocked(previewAppForExt).mockResolvedValue({
      name: 'epubviewer', displayName: { zh: '电子书', en: 'Ebook' }, description: { zh: '', en: '' }, category: 'other',
      version: '1.0.0', source: 'official', app: true, fileExtensions: ['.epub'],
    } as never)
    const w = mount(FilePreview, {
      props: { machineId: 'm1', root: '/ws', relPath: 'book.epub', name: 'book.epub', embedded: true },
      global: { stubs: { AppFileView: StubView, PreviewInstallDialog: StubDialog } },
    })
    await vi.waitFor(() => expect(w.find('[data-testid="preview-fallback-install"]').exists()).toBe(true), { timeout: 3000 })
    expect(previewAppForExt).toHaveBeenCalledWith('epub')
    expect(w.get('[data-testid="preview-fallback-text"]').text()).toContain('电子书')
  })

})

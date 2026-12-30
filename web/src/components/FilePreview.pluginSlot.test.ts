// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { pluginsApi, previewAppForExt, previewCatalogFailed } from '../api/plugins'
import { useAppsStore } from '../stores/apps'
import { locale } from '../i18n'
import FilePreview from './FilePreview.vue'
import KSelect from './ui/KSelect.vue'
import FileCard from './chat/FileCard.vue'
vi.mock('../api/plugins', async (orig) => {
  const m = await orig<typeof import('../api/plugins')>()
  return { ...m, previewAppForExt: vi.fn(), previewCatalogFailed: vi.fn(() => false) }
})
const rawBytes = Uint8Array.from([0x50, 0x4b, 0x03, 0x04, 0x00, 1, 2, 3])
const pluginView = (handlers = [{ view: 'doc', extensions: ['.docx'], maxBytes: 8, extractTool: 'extract' }], state = 'active') => ({
  installId: 'ad_viewer', kind: 'package', name: 'viewer', displayName: { zh: '文档查看', en: 'Viewer' }, description: { zh: '', en: '' },
  category: 'other', version: '1.0.0', source: 'official', scope: 'user', state, runOn: { kind: 'cloud' },
  permissions: { tools: [], hosts: [], runOptions: [] },
  app: { views: [{ name: 'main', title: { zh: '主', en: 'Main' } }, { name: 'doc', title: { zh: '文档', en: 'Doc' } }], entry: 'main',
    navDefault: 'shown', uses: [], opens: '/apps/viewer', fileHandlers: handlers },
}) as never
const StubView = defineComponent({ props: ['installId', 'view', 'name', 'bytes', 'maxBytes', 'fileHandlers'], emits: ['ready', 'failed'],
  template: '<div data-testid="app-file-stub">{{ view }} {{ name }} {{ bytes.length }} {{ maxBytes }}</div>' })
const StubDialog = defineComponent({ props: ['listing'], emits: ['close', 'installed'],
  template: '<button type="button" data-testid="preview-install-dialog" @click="$emit(\'installed\', \'ad_viewer\')">install</button>' })
let send: ReturnType<typeof vi.spyOn>
const ok = (name = 'report.docx', extra: Record<string, unknown> = {}) => ({ reqId: 'r', machineId: 'm1', status: 'ok', name, size: rawBytes.length, mode: 'presigned', ref: 'ref', getUrl: 'https://oss.example.com/f', digest: 'd', ...extra })
function serve(name = 'report.docx', extra: Record<string, unknown> = {}, bytes = rawBytes) {
  send = vi.spyOn(kite, 'sendFileRequest').mockResolvedValue(ok(name, extra) as never)
  vi.stubGlobal('fetch', vi.fn(async () => new Response(bytes)))
}
const mountView = (name = 'report.docx', stubs: Record<string, unknown> = {}) =>
  mount(FilePreview, { props: { machineId: 'm1', root: '/ws', relPath: name, name, embedded: true }, global: { stubs: { AppFileView: StubView, PreviewInstallDialog: StubDialog, ...stubs } } })
beforeEach(() => {
  setActivePinia(createPinia()); locale.value = 'zh'; vi.mocked(previewAppForExt).mockReset(); vi.mocked(previewCatalogFailed).mockReturnValue(false)
  if (!URL.createObjectURL) Object.assign(URL, { createObjectURL: () => 'blob:test', revokeObjectURL: () => {} })
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); document.body.innerHTML = '' })
describe('FilePreview 文件处理应用扩展槽', () => {
  it('已装处理器：按 rawMaxBytes 取原始字节交 AppFileView', async () => {
    useAppsStore().setPlugins([pluginView()]); serve()
    const w = mountView('report.docx', { AppFileView: StubView })
    await vi.waitFor(() => expect(w.find('[data-testid="app-file-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(w.get('[data-testid="app-file-stub"]').text()).toBe(`doc report.docx ${rawBytes.length} 8`)
    expect(send.mock.calls[0]![1]).toMatchObject({ rawMaxBytes: 8, maxBytes: 8 })
  })
  it('未装处理器：按 ext 查目录，安装后原位刷新；.epub 也走按需查询', async () => {
    const apps = useAppsStore(); apps.setPlugins([])
    vi.mocked(previewAppForExt).mockResolvedValue({ name: 'viewer', displayName: { zh: '文档查看', en: 'Viewer' }, description: { zh: '', en: '' }, category: 'other', version: '1.0.0', source: 'official', app: true, fileExtensions: ['.docx', '.epub'] } as never)
    const Host = defineComponent({ components: { FileCard, FilePreview }, data: () => ({ open: false, file: { name: 'report.docx', path: '/ws/report.docx', format: 'word', purpose: 'output', kind: 'file' } }),
      template: '<FilePreview v-if="open" machine-id="m1" root="/ws" rel-path="report.docx" name="report.docx" embedded /><FileCard v-else :file="file" layout="block" state="ok" @open="open = true" />' })
    const w = mount(Host, { global: { stubs: { AppFileView: StubView, PreviewInstallDialog: StubDialog } } })
    await w.get('[data-testid="file-card-main"]').trigger('click')
    const list = vi.spyOn(pluginsApi, 'list').mockResolvedValue([pluginView() as never]); serve()
    await vi.waitFor(() => expect(w.find('[data-testid="preview-fallback-install"]').exists()).toBe(true), { timeout: 3000 })
    expect(previewAppForExt).toHaveBeenCalledWith('docx'); expect(send).not.toHaveBeenCalled()
    await w.get('[data-testid="preview-fallback-install"]').trigger('click')
    await (await vi.waitFor(() => w.get('[data-testid="preview-install-dialog"]'), { timeout: 3000 })).trigger('click')
    await vi.waitFor(() => expect(w.find('[data-testid="app-file-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(list).toHaveBeenCalledWith({ kind: 'app' })
    w.unmount(); serve('book.epub'); const epub = mountView('book.epub')
    await vi.waitFor(() => expect(previewAppForExt).toHaveBeenCalledWith('epub'), { timeout: 3000 }); epub.unmount()
  })

  it('失败码映射双语，加密/损坏永久失败不出现重试', async () => {
    useAppsStore().setPlugins([pluginView()]); serve()
    const w = mountView('report.docx', { AppFileView: StubView })
    await vi.waitFor(() => expect(w.findComponent(StubView).exists()).toBe(true), { timeout: 3000 })
    w.findComponent(StubView).vm.$emit('failed', 'ooxml_encrypted'); await flushPromises()
    expect(w.get('[data-testid="preview-fallback-text"]').text()).toBe('加密文件不支持预览')
    expect(w.find('[data-testid="preview-fallback-retry"]').exists()).toBe(false)
  })
  it('已装处理器声明 .csv/.txt/.pdf 也不能抢占核心内置预览', async () => {
    useAppsStore().setPlugins([pluginView([{ view: 'doc', extensions: ['.csv', '.txt', '.pdf'], maxBytes: 8, extractTool: 'extract' }])])
    for (const [name, resp] of [
      ['data.csv', { contentB64: btoa('name,value\na,1\n'), size: 15 }],
      ['notes.txt', { contentB64: btoa('plain text'), size: 10 }],
      ['doc.pdf', { kind: 'pdf', mimeType: 'application/pdf', contentB64: btoa('%PDF'), size: 4 }],
    ] as const) {
      serve(name, resp, new Uint8Array())
      const w = mountView(name, { AppFileView: StubView })
      await vi.waitFor(() => expect(send).toHaveBeenCalled(), { timeout: 3000 }); await flushPromises()
      expect(w.find('[data-testid="app-file-stub"]').exists()).toBe(false)
      expect(send.mock.calls[0]![1]).not.toHaveProperty('rawMaxBytes')
      w.unmount(); send.mockRestore()
    }
  })
  it('目录失败显示重试而不当作未命中', async () => {
    useAppsStore().setPlugins([]); vi.mocked(previewAppForExt).mockResolvedValue(null); vi.mocked(previewCatalogFailed).mockReturnValue(true); serve()
    const w = mountView('book.docx', { AppFileView: StubView })
    await vi.waitFor(() => expect(w.find('[data-testid="preview-fallback-retry"]').exists()).toBe(true), { timeout: 3000 })
    expect(send).not.toHaveBeenCalled()
  })
  it('打开预览时等到账号保存的处理器读到了再挑；插件页先刷过列表也一样', async () => {
    const other = { ...(pluginView([{ view: 'main', extensions: ['.docx'], maxBytes: 8, extractTool: 'extract' }]) as object), installId: 'ad_other', name: 'other', source: 'third_party' }
    useAppsStore().setPlugins([other as never, pluginView()])
    let release!: (v: { extension: string; installId: string }[]) => void
    const prefs = vi.spyOn(pluginsApi, 'fileHandlerPreferences').mockReturnValue(new Promise((go) => { release = go }))
    serve()
    const w = mountView('report.docx')
    await vi.waitFor(() => expect(prefs).toHaveBeenCalled(), { timeout: 3000 }); await flushPromises()
    expect(send).not.toHaveBeenCalled()
    release([{ extension: '.docx', installId: 'ad_other' }])
    await vi.waitFor(() => expect(w.find('[data-testid="app-file-stub"]').text()).toContain('main report.docx'), { timeout: 3000 })
  })
  it('切换处理器：没存上之前不去读旧选择，也不弹回原来的应用', async () => {
    const other = { ...(pluginView([{ view: 'main', extensions: ['.docx'], maxBytes: 8, extractTool: 'extract' }]) as object), installId: 'ad_other', name: 'other', source: 'third_party' }
    useAppsStore().setPlugins([other as never, pluginView()])
    let saved = false
    let release!: () => void
    const prefs = vi.spyOn(pluginsApi, 'fileHandlerPreferences').mockImplementation(async () => [{ extension: '.docx', installId: saved ? 'ad_other' : 'ad_viewer' }])
    vi.spyOn(pluginsApi, 'setFileHandlerPreference').mockReturnValue(new Promise((go) => { release = () => { saved = true; go(undefined as never) } }))
    serve()
    const w = mountView('report.docx')
    const stub = () => w.find('[data-testid="app-file-stub"]').text()
    await vi.waitFor(() => expect(stub()).toContain('doc report.docx'), { timeout: 3000 })
    w.findComponent(KSelect).vm.$emit('change', 'ad_other'); await flushPromises()
    expect(prefs).toHaveBeenCalledTimes(1)
    expect(useAppsStore().handlerForExt('docx')?.app.installId).toBe('ad_other')
    release()
    await vi.waitFor(() => expect(stub()).toContain('main report.docx'), { timeout: 3000 })
    expect(useAppsStore().handlerForExt('docx')?.app.installId).toBe('ad_other')
  })
  it('已安装但停用：引导启用而不是重复安装', async () => {
    const apps = useAppsStore(); apps.setPlugins([pluginView(undefined, 'disabled')])
    vi.mocked(previewAppForExt).mockResolvedValue({ name: 'viewer', installId: 'ad_viewer', displayName: { zh: '文档查看', en: 'Viewer' }, description: { zh: '', en: '' }, category: 'other', version: '1.0.0', source: 'official', app: true, fileExtensions: ['.docx'] } as never)
    const setState = vi.spyOn(pluginsApi, 'setState').mockResolvedValue(pluginView() as never)
    vi.spyOn(pluginsApi, 'list').mockResolvedValue([pluginView() as never]); serve()
    const w = mountView('report.docx')
    await vi.waitFor(() => expect(w.find('[data-testid="preview-fallback-install"]').text()).toBe('启用预览应用'), { timeout: 3000 })
    expect(w.find('[data-testid="preview-install-dialog"]').exists()).toBe(false)
    await w.get('[data-testid="preview-fallback-install"]').trigger('click')
    await vi.waitFor(() => expect(w.find('[data-testid="app-file-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(setState).toHaveBeenCalledWith('ad_viewer', 'active')
  })
})

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import ActionFilesTab from './ActionFilesTab.vue'
import KSelect from '../ui/KSelect.vue'
import * as dossierApi from '../../api/actionDossier'
const files = [
  { path: 'report.docx', version: 1, bytes: 120, kind: 'action_file' }, { path: 'notes.txt', version: 1, bytes: 10, kind: 'action_file' },
  { path: 'readme.md', version: 1, bytes: 12, kind: 'action_file' }, { path: 'table.csv', version: 1, bytes: 20, kind: 'action_file' },
  { path: 'photo.png', version: 2, bytes: 30, kind: 'action_file' },
]
vi.mock('../../api/actionDossier', async (orig) => ({
  ...(await orig<typeof import('../../api/actionDossier')>()),
  listActionFilesLayer: async () => ({ files, folders: [], nextAfter: undefined }),
  listDocVersions: async (_task: string, path: string) => path === 'report.docx'
    ? [{ path, version: 1, createdAt: '2026-01-01T00:00:00Z' }, { path, version: 2, createdAt: '2026-01-02T00:00:00Z' }]
    : [{ path, version: 1, createdAt: '2026-01-01T00:00:00Z' }],
  readDoc: async (_task: string, path: string, opts?: { version?: number }) => ({ path, version: opts?.version ?? (path === 'photo.png' ? 2 : 1), size: files.find((f) => f.path === path)?.bytes ?? 1, text: path === 'notes.txt' ? '纯文本内容' : path === 'readme.md' ? '# 说明' : 'x', offset: 0, returned: 1, totalRunes: 1, truncated: false }),
  downloadDoc: vi.fn(async () => new Blob(['x'])),
}))
const StubPreview = defineComponent({ props: ['actionFile', 'name', 'embedded', 'download'], template: '<div data-testid="file-preview-stub">{{ actionFile.path }}@{{ actionFile.version }} {{ name }} {{ embedded }}</div>' })
async function mountTab() {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: { template: '<div />' } }] })
  await router.push('/')
  return mount(ActionFilesTab, {
    props: { taskId: 't1', total: files.length, stamp: 1, revision: 1 },
    global: { plugins: [router], stubs: { FilePreview: StubPreview, MarkdownRenderer: defineComponent({ props: ['text'], template: '<div data-testid="md-stub">{{ text }}</div>' }) } },
    attachTo: document.body,
  })
}
beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh' })
afterEach(() => { document.body.innerHTML = '' })
describe('ActionFilesTab 文件预览', () => {
  it('.docx/.csv/.png 挂 FilePreview，外层预览态单一滚动容器；切版本后预览和下载都用新版本', async () => {
    const w = await mountTab()
    await vi.waitFor(() => expect(w.find('[data-testid="file-preview-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(w.get('.afl-view').classes()).toContain('afl-view--preview')
    for (const [path, version] of [['table.csv', 1], ['photo.png', 2]] as const) {
      await w.get(`[data-testid="afl-row-f:${path}"]`).trigger('click')
      await vi.waitFor(() => expect(w.get('[data-testid="file-preview-stub"]').text()).toContain(`${path}@${version}`), { timeout: 3000 })
    }
    await w.get('[data-testid="afl-row-f:report.docx"]').trigger('click')
    await vi.waitFor(() => expect(w.findComponent(KSelect).exists()).toBe(true), { timeout: 3000 })
    w.findComponent(KSelect).vm.$emit('change', '2')
    await vi.waitFor(() => expect(w.get('[data-testid="file-preview-stub"]').text()).toContain('report.docx@2'), { timeout: 3000 })
    await w.get('[data-testid="afl-download"]').trigger('click'); await flushPromises()
    expect(vi.mocked(dossierApi.downloadDoc)).toHaveBeenCalledWith('t1', 'report.docx', 2)
  })
  it('.md 保留 MarkdownRenderer，.txt 保留 <pre>，两者不挂 FilePreview', async () => {
    const w = await mountTab()
    await vi.waitFor(() => expect(w.find('[data-testid="file-preview-stub"]').exists()).toBe(true), { timeout: 3000 })
    await w.get('[data-testid="afl-row-f:readme.md"]').trigger('click')
    await vi.waitFor(() => expect(w.find('[data-testid="md-stub"]').exists()).toBe(true), { timeout: 3000 })
    expect(w.get('.afl-view').classes()).not.toContain('afl-view--preview')
    expect(w.find('[data-testid="file-preview-stub"]').exists()).toBe(false)
    await w.get('[data-testid="afl-row-f:notes.txt"]').trigger('click')
    await vi.waitFor(() => expect(w.get('[data-testid="afl-text"] pre').text()).toBe('纯文本内容'), { timeout: 3000 })
    expect(w.find('[data-testid="md-stub"]').exists()).toBe(false)
    expect(w.find('[data-testid="file-preview-stub"]').exists()).toBe(false)
  })

})

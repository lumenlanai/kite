import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAppsStore } from '../../stores/apps'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import FileCard, { type FileCardFile } from './FileCard.vue'
import type { FileCardState } from './useFileProbe'

const f = (over: Partial<FileCardFile> = {}): FileCardFile => ({ name: 'report.docx', path: '/ws/out/report.docx', format: 'word', purpose: 'output', kind: 'file', ...over })
const card = (state: FileCardState, file = f(), layout: 'block' | 'inline' = 'block', extra: Record<string, unknown> = {}) =>
  mount(FileCard, { props: { file, layout, state, ...extra } })

const fileApp = {
  installId: 'ad_file', kind: 'package', name: 'fileapp', displayName: { zh: '文件应用', en: 'Files' },
  description: { zh: '', en: '' }, category: 'other', version: '1.0.0', source: 'official', scope: 'user', state: 'active',
  runOn: { kind: 'cloud' }, permissions: { tools: [], hosts: [], runOptions: [] },
  app: { views: [{ name: 'main', title: { zh: '主', en: 'Main' } }, { name: 'doc', title: { zh: '文档', en: 'Doc' } }], entry: 'main',
    navDefault: 'shown', uses: [], opens: '/apps/fileapp',
    fileHandlers: [{ view: 'doc', extensions: ['.docx', '.xlsx', '.pptx'], maxBytes: 4096 }] },
} as never
beforeEach(() => {
  setActivePinia(createPinia())
  useAppsStore().setPlugins([fileApp])
  locale.value = 'zh'
})
afterEach(() => { locale.value = 'zh' })

describe('块卡各状态', () => {
  const cases: { state: FileCardState; file?: FileCardFile; shown: string; clickable: boolean; download: boolean; zh: string; en: string }[] = [
    { state: 'ok', shown: 'ok', clickable: true, download: true, zh: '生成的文件', en: 'Created file' },
    { state: 'unknown', shown: 'unknown', clickable: true, download: true, zh: '生成的文件', en: 'Created file' },
    { state: 'missing', shown: 'missing', clickable: false, download: false, zh: '已删除', en: 'Deleted' },
    { state: 'outside', shown: 'outside', clickable: false, download: false, zh: '不在对话文件夹里', en: 'Outside this folder' },
    { state: 'offline', shown: 'offline', clickable: false, download: false, zh: '电脑离线', en: 'Computer offline' },
    { state: 'missing', file: f({ kind: 'link', path: 'https://example.com/a', name: 'example.com', format: 'web', purpose: undefined }), shown: 'link', clickable: true, download: false, zh: 'example.com', en: 'example.com' },
    { state: 'ok', file: f({ kind: 'live', path: undefined, name: '季度复盘', format: 'slides', purpose: undefined }), shown: 'live', clickable: false, download: false, zh: '', en: '' },
  ]
  for (const c of cases) {
    it(`${c.shown}`, async () => {
      const w = card(c.state, c.file)
      const root = w.get('[data-testid="file-card"]')
      expect(root.attributes('data-state')).toBe(c.shown)
      expect(root.classes()).toContain(`filecard-${c.shown}`)
      const main = w.get('[data-testid="file-card-main"]')
      expect(main.element.tagName).toBe(c.clickable ? 'BUTTON' : 'SPAN')
      expect(w.find('[data-testid="file-card-download"]').exists()).toBe(c.download)
      expect(w.find('[data-testid="file-card-slash"]').exists()).toBe(c.shown === 'missing')
      const sub = w.get('[data-testid="file-card-sub"]').text()
      if (c.zh) expect(sub).toContain(c.zh)
      expect(sub).not.toBe('')
      locale.value = 'en'
      await nextTick()
      const subEn = w.get('[data-testid="file-card-sub"]').text()
      if (c.en) expect(subEn).toContain(c.en)
      expect(subEn).not.toMatch(/[\u4e00-\u9fff]/)
    })
  }

  it('上传附件没有用途：第二行是「格式名 · 大小」，没有大小就只写格式名', () => {
    const w = card('ok', f({ purpose: undefined }), 'block', { size: 2048 })
    expect(w.get('[data-testid="file-card-sub"]').text()).toBe('文档 · 2 KB')
    const w2 = card('ok', f({ purpose: undefined }))
    expect(w2.get('[data-testid="file-card-sub"]').text()).toBe('文档')
  })

  it('表格定位与页码进第二行', () => {
    expect(card('ok', f({ name: 'a.xlsx', format: 'sheet', locator: { sheet: '汇总', range: 'A1:F20' } })).get('[data-testid="file-card-sub"]').text()).toBe('汇总 · A1:F20')
    expect(card('ok', f({ name: 'a.pdf', format: 'pdf', locator: { page: 3 } })).get('[data-testid="file-card-sub"]').text()).toContain('3')
  })

  it('离线提示带电脑名；没有名字说「那台电脑」一类的话', () => {
    const w = card('offline', f(), 'block', { machineName: '工作室 Mac' })
    expect(w.get('[data-testid="file-card-main"]').attributes('title')).toContain('工作室 Mac')
    const w2 = card('offline')
    expect(w2.get('[data-testid="file-card-main"]').attributes('title')).not.toBe('')
  })

  it('文件名太长中间省略，完整名在悬停提示里', () => {
    const long = '草稿第三版-最终-确认版-请勿外传-客户反馈汇总-第二轮修订稿-法务意见已合并.pdf'
    const w = card('ok', f({ name: long, format: 'pdf' }))
    const n = w.get('.filecard-name')
    expect(n.text()).toContain('…')
    expect(n.text().endsWith('.pdf')).toBe(true)
    expect(n.attributes('title')).toBe(long)
  })
})

describe('行内签', () => {
  it('在：与正文路径小卡同一种样子、可点', () => {
    const w = card('ok', f({ name: 'readme.md', format: 'markdown' }), 'inline')
    const el = w.get('[data-testid="file-card"]')
    expect(el.element.tagName).toBe('BUTTON')
    expect(el.classes()).toEqual(expect.arrayContaining(['md-path', 'ok', 'filecard-inline']))
  })
  it('已删除：虚线态类名、不可点、带「已删除」', () => {
    const w = card('missing', f({ name: 'readme.md', format: 'markdown' }), 'inline')
    const el = w.get('[data-testid="file-card"]')
    expect(el.element.tagName).toBe('SPAN')
    expect(el.classes()).toEqual(expect.arrayContaining(['md-path', 'missing']))
    expect(el.text()).toContain('已删除')
    expect(w.find('[data-testid="file-card-slash"]').exists()).toBe(true)
  })
  it('不在文件夹里 / 离线：淡下去、不可点', () => {
    for (const s of ['outside', 'offline'] as const) {
      const el = card(s, f({ name: 'readme.md', format: 'markdown' }), 'inline').get('[data-testid="file-card"]')
      expect(el.element.tagName).toBe('SPAN')
      expect(el.classes()).toEqual(expect.arrayContaining(['ok', 'dim']))
    }
  })
})

describe('点主体的分流', () => {
  it('老格式、压缩包和未装应用的未知格式：点主体进预览入口，独立下载仍在', async () => {
    useAppsStore().setPlugins([])
    for (const [name, format] of [['a.doc', 'word'], ['a.xls', 'sheet'], ['a.ppt', 'slides'], ['a.zip', 'archive'], ['a.epub', 'file']]) {
      const w = card('ok', f({ name, format }))
      await w.get('[data-testid="file-card-main"]').trigger('click')
      expect(w.emitted('open')).toHaveLength(1)
      expect(w.emitted('download')).toBeUndefined()
      await w.get('[data-testid="file-card-download"]').trigger('click')
      expect(w.emitted('download')).toHaveLength(1)
    }
  })
  it('md / pdf / html / 图片 / docx / xlsx / pptx / csv：打开预览', async () => {
    for (const [name, format] of [['a.md', 'markdown'], ['a.pdf', 'pdf'], ['a.html', 'web'], ['a.png', 'image'], ['a.go', 'code'], ['a.docx', 'word'], ['a.xlsx', 'sheet'], ['a.pptx', 'slides'], ['a.csv', 'sheet']]) {
      const w = card('ok', f({ name, format }))
      await w.get('[data-testid="file-card-main"]').trigger('click')
      expect(w.emitted('open')).toHaveLength(1)
      expect(w.emitted('download')).toBeUndefined()
    }
  })
  it('网址：打开', async () => {
    const w = card('unknown', f({ kind: 'link', path: 'https://example.com', name: 'example.com', format: 'web' }))
    await w.get('[data-testid="file-card-main"]').trigger('click')
    expect(w.emitted('open')).toHaveLength(1)
  })
  it('右侧下载按钮常驻：不触发主体', async () => {
    const w = card('ok', f({ name: 'a.md', format: 'markdown' }))
    await w.get('[data-testid="file-card-download"]').trigger('click')
    expect(w.emitted('download')).toHaveLength(1)
    expect(w.emitted('open')).toBeUndefined()
  })
  it('已删除 / 离线：点了什么都不发生', async () => {
    for (const s of ['missing', 'offline', 'outside'] as const) {
      const w = card(s)
      await w.get('[data-testid="file-card-main"]').trigger('click')
      expect(w.emitted('open')).toBeUndefined()
      expect(w.emitted('download')).toBeUndefined()
    }
  })
})

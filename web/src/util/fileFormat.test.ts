import { describe, expect, it } from 'vitest'
import { existsSync, readdirSync } from 'node:fs'
import { resolve } from 'node:path'
import { FILE_FORMATS, FILE_FORMAT_TABLE, fileFormatOf, iconOfFormat, previewable } from './fileFormat'
import { createPinia, setActivePinia } from 'pinia'
import { useAppsStore } from '../stores/apps'
import { iconFor } from './attachmentKind'

// 格式表：每个扩展名 → 格式 → 图标文件真的在 public/icons/file/ 下。
// vitest 在 apps/kite-web 下运行。
const ICON_DIR = `${resolve(process.cwd(), 'public/icons/file')}/`
const iconFile = (url: string) => `${ICON_DIR}${url.replace('/icons/file/', '')}`

describe('格式表', () => {
  it('每个扩展名都认得、大小写不敏感，图标文件都在', () => {
    for (const row of FILE_FORMAT_TABLE) {
      for (const ext of row.exts) {
        expect(fileFormatOf(`a.${ext}`)).toBe(row.format)
        expect(fileFormatOf(`A.${ext.toUpperCase()}`)).toBe(row.format)
        const icon = iconOfFormat(fileFormatOf(`a.${ext}`))
        expect(existsSync(iconFile(icon)), icon).toBe(true)
      }
    }
  })
  it('认不出、没有扩展名、以点开头：都是 file，图标也在', () => {
    for (const n of ['a.unknownext', 'Makefile', '.env', 'a.']) expect(fileFormatOf(n)).toBe('file')
    expect(existsSync(iconFile(iconOfFormat('file')))).toBe(true)
    expect(iconOfFormat('not-a-format')).toBe('/icons/file/file.svg')
  })
  it('一个扩展名只属于一种格式', () => {
    const all = FILE_FORMAT_TABLE.flatMap((r) => r.exts)
    expect(new Set(all).size).toBe(all.length)
  })
  it('图标目录里正好是 13 种格式 + 已删除角标，没有多余的旧图标', () => {
    const files = readdirSync(ICON_DIR).sort()
    expect(files).toEqual([...FILE_FORMATS.map((f) => `${f}.svg`), 'missing.svg'].sort())
  })
  it('输入框与气泡共用这一份图标', () => {
    expect(iconFor('季度报告.docx')).toBe('/icons/file/word.svg')
    expect(iconFor('a.zip')).toBe('/icons/file/archive.svg')
  })
  it('能不能在网页里预览：核心内置类型直接可预览，Office/未知扩展名看已装文件处理应用', () => {
    for (const n of ['a.doc', 'a.xls', 'a.ppt', 'a.xlsm', 'a.zip', 'a.docx', 'a.xlsx', 'a.pptx', 'a.epub']) expect(previewable(n)).toBe(false)
    for (const n of ['a.md', 'a.pdf', 'a.html', 'a.png', 'a.txt', 'a.go', 'a.csv', 'a.tsv']) expect(previewable(n)).toBe(true)
    setActivePinia(createPinia())
    useAppsStore().setPlugins([{
      installId: 'ad_reader', kind: 'package', name: 'reader', displayName: { zh: '读取器', en: 'Reader' },
      description: { zh: '', en: '' }, category: 'other', version: '1.0.0', source: 'official', scope: 'user', state: 'active',
      runOn: { kind: 'cloud' }, permissions: { tools: [], hosts: [], runOptions: [] },
      app: { views: [{ name: 'main', title: { zh: '主', en: 'Main' } }, { name: 'doc', title: { zh: '文档', en: 'Doc' } }],
        entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/reader',
        fileHandlers: [{ view: 'doc', extensions: ['.docx', '.epub'], maxBytes: 4096 }] },
    } as never])
    expect(previewable('a.docx')).toBe(true)
    expect(previewable('a.epub')).toBe(true)
    expect(previewable('a.doc')).toBe(false)
  })
})

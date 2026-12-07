import { describe, expect, it } from 'vitest'
import { fileRefPath, insertSpaced, parseFileRef } from './fileRefText'

const ref = (over = {}) => ({ machineId: 'm1', root: '/ws/proj', relPath: 'src/a.ts', isDir: false, ...over })

describe('文件栏拖来的路径', () => {
  it('根目录就是工作目录：相对路径；目录末尾加「/」', () => {
    expect(fileRefPath(ref(), '/ws/proj')).toBe('src/a.ts')
    expect(fileRefPath(ref({ relPath: 'src', isDir: true }), '/ws/proj/')).toBe('src/')
    expect(fileRefPath(ref({ relPath: '', isDir: true }), '/ws/proj')).toBe('./')
  })
  it('根目录不是工作目录：绝对路径', () => {
    expect(fileRefPath(ref({ root: '/other/lib' }), '/ws/proj')).toBe('/other/lib/src/a.ts')
    expect(fileRefPath(ref({ root: '/other/lib/', relPath: 'pkg', isDir: true }), '/ws/proj')).toBe('/other/lib/pkg/')
    expect(fileRefPath(ref({ root: 'C:\\work\\p', relPath: 'src/a.ts' }), 'D:\\x')).toBe('C:\\work\\p\\src\\a.ts')
  })
  it('没有工作目录时不当成同一个目录，一律给绝对路径', () => {
    expect(fileRefPath(ref(), '')).toBe('/ws/proj/src/a.ts')
  })
  it('认不出的内容返回 null', () => {
    expect(parseFileRef('x')).toBeNull()
    expect(parseFileRef('{"root":"/a"}')).toBeNull()
    expect(parseFileRef(JSON.stringify(ref()))).toEqual(ref())
  })
})

describe('插进输入框', () => {
  it('前后各保证一个空格；已有空白不重复补', () => {
    expect(insertSpaced('', 0, 0, 'a.ts')).toEqual({ text: 'a.ts ', caret: 5 })
    expect(insertSpaced('看看', 2, 2, 'a.ts')).toEqual({ text: '看看 a.ts ', caret: 8 })
    expect(insertSpaced('看看 ', 3, 3, 'a.ts').text).toBe('看看 a.ts ')
    expect(insertSpaced('前 后', 1, 1, 'a.ts').text).toBe('前 a.ts 后')
    expect(insertSpaced('前后', 1, 1, 'a.ts').text).toBe('前 a.ts 后')
  })
  it('选区被替换', () => {
    expect(insertSpaced('读 xx 吧', 2, 4, 'a.ts').text).toBe('读 a.ts 吧')
  })
})

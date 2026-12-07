// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { useAttachments } from './useAttachments'
import { uploadedOfPath, MAX_ATTACHMENT_COUNT } from '../api/attachments'
import { inRoot } from '../api/chatData'
import { locale } from '../i18n'

// 撤回放回输入框的已上传条目：没有本机文件，只有送达记录里的信息；直接算已上传到本会话，不重新上传。
const upload = vi.fn()
vi.mock('../api/attachments', async (orig) => ({
  ...(await orig<typeof import('../api/attachments')>()),
  uploadSessionAttachment: (...a: unknown[]) => upload(...a),
}))

const att = (n: number, over = {}) => ({ kind: 'image' as const, path: `/ws/proj/.kite-uploads/p${n}.png`, name: `p${n}.png`, mime: 'image/png', size: 68, ...over })
let sid = 0
const make = () => {
  const id = `s-restore-${++sid}`
  return useAttachments({ session: () => id })
}

beforeEach(() => { upload.mockReset(); upload.mockResolvedValue({ root: '/ws/proj', path: '.kite-uploads/mine.txt', name: 'mine.txt' }); locale.value = 'zh' })

describe('uploadedOfPath', () => {
  it('还原成上传结果，再用 inRoot 拼回的就是原来的绝对路径', () => {
    for (const p of ['/ws/proj/.kite-uploads/a.png', '/.kite-uploads/a.png', '/ws/proj/sub dir/.kite-uploads/中文 名.png', '/ws/plain/b.txt']) {
      const u = uploadedOfPath(p, 'x')
      expect(inRoot(u.root, u.path)).toBe(p)
    }
    expect(uploadedOfPath('/ws/proj/.kite-uploads/a.png', 'a.png')).toEqual({ root: '/ws/proj', path: '.kite-uploads/a.png', name: 'a.png' })
  })
})

describe('useAttachments.restore', () => {
  it('条目没有本机文件，展示信息取自记录，已算上传好；uploadAll 不上传、给回原路径', async () => {
    const a = make()
    const s = `s-restore-${sid}`
    a.restore([att(1), att(2, { mime: undefined, size: undefined })])
    expect(a.items.value).toHaveLength(2)
    const [x, y] = a.items.value
    expect(x).toMatchObject({ name: 'p1.png', mime: 'image/png', size: 68, remotePath: '/ws/proj/.kite-uploads/p1.png', state: 'ready', forSession: s })
    expect(x!.file).toBeUndefined()
    expect(y).toMatchObject({ name: 'p2.png', mime: '', size: 0 })
    const done = await a.uploadAll(s)
    expect(upload).not.toHaveBeenCalled()
    expect(done!.map((u) => inRoot(u.root, u.path))).toEqual(['/ws/proj/.kite-uploads/p1.png', '/ws/proj/.kite-uploads/p2.png'])
    expect(a.uploading.value).toBe(false)
    expect(a.failed.value).toBe(false)
  })

  it('一次最多 10 个：多出的不放回，并沿用现有提示', () => {
    const a = make()
    a.restore(Array.from({ length: MAX_ATTACHMENT_COUNT + 2 }, (_, i) => att(i)))
    expect(a.items.value).toHaveLength(MAX_ATTACHMENT_COUNT)
    expect(a.note.value).toContain('2')
  })

  it('已有附件时接在后面一起算数量；条目可以逐个移除', () => {
    const a = make()
    a.add([new File(['x'], 'mine.txt', { type: 'text/plain' })])
    a.restore([att(1)])
    expect(a.items.value.map((i) => i.name)).toEqual(['mine.txt', 'p1.png'])
    a.remove(a.items.value[1]!.id)
    expect(a.items.value.map((i) => i.name)).toEqual(['mine.txt'])
  })
})

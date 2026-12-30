import { beforeEach, describe, expect, it, vi } from 'vitest'
import { clearPreviewCatalogCache, pluginsApi, previewAppForExt, previewCatalogFailed } from './plugins'
const listing = { name: 'viewer', displayName: { zh: '查看', en: 'Viewer' }, description: { zh: '', en: '' }, category: 'other', version: '1.0.0', source: 'official', app: true, fileExtensions: ['.docx'] } as never
beforeEach(() => { vi.restoreAllMocks(); clearPreviewCatalogCache() })
describe('previewAppForExt 目录查询', () => {
  it('按游标有界续查、失败不缓存、空结果缓存', async () => {
    const catalog = vi.spyOn(pluginsApi, 'catalog')
      .mockResolvedValueOnce({ items: [], nextCursor: 'c1' } as never)
      .mockResolvedValueOnce({ items: [listing], nextCursor: '' } as never)
    await expect(previewAppForExt('.docx')).resolves.toMatchObject({ name: 'viewer' })
    expect(catalog.mock.calls).toEqual([[{ kind: 'app', ext: '.docx' }], [{ kind: 'app', ext: '.docx', cursor: 'c1' }]])
    catalog.mockRejectedValueOnce(new Error('timeout'))
    await expect(previewAppForExt('pptx')).resolves.toBeNull()
    expect(previewCatalogFailed('.pptx')).toBe(true)
    catalog.mockResolvedValueOnce({ items: [], nextCursor: '' } as never)
    await expect(previewAppForExt('pptx')).resolves.toBeNull()
    expect(previewCatalogFailed('.pptx')).toBe(false)
    await previewAppForExt('pptx')
    expect(catalog).toHaveBeenCalledTimes(4)
  })
})

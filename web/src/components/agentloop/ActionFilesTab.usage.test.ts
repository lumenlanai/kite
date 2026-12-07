// @vitest-environment jsdom
import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import { storageSize } from '../../util/storageSize'
import type { DossierUsage } from '../../wire/events'
import ActionFilesTab from './ActionFilesTab.vue'

const layer = vi.hoisted(() => ({ files: [] as unknown[] }))
vi.mock('../../api/actionDossier', () => ({ listActionFilesLayer: async () => ({ files: layer.files, folders: [] }), listDocVersions: async () => [], readDoc: async () => ({ path: 'a.md', version: 1, size: 1, text: 'x', offset: 0, returned: 1, totalRunes: 1, truncated: false }) }))
const M = 1 << 20
const u = (state: string, used: number, limit: number, next = 0) => ({ state, usedBytes: used * M, limitBytes: limit * M, maxLimitBytes: 512 * M, ...(next ? { nextLimitBytes: next * M } : {}) }) as DossierUsage

// 文件页签左栏底部固定一行用量：有文件、没文件都在；快满 / 满了给「加大」，到上限给「已到上限」，宽裕时只有字和进度条。
it('文件页签底部的档案用量行按状态出字与按钮，空目录也显示', async () => {
  locale.value = 'zh'
  const file = { path: 'a.md', version: 1, bytes: 1, kind: 'action_file' }
  for (const [files, usage, act] of [[[file], u('ok', 40, 128), ''], [[], u('near', 121, 128, 256), `加大到 ${storageSize(256 * M)}`], [[file], u('full', 500, 512), '已到上限']] as const) {
    layer.files = [...files]
    const w = mount(ActionFilesTab, { props: { taskId: 't1', total: files.length, stamp: 1, revision: 1, usage } })
    await flushPromises()
    expect(w.find('[data-testid=dur-line]').text()).toBe(`档案已用 ${storageSize(usage.usedBytes)} / ${storageSize(usage.limitBytes)}`)
    expect(w.find('[data-testid=action-files-empty]').exists()).toBe(!files.length)
    expect(w.find('.dur-acts').exists() ? w.find('.dur-acts').text() : '').toBe(act)
    w.unmount()
  }
})

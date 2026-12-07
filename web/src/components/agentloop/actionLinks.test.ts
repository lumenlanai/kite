// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
// 行动页要读示例档案：只把 mock 开关打开，其余（含生态产品地址）照旧。
vi.mock('../../api/config', async (orig) => {
  const m = await orig<typeof import('../../api/config')>()
  return { ...m, config: { ...m.config, mock: true } }
})

beforeEach(() => {
  locale.value = 'zh'
  setActivePinia(createPinia())
})
afterEach(() => vi.clearAllMocks())

describe('行动概览', () => {
  it('概览与页头都没有「项目 / 知更版本 / 巡枝验收 / 达成条件」四项开工清单', async () => {
    const { codenameListItems } = await import('../../api/actionDossierMock')
    const { default: ActionCodenamePage } = await import('./ActionCodenamePage.vue')
    const taskId = String(codenameListItems()[0].id)
    const group = { key: taskId, kind: 'task', taskId, name: 'Kite', codename: 'Kite', members: [], former: [], sessions: [], total: 0, active: 0, runningMembers: 0 }
    const w = mount(ActionCodenamePage, { props: { group: group as never } })
    await flushPromises()
    ;(w.vm as unknown as { tab: string }).tab = 'overview'
    await flushPromises()

    const zh = w.text()
    expect(w.find('[data-testid^="kickoff"]').exists()).toBe(false)
    expect(zh).not.toMatch(/开工清单|知更版本|巡枝验收/)
    locale.value = 'en'
    await nextTick()
    expect(w.find('[data-testid^="kickoff"]').exists()).toBe(false)
    expect(w.text()).not.toMatch(/kickoff|Robin version|Flicker acceptance/i)
  })
})

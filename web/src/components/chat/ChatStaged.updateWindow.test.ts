// @vitest-environment jsdom
import { mount } from '@vue/test-utils'
import { expect, it } from 'vitest'
import { locale } from '../../i18n'
import { formatDateTime } from '../../util/datetime'
import type { StagedList } from '../../wire/events'
import ChatStaged from './ChatStaged.vue'

it('reuses the queue heading when messages wait for a computer update', async () => {
  const prior = locale.value
  locale.value = 'zh'
  const list: StagedList = {
    sessionId: 'session', rev: 1, mode: 'auto', max: 10, busy: false, sendNow: true,
    items: [{ id: 'item', text: 'Queued message', at: 1 }],
  }
  const w = mount(ChatStaged, { props: { list, loadPreview: async () => null } })
  try {
    const heading = () => w.get('[data-testid="chat-staged-title"]')
    const original = heading().element
    const before = original.getBoundingClientRect()
    const updateUntil = new Date(2026, 11, 10, 15, 30).getTime()
    const t = formatDateTime(updateUntil, { year: undefined, month: undefined, day: undefined })
    await w.setProps({ list: { ...list, waitFor: 'update', updateUntil } })
    expect(heading().text()).toBe(`等这台电脑更新完再按顺序发送，最晚 ${t} · 1\u00a0条`)
    expect(heading().element).toBe(original)
    expect(heading().element.getBoundingClientRect().height).toBe(before.height)
    await w.setProps({ list })
    expect(heading().text()).toBe('这一轮结束后逐条送出 · 1 条')
  } finally {
    w.unmount()
    locale.value = prior
  }
})

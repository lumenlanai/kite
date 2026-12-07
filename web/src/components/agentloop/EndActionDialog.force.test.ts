// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import type { TaskEndPreview } from '../../api/tasks'

// 强制结束：只留一条「强制结束」，一次跳过没完成的条件和复盘，不再一道一道放行。
// 生产现场：项目管理应用判据没收齐 + 复盘没写，旧的「跳过复盘」只放掉复盘那道，条件那道照样拦着，点了像没反应。
const api = vi.hoisted(() => ({
  previewTaskEnd: vi.fn(),
  prepareTaskEnd: vi.fn(),
  endTask: vi.fn(),
}))
vi.mock('../../api/tasks', async (orig) => ({ ...(await orig<typeof import('../../api/tasks')>()), ...api }))

const blockedPreview: TaskEndPreview = {
  taskId: 'tk_1', title: 'DS 可用', status: 'blocked', canEnd: false, sessions: [],
  mainReach: { canAsk: false, reason: 'main_not_running' },
  blockers: [
    { code: 'action_criteria_open', items: [], actions: [] },
    { code: 'retro_missing', path: '报告/复盘.md', actions: ['recheck'] },
  ],
}

const INTERNAL = /force|skip_retro|action_criteria_open|retro_missing|confirmationToken/

describe('结束会话：强制结束', () => {
  beforeAll(() => {
    HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) { this.setAttribute('open', '') }
  })
  beforeEach(() => {
    locale.value = 'zh'
    api.previewTaskEnd.mockResolvedValue(blockedPreview)
    api.prepareTaskEnd.mockResolvedValue({ confirmationToken: 'ticket-1' })
    api.endTask.mockResolvedValue({ status: 'ended' })
  })
  afterEach(() => { vi.clearAllMocks(); document.body.innerHTML = '' })

  it('有缺项时只给一个「强制结束」，确认后一次带上强制结束并结束', async () => {
    const { default: EndActionDialog } = await import('./EndActionDialog.vue')
    const w = mount(EndActionDialog, { props: { taskId: 'tk_1' }, attachTo: document.body })
    await flushPromises()

    expect(document.querySelector('[data-testid="end-act-skip_retro"]')).toBeNull()
    const force = document.querySelector<HTMLButtonElement>('[data-testid="end-force"]')
    expect(force?.textContent?.trim()).toBe('强制结束')
    force!.click()
    await flushPromises()

    // 确认框要和外层模态 dialog 一起在顶层：挂到 body 会被顶层盖住，看不到也点不到。
    expect(document.querySelector('dialog.end-action .cd-mask')).not.toBeNull()
    expect(document.body.textContent).toContain('强制结束这个会话？')
    expect(document.body.textContent).toContain('没完成的条件和复盘检查都会跳过，直接结束。')
    expect(document.body.textContent).not.toMatch(INTERNAL)
    document.querySelector<HTMLButtonElement>('.cd-confirm')!.click()
    await flushPromises()

    expect(api.prepareTaskEnd).toHaveBeenCalledTimes(1)
    expect(api.prepareTaskEnd.mock.calls[0]![1]).toMatchObject({ force: true, summary: 'none' })
    expect(api.endTask).toHaveBeenCalledWith('tk_1', { confirmationToken: 'ticket-1' })
    expect(w.emitted('ended')).toHaveLength(1)
    w.unmount()
  })

  it('没有缺项时不出现「强制结束」', async () => {
    api.previewTaskEnd.mockResolvedValue({ ...blockedPreview, status: 'ready', canEnd: true, blockers: [] })
    const { default: EndActionDialog } = await import('./EndActionDialog.vue')
    const w = mount(EndActionDialog, { props: { taskId: 'tk_1' }, attachTo: document.body })
    await flushPromises()
    expect(document.querySelector('[data-testid="end-force"]')).toBeNull()
    w.unmount()
  })

  it('英文界面：按钮与确认框都是英文', async () => {
    locale.value = 'en'
    const { default: EndActionDialog } = await import('./EndActionDialog.vue')
    const w = mount(EndActionDialog, { props: { taskId: 'tk_1' }, attachTo: document.body })
    await flushPromises()
    const force = document.querySelector<HTMLButtonElement>('[data-testid="end-force"]')
    expect(force?.textContent?.trim()).toBe('Force end')
    force!.click()
    await flushPromises()
    expect(document.body.textContent).toContain('Force end this session?')
    expect(document.body.textContent).not.toContain('强制结束')
    w.unmount()
  })
})

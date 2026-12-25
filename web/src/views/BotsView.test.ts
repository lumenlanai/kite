// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import { dismissToast, useToasts } from '../composables/useToast'
import type { BotRunView, BotView } from '../wire/events'

// 自动页（从页面入口驱动，接口替身返回线上同形的视图）：
//   · 行内暂停：提示走浮层，表格里的行数与内容位置不变；
//   · 运行记录滚到底，只请求下一页一次，到底后不再请求；
//   · 删除先取预览（弹框写出运行条数与待决件数），确认时带确认票。
const h = vi.hoisted(() => ({ query: {} as Record<string, string> }))
vi.mock('vue-router', async (orig) => ({
  ...(await orig<typeof import('vue-router')>()),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  useRoute: () => ({ path: '/automations', get query() { return h.query } }),
}))
vi.mock('../api/bots', async (orig) => {
  const real = await orig<typeof import('../api/bots')>()
  return {
    ...real,
    botsApi: {
      list: vi.fn(), get: vi.fn(), pause: vi.fn(), resume: vi.fn(), tryRun: vi.fn(), runs: vi.fn(), run: vi.fn(),
      previewDelete: vi.fn(), confirmDelete: vi.fn(), options: vi.fn(), setTimezone: vi.fn(async () => undefined),
    },
  }
})
import { botsApi } from '../api/bots'
import BotsView from './BotsView.vue'
import { useBotsStore } from '../stores/bots'

const api = vi.mocked(botsApi)
const bot: BotView = {
  botId: 'bot_a', name: '每日汇总', brief: '每天早上写一份五行汇总。', triggers: [{ kind: 'daily', time: '08:30' }], machineId: 'm1', agent: 'claude-code', model: 'Sonnet', workdir: '~/work',
  offline: 'catch_up', services: [], deliver: { decide: false, notify: true }, limits: { runUsdMicros: 1_000_000, monthUsdMicros: 20_000_000, runMinutes: 30, monthRuns: 0 },
  state: 'enabled', running: false, nextAt: '2026-12-20T00:30:00Z', monthUsdMicros: 0, monthRuns: 0, costReported: true, waitingConfirms: 0, machineOnline: true, rev: 1,
  createdAt: '2026-12-01T00:00:00Z', updatedAt: '2026-12-01T00:00:00Z',
}
const run = (i: number): BotRunView => ({
  runId: `r${String(100 - i).padStart(3, '0')}`, botId: 'bot_a', source: 'schedule', state: 'done', attempt: 1, maxAttempts: 3, carrier: 'oneshot', createdAt: new Date(Date.UTC(2026, 11, 11) - i * 86400_000).toISOString(),
  durationMs: 61_000, costUsdMicros: 120_000, summary: '昨晚全绿。',
})
const page1 = Array.from({ length: 12 }, (_, i): BotRunView => ({ ...run(i), ...(i === 0 ? { files: 'write' } : i === 1 ? { files: 'readOnly' } : {}) }))
const page2 = Array.from({ length: 5 }, (_, i) => run(12 + i))

function mountView() {
  return mount(BotsView, { attachTo: document.body, global: { directives: { rail: {} } } })
}
beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  h.query = {}
  vi.clearAllMocks()
  api.list.mockResolvedValue([bot])
  api.options.mockResolvedValue({ machines: [{ machineId: 'm1', name: 'PC-A', online: true, agents: [] }], groups: [], services: [], events: [], timezone: 'Asia/Shanghai' })
  api.runs.mockImplementation(async (_id, q) => (q?.before ? { runs: page2 } : { runs: page1, next: 'c2' }))
})
afterEach(() => {
  for (const it of [...useToasts().items.value]) dismissToast(it.id)
  document.body.innerHTML = ''
})

describe('自动页', () => {
  it('行内暂停后行数与表格内容不变，提示走浮层', async () => {
    api.pause.mockResolvedValue({ ...bot, state: 'paused', rev: 2 })
    api.list.mockResolvedValue([bot, { ...bot, botId: 'bot_w', name: '清理临时文件', files: 'write' }])
    const w = mountView()
    await flushPromises()
    const table = () => w.find('[data-testid="bots-table"]')
    const rows = table().findAll('[role="row"]').length
    // 能改文件的在副行写明，只看的不写。
    expect(['bot_a', 'bot_w'].map((id) => w.find(`[data-testid="bots-row-${id}"] .bt-sub`).text().startsWith('能改文件 · 每天 08:30'))).toEqual([false, true])
    await w.find('[data-testid="bots-pause-bot_a"]').trigger('click')
    await flushPromises()
    expect(api.pause).toHaveBeenCalledTimes(1)
    expect(table().findAll('[role="row"]').length).toBe(rows)
    expect(table().text()).toContain('已暂停')
    expect(table().text()).not.toContain('到点不会再跑')
    expect(useToasts().items.value.map((x) => x.message).join()).toContain('到点不会再跑')
    // 暂停只停触发：列表与详情里都还能试跑；到上限停下的两处都不能。
    api.tryRun.mockResolvedValue(run(0))
    api.get.mockResolvedValue({ ...bot, state: 'paused', rev: 2 })
    await w.find('[data-testid="bots-try-bot_a"]').trigger('click')
    await flushPromises()
    await w.find('[data-testid="bots-row-bot_a"]').trigger('click')
    await w.find('[data-testid="bot-try"]').trigger('click')
    await flushPromises()
    expect(api.tryRun.mock.calls).toEqual([['bot_a'], ['bot_a']])
    useBotsStore().applyEvent({ kind: 'bot.changed', botId: 'bot_a', bot: { ...bot, state: 'paused_limit', rev: 3 } })
    await flushPromises()
    expect(w.find('[data-testid="bot-try"]').attributes('disabled')).toBeDefined()
    // 推送里没带内容：重新读一次，不停在旧状态。
    api.get.mockResolvedValue({ ...bot, rev: 4 })
    useBotsStore().applyEvent({ kind: 'bot.changed', botId: 'bot_a' })
    await flushPromises()
    expect(w.find('[data-testid="bot-try"]').attributes('disabled')).toBeUndefined()
  })

  it('运行记录滚到底只请求下一页一次，到底后不再请求', async () => {
    h.query = { automation: 'bot_a' }
    const w = mountView()
    await flushPromises()
    expect(api.runs).toHaveBeenCalledTimes(1)
    const body = w.find('[data-testid="bot-runs-body"]')
    expect(body.findAll('[role="row"]')).toHaveLength(12)
    for (const [k, v] of [['scrollTop', 600], ['clientHeight', 300], ['scrollHeight', 900]] as const) Object.defineProperty(body.element, k, { value: v, configurable: true })
    await body.trigger('scroll')
    await body.trigger('scroll')
    await flushPromises()
    expect(api.runs).toHaveBeenCalledTimes(2)
    expect(api.runs).toHaveBeenLastCalledWith('bot_a', { before: 'c2', limit: 12 })
    expect(body.findAll('[role="row"]')).toHaveLength(17)
    await body.trigger('scroll')
    expect(api.runs).toHaveBeenCalledTimes(2)
    // 打开一次运行：写明这次能不能改文件；旧记录没记就不写。
    useBotsStore().applyEvent({ kind: 'run.changed', botId: 'bot_a', run: { ...page1[0]!, summary: '## 摘要\n\n**全绿**', summaryText: '摘要\n\n全绿', delivered: [{ target: 'group' }] } })
    await flushPromises()
    expect(body.findAll('[data-testid="bot-run-r100"] .bt-ell').at(-1)!.text()).toBe('摘要\n\n全绿')
    const said: (string | undefined)[] = []
    for (const id of ['r100', 'r099', 'r098']) {
      await body.find(`[data-testid="bot-run-${id}"]`).trigger('click')
      await flushPromises()
      if (id === 'r100') for (const at of ['[data-testid="bot-run-summary"]', '.rd-text']) expect(document.body.querySelector(at)!.innerHTML).toMatch(/<h2>摘要<\/h2>\s*<p><strong>全绿<\/strong><\/p>/)
      said.push(document.body.querySelector('[data-testid="bot-run-dialog"]')!.querySelector('[data-testid="bot-run-files"]')?.textContent ?? undefined)
    }
    expect(said).toEqual(['这次能改文件', '这次只看', undefined])
  })

  it('删除先取预览并写出条数与待决件数，确认时带确认票', async () => {
    h.query = { automation: 'bot_a' }
    api.previewDelete.mockResolvedValue({ name: '每日汇总', runs: 17, pendingConfirms: 1, confirmationToken: 'tok_1' })
    api.confirmDelete.mockResolvedValue(undefined)
    const w = mountView()
    await flushPromises()
    await w.find('[data-testid="bot-more"]').trigger('click')
    ;(document.body.querySelector('[data-testid="bot-delete"]') as HTMLElement).click()
    await flushPromises()
    expect(api.confirmDelete).not.toHaveBeenCalled()
    expect(document.body.textContent).toContain('17 条运行记录一并清除')
    expect(document.body.textContent).toContain('还有 1 件事在「等你决定」里')
    ;(document.body.querySelector('.cd-confirm') as HTMLElement).click()
    await flushPromises()
    expect(api.confirmDelete).toHaveBeenCalledExactlyOnceWith('bot_a', 'tok_1')
  })

  it('读不到可选项：列表照常，提示走浮层且不露接口细节', async () => {
    api.options.mockRejectedValueOnce(new Error('HTTP 404'))
    const w = mountView()
    await flushPromises()
    expect(w.find('[data-testid="bots-table"]').text()).toContain('每日汇总')
    const said = useToasts().items.value.map((x) => x.message).join()
    expect(said).toContain('自动的部分选项没读到')
    expect(said).not.toMatch(/404|HTTP|\/api/)
    // 机群也列不出电脑时，弹框里换成说明与「重试」，重试读到后恢复下拉。
    await w.find('[data-testid="bots-new"]').trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[data-testid="bot-form-options-error"]')!.textContent).toContain('读不到可选的电脑和智能体')
    expect(document.body.querySelector('button[aria-label^="电脑"]')).toBeNull()
    ;(document.body.querySelector('[data-testid="bot-form-options-retry"]') as HTMLElement).click()
    await flushPromises()
    expect(api.options).toHaveBeenCalledTimes(2)
    expect(document.body.querySelector('[data-testid="bot-form-options-error"]')).toBeNull()
    expect(document.body.querySelector('button[aria-label^="电脑"]')).not.toBeNull()
  })

  it('账号没设过时区：没有已开启的定时自动才记下这台设备的时区，有就不动', async () => {
    vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockReturnValue({ timeZone: 'America/Los_Angeles' } as Intl.ResolvedDateTimeFormatOptions)
    const options = { machines: [], groups: [], services: [], events: [], timezone: 'UTC', timezoneSet: false }
    api.setTimezone.mockResolvedValue({ tz: 'America/Los_Angeles' })
    api.options.mockImplementation(async () => ({ ...options }))
    mountView().unmount()
    await flushPromises()
    // 服务端说不出正在用哪个时区（给空）时也一样不动。
    api.options.mockImplementationOnce(async () => ({ ...options, timezone: '' }))
    setActivePinia(createPinia())
    mountView().unmount()
    await flushPromises()
    expect(api.setTimezone).not.toHaveBeenCalled()

    api.list.mockResolvedValue([{ ...bot, state: 'paused' }, { ...bot, botId: 'bot_e', triggers: [{ kind: 'event', event: 'session_ended' }] }])
    // 时区这一项没读到：不上报这台设备的时区。
    api.options.mockImplementationOnce(async () => ({ ...options, timezone: 'UTC', unavailable: ['timezone' as const] }))
    setActivePinia(createPinia())
    mountView().unmount()
    await flushPromises()
    expect(api.setTimezone).not.toHaveBeenCalled()
    const recorded = useBotsStore(createPinia())
    mountView().unmount()
    await flushPromises()
    expect(api.setTimezone.mock.calls.map((c) => c[0])).toEqual(['America/Los_Angeles'])
    expect(recorded.options).toMatchObject({ timezone: 'America/Los_Angeles', timezoneSet: true })

    // 服务端没写入（会挪动已开启的自动）：仍算没设过、不再重报，弹框照常提示并让用户自己改。
    api.setTimezone.mockClear().mockResolvedValue({ tz: '', rescheduled: 0, expired: 0 })
    const declined = useBotsStore(createPinia())
    const w = mountView()
    await flushPromises()
    await declined.loadOptions()
    expect(api.setTimezone).toHaveBeenCalledTimes(1)
    expect(declined.options).toMatchObject({ timezone: 'UTC', timezoneSet: false })
    await w.find('[data-testid="bots-new"]').trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[data-testid="timezone-mismatch"]')!.textContent).toContain('洛杉矶')
    w.unmount()
    vi.restoreAllMocks()
  })
})

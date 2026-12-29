// @vitest-environment jsdom
import { afterEach, expect, it } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, KiteAppError, type HostLink } from '../../../packages/kite-app-ui/src'
import App from './App.vue'
import { setLocale } from './i18n'
import type { ActionListPage, ActionSummary, RetroFacts, UsageReport } from './types'

type Call = { name: string; args: Record<string, unknown> }
const h = {
  calls: [] as Call[],
  opens: [] as { target: string; [key: string]: unknown }[],
  replies: {} as Record<string, (args: Record<string, unknown>) => unknown>,
  errors: {} as Record<string, KiteAppError>,
}
let page: VueWrapper | undefined
const ok = (value: unknown) => ({ content: [{ type: 'text', text: JSON.stringify(value) }] })
const action = (id: string, title: string, over: Partial<ActionSummary> = {}): ActionSummary => ({
  actionId: id, codename: title, title, state: 'ended', kind: 'codename', createdAt: '2026-12-20T08:00:00Z',
  endedAt: '2026-12-29T08:00:00Z', hasRetroDoc: true, memberCount: 6, reworkCount: 1, ...over,
})

function fakeHost(): HostLink {
  return {
    async request(method, params) {
      const body = (params ?? {}) as Record<string, unknown>
      if (method === 'ui/initialize') return { hostContext: { theme: 'light', locale: 'zh-CN' } }
      if (method === 'kite/host.open') {
        h.opens.push(body as { target: string })
        return { changed: false }
      }
      if (method !== 'tools/call') return {}
      const name = body.name as string
      const args = (body.arguments ?? {}) as Record<string, unknown>
      h.calls.push({ name, args })
      if (h.errors[name]) throw h.errors[name]
      const reply = h.replies[name]
      if (reply) return ok(await reply(args))
      if (name === 'kite_list_action_insights') {
        return ok({ actions: [action('tk_a1', '拆分一批')], nextAfter: 'next-page' } satisfies ActionListPage)
      }
      if (name === 'kite_get_action_retro_facts') return ok(retroFacts())
      if (name === 'kite_read_action_doc') return ok({ path: '报告/复盘.md', version: 1, text: '# 复盘\n完成 **交付**', offset: 0, returned: 12, totalRunes: 12, truncated: false })
      if (name === 'kite_list_action_files') return ok({ folders: [{ name: '报告', path: '报告', count: 1, bytes: 32 }], files: [{ name: 'a.md', path: 'a.md', bytes: 12, version: 2, updatedAt: '2026-12-29T08:00:00Z' }], truncated: false })
      if (name === 'kite_list_action_log') return ok({ items: [{ id: 1, kind: 'note', body: '记下进展', at: '2026-12-29T08:00:00Z' }] })
      if (name === 'kite_get_usage_report') return ok(usage(args))
      return ok({})
    },
    notify() {},
    onNotification() {},
    close() {},
  }
}

function retroFacts(over: Partial<RetroFacts> = {}): RetroFacts {
  return {
    actionId: 'tk_a1', codename: '拆分一批', memberCount: 6, laneCount: 7, sessionCount: 8,
    lanes: [{ laneKey: 'L6', reworkRounds: 1, deliverables: [{}, {}], reviews: [{}] }],
    ci: [{ repo: 'acme/kite', status: 'ok', runs: 9, failures: 1 }],
    toolFailures: [{}, {}], files: [], decisions: [], ...over,
  }
}

function usage(args: Record<string, unknown>): UsageReport {
  const dim = Array.isArray(args.groupBy) ? String(args.groupBy[0] ?? 'model') : 'model'
  const rows = dim === 'action'
    ? [{ group: { action: '拆分一批 tk_action_1' }, reportedCostUsd: 1, estimatedCostUsd: 0.2, estimateUsd: 1.4, tokens: { input: 10 }, calls: 2 }]
    : dim === 'role'
      ? [{ group: { role: 'host' }, reportedCostUsd: 1, estimatedCostUsd: 0.2, estimateUsd: 1.4, tokens: { input: 10 }, calls: 2 }]
      : [
          { group: { model: 'claude-sonnet' }, modelLabel: 'Claude Sonnet', reportedCostUsd: 1.2, estimatedCostUsd: 0.4, estimateUsd: 1.8, tokens: { input: 100, output: 20 }, calls: 3 },
          { group: { model: 'raw-model-key' }, reportedCostUsd: 0.03, estimatedCostUsd: 0.05, estimateUsd: 0.1, tokens: { input: 10 }, calls: 1 },
        ]
  return {
    from: String(args.from), to: String(args.to), groupBy: [dim], priceVersion: '2026.12', actions: 2,
    total: { reportedCostUsd: 1.23, estimatedCostUsd: 0.45, estimateUsd: 1.9, unpricedModels: [{ model: 'raw-unpriced-key' }], tokens: { input: 110, output: 20 }, calls: 4, turns: 2 },
    rows, prices: [], notes: [],
  }
}

async function openApp() {
  page = mount(App, { props: { app: createKiteApp(fakeHost()) }, attachTo: document.body })
  await flushPromises()
  await flushPromises()
  return page
}
const callsOf = (name: string) => h.calls.filter((c) => c.name === name)
afterEach(() => { page?.unmount(); page = undefined; h.calls = []; h.opens = []; h.replies = {}; h.errors = {}; setLocale('zh') })

it('首屏只发一次已结束列表，零预取；切进行中只发对应 state', async () => {
  await openApp()
  expect(h.calls).toEqual([{ name: 'kite_list_action_insights', args: { state: 'ended', limit: 20 } }])
  expect(page!.find('[data-testid="ai-action"]').text()).toContain('拆分一批')
  await page!.get('[data-testid="ai-state-open"]').trigger('click')
  await flushPromises()
  expect(h.calls.slice(1)).toEqual([{ name: 'kite_list_action_insights', args: { state: 'open', limit: 20 } }])
})

it('左侧列表按 nextAfter 翻页追加去重，且只有列表容器滚动', async () => {
  h.replies.kite_list_action_insights = (args) => args.after
    ? { actions: [action('tk_a2', '第二批')], nextAfter: '' }
    : { actions: [action('tk_a1', '拆分一批')], nextAfter: 'cur1' }
  await openApp()
  expect(h.calls).toHaveLength(1)
  await page!.get('[data-testid="ai-load-more"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_insights')[1].args).toEqual({ state: 'ended', limit: 20, after: 'cur1' })
  expect(page!.findAll('[data-testid="ai-action"]').map((x) => x.text())).toEqual([expect.stringContaining('拆分一批'), expect.stringContaining('第二批')])
  expect(page!.get('[data-testid="ai-action-list"]').classes()).toContain('ai-list-scroll')
})

it('点选行动才拉复盘事实与原文；缺复盘原文显示友好空态仍展结构化事实', async () => {
  h.errors.kite_read_action_doc = new KiteAppError('missing', 'tool_failed', -32008, { toolCode: 'doc_not_found' })
  await openApp()
  expect(h.calls.map((c) => c.name)).toEqual(['kite_list_action_insights'])
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  expect(h.calls.map((c) => c.name).slice(1).sort()).toEqual(['kite_get_action_retro_facts', 'kite_read_action_doc'])
  expect(callsOf('kite_read_action_doc')[0].args).toEqual({ actionId: 'tk_a1', path: '报告/复盘.md' })
  const text = page!.get('[data-testid="ai-retro"]').text()
  expect(text).toContain('6 成员')
  expect(text).toContain('CI 9 次（失败 1）')
  expect(text).not.toContain('全部通过')
  expect(page!.get('[data-testid="ai-doc-missing"]').text()).toContain('没有留下复盘原文')
})

it('复盘 Markdown 阻断原始 HTML、外链图片与媒体资源', async () => {
  h.replies.kite_read_action_doc = () => ({
    path: '报告/复盘.md', version: 1, offset: 0, totalRunes: 100, truncated: false,
    text: '# 结论\n<img src="https://evil.test/a.png">\n![图](https://evil.test/b.png)\n<script>alert(1)</script>\n**通过**\n[链接](https://evil.test/c)',
  })
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  const md = page!.get('[data-testid="ai-markdown"]')
  expect(md.find('img').exists()).toBe(false)
  expect(md.find('script').exists()).toBe(false)
  expect(md.html()).not.toContain('<img')
  expect(md.html()).not.toContain('<script')
  expect(md.html()).not.toContain('evil.test')
  expect(md.html()).toContain('<strong>通过</strong>')
})

it('档案文件与行动动态切到页签才懒加载，点文件走 host.open action.file', async () => {
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_files')).toEqual([])
  expect(callsOf('kite_list_action_log')).toEqual([])
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="files"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_files')).toEqual([{ name: 'kite_list_action_files', args: { actionId: 'tk_a1', dir: '', limit: 50 } }])
  const rows = page!.findAll('[data-testid="ai-files-table"] [data-testid="k-table-row"]')
  expect(rows.map((r) => r.text())).toEqual([expect.stringContaining('报告'), expect.stringContaining('a.md')])
  await rows[1].trigger('click')
  await flushPromises()
  expect(h.opens).toContainEqual({ target: 'action.file', actionId: 'tk_a1', path: 'a.md', version: 2 })
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="log"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_log')).toEqual([{ name: 'kite_list_action_log', args: { actionId: 'tk_a1', limit: 30 } }])
  expect(page!.get('[data-testid="ai-log"]').text()).toContain('记下进展')
})

it('费用统计首次切入只发一次标准 from/to 请求且没有 days 字段', async () => {
  await openApp()
  await page!.findAll('.k-tab').find((x) => x.text().includes('费用统计'))!.trigger('click')
  await flushPromises()
  await flushPromises()
  const calls = callsOf('kite_get_usage_report')
  expect(calls).toHaveLength(1)
  const args = calls[0].args
  expect(Object.keys(args).sort()).toEqual(['from', 'groupBy', 'limit', 'to'])
  expect(args.groupBy).toEqual(['model'])
  expect(args.limit).toBe(50)
  expect('days' in args).toBe(false)
  const span = Date.parse(String(args.to)) - Date.parse(String(args.from))
  expect(Math.round(span / 86400000)).toBe(30)
  const usageText = page!.get('[data-testid="ai-usage"]').text()
  expect(usageText).toContain('上报费用')
  expect(usageText).toContain('$1.23')
  expect(usageText).toContain('补算估算')
  expect(usageText).toContain('$0.45')
  expect(usageText).toContain('全量价目重估')
  expect(usageText).toContain('$1.90')
  expect(usageText).toContain('2026.12')
  expect(usageText).toContain('未知模型')
  expect(usageText).not.toContain('raw-unpriced-key')
  expect(usageText).not.toContain('raw-model-key')
})

it('费用单维切换按行动/角色再请求，全页不出现 tk_ 原始 ID', async () => {
  await openApp()
  await page!.findAll('.k-tab').find((x) => x.text().includes('费用统计'))!.trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-dim-action"]').trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-dim-role"]').trigger('click')
  await flushPromises()
  const calls = callsOf('kite_get_usage_report')
  expect(calls.map((c) => c.args.groupBy)).toEqual([['model'], ['action'], ['role']])
  const text = page!.get('[data-testid="ai-usage"]').text()
  expect(text).toContain('主持')
  expect(page!.text()).not.toContain('tk_')
})

it('费用 7/30/90 天换算成 from/to，失败可重试', async () => {
  await openApp()
  await page!.findAll('.k-tab').find((x) => x.text().includes('费用统计'))!.trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-range-7"]').trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-range-90"]').trigger('click')
  await flushPromises()
  const days = callsOf('kite_get_usage_report').map((c) => Math.round((Date.parse(String(c.args.to)) - Date.parse(String(c.args.from))) / 86400000))
  expect(days).toEqual([30, 7, 90])
  expect(callsOf('kite_get_usage_report').every((c) => !('days' in c.args))).toBe(true)
  h.errors.kite_get_usage_report = new KiteAppError('failed', 'mcp_tool_failed', -32008)
  await page!.get('[data-testid="ai-range-7"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-usage"]').text()).toContain('重试')
})

it('没有权限时给出 err.permission 与前往设置入口；setup 只调一次', async () => {
  h.errors.kite_list_action_insights = new KiteAppError('denied', 'app_permission_required', -32010)
  await openApp()
  expect(h.calls).toEqual([{ name: 'kite_list_action_insights', args: { state: 'ended', limit: 20 } }])
  expect(page!.get('[data-testid="ai-permission"]').text()).toContain('没有允许查看行动复盘与用量')
  await page!.get('[data-testid="ai-open-settings"]').trigger('click')
  await flushPromises()
  expect(h.opens).toEqual([{ target: 'app.permissions' }])
})

it('复盘原文按固定版本续页；行动不可用时提示重新选择', async () => {
  h.replies.kite_read_action_doc = (args) => args.offset
    ? { path: '报告/复盘.md', version: 3, text: '后半段', offset: args.offset, returned: 3, totalRunes: 8, truncated: false }
    : { path: '报告/复盘.md', version: 3, text: '前半段', offset: 0, returned: 3, totalRunes: 8, truncated: true, nextOffset: 3 }
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-doc-more"]').trigger('click')
  await flushPromises()
  const docs = callsOf('kite_read_action_doc')
  expect(docs[1].args).toEqual({ actionId: 'tk_a1', path: '报告/复盘.md', version: 3, offset: 3 })
  expect(page!.get('[data-testid="ai-markdown"]').text()).toBe('前半段后半段')
  page!.unmount()
  page = undefined
  h.calls = []
  h.errors.kite_get_action_retro_facts = new KiteAppError('gone', 'action_not_found', -32008)
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-retro"]').text()).toContain('这条行动已不可用')
})

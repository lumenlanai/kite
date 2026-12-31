// @vitest-environment jsdom
import { afterEach, expect, it } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, KiteAppError, type HostLink } from '../../../packages/kite-app-ui/src'
import { dismissToast, toastItems } from '../../../packages/kite-app-ui/src/toast'
import App from './App.vue'
import { formatUsd } from './format'
import { setLocale } from './i18n'
import { renderMarkdown } from './markdown'
import type { Policy, Tier } from './dispatch'
import type { Rule } from './rules'
import type { ActionListPage, ActionSummary, RetroFacts, UsageReport } from './types'

type Call = { name: string; args: Record<string, unknown> }
const h = {
  calls: [] as Call[],
  opens: [] as { target: string; [key: string]: unknown }[],
  replies: {} as Record<string, (args: Record<string, unknown>) => unknown>,
  errors: {} as Record<string, KiteAppError>,
  openChanged: false,
  context: {} as Record<string, unknown>,
  notify: (() => {}) as (method: string, params: unknown) => void,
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
      if (method === 'ui/initialize') return { hostContext: { theme: 'light', locale: 'zh-CN', ...h.context } }
      if (method === 'kite/host.open') {
        h.opens.push(body as { target: string })
        return { changed: h.openChanged }
      }
      if (method !== 'tools/call') return {}
      const name = body.name as string
      const args = (body.arguments ?? {}) as Record<string, unknown>
      structuredClone(args) // 真实宿主跨窗口传参，传不过去的在这里就报错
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
    onNotification(handler) { h.notify = handler },
    close() {},
  }
}

function retroFacts(over: Partial<RetroFacts> = {}): RetroFacts {
  return {
    actionId: 'tk_a1', codename: '拆分一批', memberCount: 6, laneCount: 7, sessionCount: 7,
    lanes: Array.from({ length: 7 }, (_, i) => ({ laneKey: `L${i + 1}`, reworkRounds: i ? 0 : 1, deliverables: i ? [] : [{}, {}], reviews: i ? [] : [{}] })),
    ci: [{ repo: 'acme/kite', status: 'ok', runs: 9, failures: 1 }],
    toolFailures: [{ count: 50 }], files: [], decisions: [], ...over,
  }
}

function usage(args: Record<string, unknown>): UsageReport {
  const dim = Array.isArray(args.groupBy) ? String(args.groupBy[0] ?? 'model') : 'model'
  const rows = dim === 'action'
    ? [{ group: { action: '拆分一批 tk_action_1' }, costUsd: 1.2, reportedCostUsd: 1, estimatedCostUsd: 0.2, estimateUsd: 1.4, tokens: { input: 10 }, calls: 2 }]
    : dim === 'role'
      ? [{ group: { role: 'host' }, costUsd: 1.2, reportedCostUsd: 1, estimatedCostUsd: 0.2, estimateUsd: 1.4, tokens: { input: 10 }, calls: 2 }]
      : [
          { group: { model: 'claude-sonnet' }, modelLabel: 'Claude Sonnet', costUsd: 1.6, reportedCostUsd: 1.2, estimatedCostUsd: 0.4, estimateUsd: 1.8, tokens: { input: 100, output: 20 }, calls: 3 },
          { group: { model: 'raw-model-key' }, costUsd: 0.08, reportedCostUsd: 0.03, estimatedCostUsd: 0.5, estimateUsd: 0.1, tokens: { input: 10 }, calls: 1 },
        ]
  return {
    from: String(args.from), to: String(args.to), groupBy: [dim], priceVersion: '2026.12', actions: 2,
    total: { costUsd: 1.68, reportedCostUsd: 1.23, estimatedCostUsd: 0.45, estimateUsd: 1.9, unpricedModels: [{ model: 'raw-unpriced-key' }], tokens: { input: 110, output: 20 }, calls: 4, turns: 2 },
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
afterEach(() => { toastItems.value.forEach((item) => dismissToast(item.id)); page?.unmount(); page = undefined; h.calls = []; h.opens = []; h.replies = {}; h.errors = {}; h.openChanged = false; h.context = {}; setLocale('zh') })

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
  expect(page!.get('[data-testid="ai-action"]').text()).toContain('6 成员')
  expect(text).toContain('6 成员')
  expect(text).toContain('7 分路')
  expect(text).toContain('工具失败 50')
  expect(text).toContain('2 交付')
  expect(text).toContain('CI 9 次（失败 1）')
  expect(text).not.toContain('全部通过')
  expect(page!.get('[data-testid="ai-doc-missing"]').text()).toContain('没有留下复盘原文')
})

it('复盘 Markdown 阻断原始 HTML、外链图片与媒体资源', async () => {
  h.replies.kite_read_action_doc = () => ({
    path: '报告/复盘.md', version: 1, offset: 0, totalRunes: 100, truncated: false,
    text: '# 结论\n<img src="https://evil.test/a.png">\n![图](https://evil.test/b.png)\n<script>alert(1)</script>\n**通过**\n[链接](https://evil.test/c)\n泛型 Array<string, number> 与 1 < 2 及 Array<a, b> 保留\n`a < b && **not bold**`',
  })
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  const md = page!.get('[data-testid="ai-markdown"]')
  expect(md.find('img').exists()).toBe(false)
  expect(md.find('script').exists()).toBe(false)
  expect(md.html()).not.toContain('<img')
  expect(md.html()).not.toContain('<script')
  expect(md.find('[src], [href]').exists()).toBe(false)
  expect(md.html()).toContain('<strong>通过</strong>')
  expect(md.text()).toContain('Array<string, number>')
  expect(md.text()).toContain('1 < 2')
  expect(md.text()).toContain('Array<a, b>')
  expect(md.get('code').text()).toBe('a < b && **not bold**')
  expect(md.find('code em').exists()).toBe(false)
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
  await page!.findAll('.k-tab').find((x) => x.text().includes('用量'))!.trigger('click')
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
  await page!.findAll('.k-tab').find((x) => x.text().includes('用量'))!.trigger('click')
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
  await page!.findAll('.k-tab').find((x) => x.text().includes('用量'))!.trigger('click')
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
  const more = page!.get('[data-testid="ai-doc-more"]')
  expect(more.text()).toBe('继续读取')
  await Promise.all([more.trigger('click'), more.trigger('click')])
  await flushPromises()
  const docs = callsOf('kite_read_action_doc')
  expect(docs).toHaveLength(2)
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

it('费用页缺省/空值成本显 —，绝不伪造 $0.00，且区分实付/估算/不可用', async () => {
  let release!: (value: UsageReport) => void
  h.replies.kite_get_usage_report = () => new Promise<UsageReport>((resolve) => { release = resolve })
  await openApp()
  await page!.findAll('.k-tab').find((x) => x.text().includes('用量'))!.trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-usage"]').text()).not.toContain('$0.00')
  expect(page!.get('[data-testid="usage-reported"]').text()).toContain('—')
  expect(page!.get('[data-testid="usage-estimated"]').text()).toContain('—')
  expect(page!.get('[data-testid="usage-full"]').text()).toContain('—')
  release({
    from: '2026-11-29T00:00:00.000Z', to: '2026-12-29T00:00:00.000Z', groupBy: ['model'], priceVersion: '2026.12', actions: 3,
    total: { costUsd: null, reportedCostUsd: 0, estimatedCostUsd: 0, estimateUsd: null, tokens: {}, calls: 1, unpricedModels: [{ model: 'raw-unpriced', modelLabel: '未定价模型甲' }] },
    rows: [
      { group: { model: 'raw-unpriced' }, modelLabel: '未定价模型甲', costUsd: null, reportedCostUsd: 0, estimatedCostUsd: 0, tokens: { input: 10 }, calls: 1 },
      { group: { model: 'reported-model' }, modelLabel: '实付模型', costUsd: 1.2, reportedCostUsd: 1.2, estimatedCostUsd: 0, tokens: { input: 1 }, calls: 1 },
      { group: { model: 'estimated-model' }, modelLabel: '估算模型', costUsd: 0.4, reportedCostUsd: 0, estimatedCostUsd: 0.4, tokens: { input: 1 }, calls: 1 },
    ],
    prices: [], notes: [],
  })
  await flushPromises()
  expect(page!.get('[data-testid="ai-usage"]').text()).not.toContain('$0.00')
  expect(page!.get('[data-testid="usage-reported"]').text()).toContain('—')
  expect(page!.get('[data-testid="usage-estimated"]').text()).toContain('—')
  expect(page!.get('[data-testid="usage-full"]').text()).toContain('—')
  const rows = page!.findAll('[data-testid="ai-usage-table"] [data-testid="k-table-row"]')
  expect(rows[0].text()).toContain('未定价模型甲')
  expect(rows[0].text()).toContain('—')
  expect(rows[0].text()).toContain('不可用')
  expect(rows[1].text()).toContain('$1.20')
  expect(rows[1].text()).toContain('实付')
  expect(rows[2].text()).toContain('$0.40')
  expect(rows[2].text()).toContain('估算')
})

it('费用按行动分组无代号时不回落成未知模型', async () => {
  h.replies.kite_get_usage_report = (args) => {
    const groupBy = Array.isArray(args.groupBy) ? args.groupBy : []
    return groupBy[0] === 'action'
      ? { from: '2026-11-29T00:00:00.000Z', to: '2026-12-29T00:00:00.000Z', groupBy: ['action'], priceVersion: '2026.12', total: { costUsd: null }, rows: [{ group: { action: ' tk_deadbeef' }, costUsd: null, tokens: {}, calls: 1 }], prices: [], notes: [] }
      : usage(args)
  }
  await openApp()
  await page!.findAll('.k-tab').find((x) => x.text().includes('用量'))!.trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-dim-action"]').trigger('click')
  await flushPromises()
  const usageText = page!.get('[data-testid="ai-usage"]').text()
  expect(usageText).toContain('未命名行动')
  expect(usageText).not.toContain('未知模型')
})

it('行动动态 100 条按游标补齐 31..70，不丢中间记录且防重入', async () => {
  const logs = Array.from({ length: 100 }, (_, i) => ({ id: i + 1, kind: 'note', body: `第${i + 1}条`, at: '2026-12-29T08:00:00Z' }))
  h.replies.kite_list_action_log = (args) => {
    if (args.after === undefined) return { items: logs.slice(-30), earlier: true }
    const after = Number(args.after)
    const rest = logs.filter((item) => item.id > after)
    const items = rest.slice(0, 30)
    const nextAfter = rest.length > 30 ? items[items.length - 1].id : undefined
    return { items, ...(nextAfter ? { nextAfter } : {}) }
  }
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="log"]').trigger('click')
  await flushPromises()
  expect(page!.findAll('[data-testid="ai-log"] [data-testid="k-table-row"]')).toHaveLength(30)
  expect(page!.get('[data-testid="ai-log-earlier"]').text()).toBe('读更早的记录')
  const first = page!.get('[data-testid="ai-log-earlier"]')
  await Promise.all([first.trigger('click'), first.trigger('click')])
  await flushPromises()
  expect(callsOf('kite_list_action_log').map((c) => c.args.after)).toEqual([undefined, 0])
  expect(page!.findAll('[data-testid="ai-log"] [data-testid="k-table-row"]')).toHaveLength(60)
  await page!.get('[data-testid="ai-log-earlier"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_log').map((c) => c.args.after)).toEqual([undefined, 0, 30])
  expect(page!.findAll('[data-testid="ai-log"] [data-testid="k-table-row"]')).toHaveLength(90)
  await page!.get('[data-testid="ai-log-earlier"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_log').map((c) => c.args.after)).toEqual([undefined, 0, 30, 60])
  expect(page!.findAll('[data-testid="ai-log"] [data-testid="k-table-row"]')).toHaveLength(100)
  expect(page!.find('[data-testid="ai-log-earlier"]').exists()).toBe(false)
  const logText = page!.get('[data-testid="ai-log"]').text()
  expect(logText).toContain('第31条')
  expect(logText).toContain('第70条')
})

it('档案文件子目录翻页合并文件夹并去重，保留第一页子目录', async () => {
  h.replies.kite_list_action_files = (args) => {
    if (args.dir === 'docs' && args.after) {
      return {
        folders: [{ path: 'docs/b', name: 'b' }, { path: 'docs/a', name: 'a' }],
        files: [{ path: 'docs/a.md', name: 'a.md', bytes: 3, version: 1 }, { path: 'docs/b.md', name: 'b.md', bytes: 4, version: 1 }],
      }
    }
    if (args.dir === 'docs') {
      return {
        folders: [{ path: 'docs/a', name: 'a' }],
        files: [{ path: 'docs/a.md', name: 'a.md', bytes: 3, version: 1 }],
        nextAfter: 'c1',
      }
    }
    return { folders: [{ path: 'docs', name: 'docs' }], files: [{ path: 'root.md', name: 'root.md', bytes: 2, version: 1 }] }
  }
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="files"]').trigger('click')
  await flushPromises()
  await page!.findAll('[data-testid="ai-files-table"] [data-testid="k-table-row"]')[0].trigger('click')
  await flushPromises()
  expect(page!.findAll('[data-testid="ai-files-table"] [data-testid="k-table-row"]').map((r) => r.text())).toEqual([
    expect.stringContaining('a'), expect.stringContaining('a.md'),
  ])
  const scroller = page!.get('[data-testid="ai-files-table"] [data-testid="k-table-scroll"]').element as HTMLElement
  Object.defineProperty(scroller, 'clientHeight', { value: 100, configurable: true })
  Object.defineProperty(scroller, 'scrollHeight', { value: 300, configurable: true })
  Object.defineProperty(scroller, 'scrollTop', { value: 250, configurable: true })
  await page!.get('[data-testid="ai-files-table"] [data-testid="k-table-scroll"]').trigger('scroll')
  await flushPromises()
  expect(callsOf('kite_list_action_files').at(-1)!.args).toEqual({ actionId: 'tk_a1', dir: 'docs', limit: 50, after: 'c1' })
  const rows = page!.findAll('[data-testid="ai-files-table"] [data-testid="k-table-row"]').map((r) => r.text())
  expect(rows).toHaveLength(4)
  expect(rows.filter((r) => r.includes('a') || r.includes('a.md'))).toHaveLength(2)
  expect(rows.some((r) => r.includes('b') && !r.includes('b.md'))).toBe(true)
  expect(rows.some((r) => r.includes('b.md'))).toBe(true)
})

it('档案文件与行动动态页签遇到权限拒绝显示设置入口', async () => {
  h.errors.kite_list_action_files = new KiteAppError('denied', 'app_permission_required', -32010)
  h.errors.kite_list_action_log = new KiteAppError('denied', 'app_permission_required', -32010)
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="files"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-files-permission"]').text()).toContain('前往设置开启')
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="log"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-log-permission"]').text()).toContain('前往设置开启')
})

it('openSettings 收到 changed=true 后自动刷新列表并更新已挂载费用页', async () => {
  h.openChanged = true
  h.errors.kite_list_action_insights = new KiteAppError('denied', 'app_permission_required', -32010)
  await openApp()
  await page!.get('[data-testid="ai-open-settings"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_list_action_insights')).toHaveLength(2)
  expect(h.opens).toEqual([{ target: 'app.permissions' }])
})

const failure = () => new KiteAppError('failed', 'mcp_tool_failed', -32008)
const toasts = () => page!.findAll('[data-testid="k-toast"]').map((x) => x.text())
async function openUsage() {
  await openApp()
  await page!.findAll('.k-tab').find((x) => x.text().includes('用量'))!.trigger('click')
  await flushPromises()
}

it('费用按游标续页并复用首屏时间范围；失败保留已加载行；切范围清空游标', async () => {
  const row = (name: string) => ({ group: { action: name }, costUsd: 1, tokens: {}, calls: 1 })
  let broken = true
  h.replies.kite_get_usage_report = (args) => {
    if (args.cursor && broken) throw failure()
    const base = usage(args)
    if (args.cursor) return { ...base, rows: [row('甲'), row('乙')] }
    return { ...base, rows: [row('甲')], nextCursor: '50' }
  }
  await openUsage()
  const rows = () => page!.findAll('[data-testid="ai-usage-table"] [data-testid="k-table-row"]')
  const more = () => page!.find('[data-testid="ai-usage-more"]')
  await more().trigger('click')
  await flushPromises()
  expect(rows()).toHaveLength(1)
  expect(toasts()).toEqual(['没能加载更多，请重试'])
  broken = false
  await more().trigger('click')
  await flushPromises()
  expect(rows()).toHaveLength(2)
  expect(more().exists()).toBe(false)
  const calls = callsOf('kite_get_usage_report')
  expect(calls.at(-1)!.args).toEqual({ ...calls[0].args, cursor: '50' })
  await page!.get('[data-testid="ai-range-7"]').trigger('click')
  await flushPromises()
  expect(callsOf('kite_get_usage_report').at(-1)!.args).not.toHaveProperty('cursor')
  expect(rows()).toHaveLength(1)
})

it('行动动态显示类别名与运维结果，不露类别码和原始字段', async () => {
  const at = '2026-12-29T08:00:00Z'
  const ops = JSON.stringify({ callId: 'call_secret', member: 's_member', serviceId: 'svc_secret', tool: 'restart_server', risk: 'write', status: 'succeeded', code: '' })
  h.replies.kite_list_action_log = () => ({ items: [
    { id: 1, kind: 'ops_call', body: ops, at },
    { id: 2, kind: 'ops_call', body: '{broken callId', at },
    { id: 3, kind: 'dossier_revision', body: '更新档案', at },
    { id: 4, kind: 'dispatch', body: '派给成员', at },
  ] })
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="log"]').trigger('click')
  await flushPromises()
  const log = page!.get('[data-testid="ai-log"]')
  for (const want of ['运维操作已完成', '有一次运维操作', '记录', '派出']) expect(log.text()).toContain(want)
  for (const raw of ['callId', 'call_secret', 'svc_secret', 's_member', 'restart_server', 'ops_call', 'dossier_revision', 'dispatch']) {
    expect(log.html()).not.toContain(raw)
  }
})

it('列表续页失败保留已有行并轻提示；搜索无结果另有空态', async () => {
  h.replies.kite_list_action_insights = (args) => {
    if (args.after) throw failure()
    return { actions: [action('tk_a1', '拆分一批')], nextAfter: 'cur1' }
  }
  await openApp()
  await page!.get('[data-testid="ai-load-more"]').trigger('click')
  await flushPromises()
  expect(page!.findAll('[data-testid="ai-action"]')).toHaveLength(1)
  expect(page!.find('[data-testid="ai-list-retry"]').exists()).toBe(false)
  expect(toasts()).toEqual(['没能加载更多，请重试'])
  await page!.get('[data-testid="ai-search"]').setValue('不存在')
  expect(page!.get('[data-testid="ai-list-empty"]').text()).toBe('没有匹配的行动')
})

it('档案文件、复盘原文、更早动态续页失败都保留已有内容', async () => {
  h.replies.kite_list_action_files = (args) => {
    if (args.after) throw failure()
    return { files: [{ name: 'a.md', path: 'a.md', version: 1 }], nextAfter: 'c1' }
  }
  h.replies.kite_read_action_doc = (args) => {
    if (args.offset) throw failure()
    return { path: '报告/复盘.md', version: 1, text: '前半段', truncated: true, nextOffset: 3 }
  }
  h.replies.kite_list_action_log = (args) => {
    if (args.after !== undefined) throw failure()
    return { items: [{ id: 9, kind: 'note', body: '最新记录', at: '2026-12-29T08:00:00Z' }], earlier: true }
  }
  await openApp()
  await page!.get('[data-testid="ai-action"]').trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-doc-more"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-markdown"]').text()).toBe('前半段')
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="files"]').trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-files-more"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-files"]').text()).toContain('a.md')
  await page!.find('[data-testid="ai-detail"] .k-tab[data-key="log"]').trigger('click')
  await flushPromises()
  await page!.get('[data-testid="ai-log-earlier"]').trigger('click')
  await flushPromises()
  expect(page!.get('[data-testid="ai-log"]').text()).toContain('最新记录')
  expect(toasts()).toHaveLength(3)
})

it('没有权限时左栏不显示空态', async () => {
  h.errors.kite_list_action_insights = new KiteAppError('denied', 'app_permission_required', -32010)
  await openApp()
  expect(page!.find('[data-testid="ai-list-empty"]').exists()).toBe(false)
})

it('Markdown 保留泛型写法并渲染表格', () => {
  const html = renderMarkdown('返回 Promise<Object> 与 Array<Link>\n\n| 项 | 值 |\n|---|:-:|\n| `a|b` | <img src=x> |\n\n之后')
  expect(html).toContain('Promise&lt;Object&gt; 与 Array&lt;Link&gt;')
  expect(html).toContain('<table><thead><tr><th>项</th><th>值</th></tr></thead><tbody><tr><td><code>a|b</code></td><td>&lt;img src=x&gt;</td></tr></tbody></table><p>之后</p>')
})

it('极小金额显示 <$0.01，零与缺省仍如实', () => {
  expect([formatUsd(0.004), formatUsd(0), formatUsd(null)]).toEqual(['<$0.01', '$0.00', '—'])
})

// ── 派活分档 ──
const tier = (key: string, over: Partial<Tier> = {}): Tier => ({
  key, label: `档${key}`, description: `用途${key}`, agent: 'Claude', model: 'anthropic/raw-model', modelLabel: 'Opus 5.6', effort: 'high',
  machines: [{ machineId: 'm1', machineName: '台式机', available: true }], ...over,
})
const policy = (over: Partial<Policy> = {}): Policy => ({ revision: 3, defaultTier: 'a', maxTiers: 20, tiers: [tier('a'), tier('b')], recommendedTiers: [], ...over })
const options = [{ machineId: 'm1', agents: [{ agent: 'Claude', models: ['anthropic/raw-model', 'anthropic/other'], modelLabels: { 'anthropic/other': 'Sonnet 5.6' }, efforts: ['high'] }] }]
const get = 'kite_get_dispatch_policy', put = 'kite_update_dispatch_policy'
const refused = (code: string, data: Record<string, unknown> = {}) => new KiteAppError(code, 'tool_failed', -32008, { toolCode: code, ...data })
async function openDispatch(first = policy()) {
  h.context = { pages: ['dispatch', 'rules'], 'com.lumenlan.kite/route': { path: '/dispatch', query: {} } }
  h.replies[get] = (args) => (args.includeOptions ? { ...first, machines: options } : first)
  await openApp()
}
const click = async (selector: string) => { await page!.get(selector).trigger('click'); await flushPromises() }
const menu = async (key: string, item: string) => { await click(`[data-key="${key}"] [data-testid="dispatch-more"]`); await click(`[data-testid="dispatch-menu-${item}"]`) }
const rowKeys = () => page!.findAll('[data-testid="dispatch-row"]').map((x) => x.attributes('data-key'))
const shownToasts = () => toastItems.value.map((x) => x.message)
/** 除浮层外整页的结构：提示出现前后一字不差，就没有任何东西被插进来。 */
const layout = () => { const copy = page!.element.cloneNode(true) as HTMLElement; copy.querySelector('[data-testid="k-toasts"]')!.remove(); return copy.innerHTML }

it('分档页首屏只读一次且不带选项，打开编辑才读选项', async () => {
  await openDispatch()
  expect(h.calls).toEqual([{ name: get, args: { includeOptions: false } }])
  expect(page!.get('[data-key="a"]').text()).toMatch(/档a.*默认.*Claude.*Opus 5\.6.*高.*1 台都可用/s)
  expect(page!.text()).not.toContain('raw-model')
  await menu('a', 'edit')
  expect(h.calls.slice(1)).toEqual([{ name: get, args: { includeOptions: true } }])
  Element.prototype.scrollIntoView = () => {} // jsdom 没有
  await page!.get('[role="combobox"][aria-label^="模型"]').trigger('click')
  expect(page!.findAll('[role="option"]').map((x) => x.text())).toEqual(['沿用本机设置', 'Opus 5.6', 'Sonnet 5.6'])
})

it('不在可见名单里的页签不出现，直接打开那个地址也不读分档', async () => {
  await openDispatch()
  expect(page!.findAll('[data-testid="k-main-head"] .k-tab').map((x) => x.text())).toEqual(['复盘', '用量', '派活分档', '守则'])
  page!.unmount()
  h.calls = []
  h.context = { ...h.context, pages: [] }
  await openApp()
  expect(page!.findAll('[data-testid="k-main-head"] .k-tab').map((x) => x.text())).toEqual(['复盘', '用量'])
  expect(callsOf(get)).toEqual([])
})

it('保存冲突：列表换成最新，弹框保留已填内容，再存用新版本', async () => {
  await openDispatch()
  await menu('b', 'edit')
  await page!.get('[data-testid="tier-name"]').setValue('我改的名字')
  h.errors[put] = refused('conflict', { current: policy({ revision: 8, tiers: [tier('a', { label: '别处改的' }), tier('b')] }) })
  await click('[data-testid="tier-save"]')
  await flushPromises()
  expect(shownToasts()).toEqual(['刚在别处改过，已换成最新的'])
  expect(page!.get('[data-key="a"]').text()).toContain('别处改的')
  expect((page!.get('[data-testid="tier-name"]').element as HTMLInputElement).value).toBe('我改的名字')
  delete h.errors[put]
  h.replies[put] = (args) => ({ ...(args.policy as Policy), revision: 9 })
  await click('[data-testid="tier-save"]')
  await flushPromises()
  const sent = callsOf(put)[1].args as { expectedRevision: number; policy: Policy }
  expect([sent.expectedRevision, sent.policy.tiers!.map((x) => x.label)]).toEqual([8, ['别处改的', '我改的名字']])
  expect(page!.find('[data-testid="tier-dialog"]').exists()).toBe(false)
})

it('保存失败的提示走浮层，前后各行位置不变', async () => {
  await openDispatch()
  h.errors[put] = refused('request_unavailable')
  const before = layout()
  await menu('b', 'default')
  expect(shownToasts()).toEqual(['没有保存成功，请稍后再试'])
  expect(layout()).toBe(before)
  expect(page!.get('[data-testid="k-toasts"]').element.parentElement).toBe(page!.element)
})

it('占用的档删不了：列出行动名，只给「知道了」', async () => {
  await openDispatch()
  h.errors[put] = refused('tier_in_use', { references: [{ kind: 'action', id: 'tk_1', name: '登录改版' }, { kind: 'action', id: 'tk_2', name: '拆分二批' }] })
  await menu('b', 'delete')
  await click('[data-testid="dispatch-delete"]')
  expect(page!.get('[data-testid="dispatch-delete-text"]').text()).toBe('正在用这一档的行动：登录改版、拆分二批')
  expect(page!.findAll('.k-dialog-foot button').map((x) => x.text())).toEqual(['知道了'])
  await click('[data-testid="dispatch-got-it"]')
  expect(rowKeys()).toEqual(['a', 'b'])
})

it('键盘与拖动都能排序，整份按新顺序存', async () => {
  await openDispatch()
  h.replies[put] = (args) => ({ ...(args.policy as Policy), revision: 4 })
  await page!.get('[data-grip="b"]').trigger('keydown', { key: 'ArrowUp' })
  await flushPromises()
  expect([rowKeys(), document.activeElement?.getAttribute('data-grip')]).toEqual([['b', 'a'], 'b'])
  await page!.get('[data-grip="b"]').trigger('dragstart')
  await page!.get('[data-key="a"]').trigger('dragover', { clientY: 5 })
  await page!.get('[data-key="a"]').trigger('drop')
  await flushPromises()
  expect(rowKeys()).toEqual(['a', 'b'])
})

it('满 20 档不能再加；没选智能体的档标出来；推荐的档默认收起', async () => {
  await openDispatch(policy({ tiers: Array.from({ length: 20 }, (_, i) => tier(`t${i}`, i ? {} : { agent: '', model: '', machines: [] })) }))
  expect(page!.get('[data-testid="dispatch-add"]').attributes('disabled')).toBeDefined()
  expect(page!.get('[data-key="t0"]').text()).toContain('还没选智能体')
  expect(page!.get('[data-testid="dispatch-recommended"]').text()).toBe('推荐的档 5▸')
})

it('没给权限只影响分档页：点「去允许」改好后重读', async () => {
  h.errors[get] = new KiteAppError('denied', 'app_permission_required', -32010)
  await openDispatch()
  expect(page!.get('[data-testid="dispatch-permission"]').text()).toContain('没有允许管理派活分档')
  delete h.errors[get]
  h.openChanged = true
  await click('[data-testid="dispatch-allow"]')
  expect(h.opens).toEqual([{ target: 'app.permissions' }])
  expect(rowKeys()).toEqual(['a', 'b'])
})

it('电脑有变化时只在分档页看得见、且没开弹框时重读', async () => {
  await openDispatch()
  let n = 0
  const changed = async () => { h.notify('ui/notifications/host-context-changed', { changes: { fleet: { n: ++n, ids: ['m1'] } } }); await flushPromises() }
  await changed()
  expect(callsOf(get)).toHaveLength(2)
  await menu('a', 'edit')
  await changed()
  expect(callsOf(get)).toHaveLength(3) // 只多了弹框那次读选项
  await click('[data-testid="k-dialog-close"]')
  expect(callsOf(get)).toHaveLength(4)
  await click('.k-tab[data-key="retro"]')
  await changed()
  expect(callsOf(get)).toHaveLength(4)
})

// ── 守则 ──
const rule = (seq: number, oneLine: string, over: Partial<Rule> = {}): Rule => ({
  id: `r${seq}`, seq, oneLine, scenes: ['member'], status: 'in_use', version: 3, sources: [{ kind: 'action', id: 'tk_a', label: '汇流' }], ...over,
})
const rulesList = 'kite_list_rules', find = 'kite_find_action'
async function openRules(rules: Rule[], retired: Rule[] = []) {
  h.context = { pages: ['dispatch', 'rules'], 'com.lumenlan.kite/route': { path: '/rules', query: {} } }
  h.replies[rulesList] = (args) => {
    const rows = args.ruleId ? [...rules, ...retired].filter((r) => r.id === args.ruleId).map((r) => ({ ...r, detail: `说明${r.seq}` })) : args.state === 'retired' ? retired : rules
    return { rules: rows, inUse: rules.length, retired: retired.length, limit: 20 }
  }
  h.replies[find] = (args) => ({ actions: args.query ? [{ id: 'tk_c', codename: '清库' }] : [{ id: 'tk_a', codename: '汇流' }, { id: 'tk_b', codename: '牵线' }] })
  await openApp()
}
const ruleMenu = async (seq: number, item: string) => { await click(`[data-testid="rule-row-${seq}"] [data-testid="rule-more"]`); await click(`[data-testid="rule-menu-${item}"]`) }
const submit = () => click('[data-testid="rule-save"]')
const RAW_CODE = /rule_[a-z_]+|undefined|NaN|\[object/
async function draftRule(text: string) {
  await click('[data-testid="rules-new"]')
  await page!.get('[data-testid="rule-line"]').setValue(text)
  await click('[data-testid="rule-scene-merge_ci"]')
  await click('[data-testid="rule-source-add"]')
  await click('[data-testid="rule-source-tk_a"]')
}

it('守则首屏只读在用的；展开已退役、点编辑、选出处时才各取各的', async () => {
  await openRules([
    rule(1, '功能 PR 只跑自动轻量 CI', { scenes: ['merge_ci'], lastInjected: { codename: '汇流', at: '2026-11-05T00:00:00Z' } }),
    rule(2, '换方案时删净旧代码', { sources: ['汇流', '牵线', '清库'].map((label) => ({ kind: 'action', id: label, label })) }),
    rule(4, '推送前跑文档门', { flags: [{ flag: 'retire_candidate', idleStreak: 5 }] }),
  ], [rule(6, '旧的一句', { status: 'retired', mergedInto: 'r1' })])
  expect(h.calls).toEqual([{ name: rulesList, args: { state: 'in_use' } }])
  expect(page!.get('[data-testid="rules-usage"]').text()).toBe('3 / 20 条在用')
  expect(page!.get('[data-testid="rule-row-1"]').text()).toContain('汇流 · 11/5')
  expect(page!.get('[data-testid="rule-row-2"]').text()).toContain('出处 汇流 及另外 2 处')
  await click('[data-testid="rules-retired-toggle"]')
  expect(h.calls.at(-1)).toEqual({ name: rulesList, args: { state: 'retired' } })
  expect(page!.get('[data-testid="rule-retired-6"]').text()).toContain('已并入 #1')
  await page!.get('[data-testid="rules-filter"]').setValue('merge_ci')
  expect(page!.findAll('[data-testid^="rule-row-"]')).toHaveLength(1)
  await page!.get('[data-testid="rules-filter"]').setValue('')

  await ruleMenu(1, 'edit')
  expect(h.calls.at(-1)).toEqual({ name: rulesList, args: { ruleId: 'r1' } })
  expect((page!.get('[data-testid="rule-detail"]').element as HTMLTextAreaElement).value).toBe('说明1')
  expect(callsOf(find)).toEqual([])
  await click('[data-testid="rule-source-add"]')
  expect(callsOf(find)).toEqual([{ name: find, args: { limit: 30 } }])
  await click('[data-testid="rule-source-tk_b"]')
  await submit()
  expect(callsOf('kite_update_rule')[0].args).toMatchObject({ ruleId: 'r1', expectedVersion: 3, detail: '说明1', sources: [{ kind: 'action', id: 'tk_a' }, { kind: 'action', id: 'tk_b', label: '牵线' }] })

  await click('[data-testid="rule-idle-4"]')
  await click('[data-testid="rule-retire"]')
  expect(callsOf('kite_retire_rule')[0].args).toEqual({ ruleId: 'r4', expectedVersion: 3 })
  expect(page!.text()).not.toMatch(RAW_CODE)
})

it('撞上相近守则：写了理由才能再存；合并进它是改那一条；改写只收起提示。服务端没列候选也找得到', async () => {
  const old = rule(1, '功能 PR 只跑自动轻量 CI，不手动触发全量', { scenes: ['merge_ci'] })
  await openRules([old, rule(2, '界面改动先给用户过目', { scenes: ['merge_ci'] })])
  let listed: Record<string, unknown> = { candidates: [old] }
  h.replies.kite_write_rule = (args) => { if (!args.distinctFrom) throw refused('rule_conflict', listed); return {} }
  const text = '功能 PR 只跑轻量 CI，别手动触发全量'
  await draftRule(text)
  await submit()
  expect(page!.get('[data-testid="rule-conflict"]').text()).toContain('和已有的守则说的可能是同一件事')
  expect(page!.get('[data-testid="rule-save"]').attributes('disabled')).toBeDefined()
  await click('[data-testid="rule-conflict-distinct"]')
  await page!.get('[data-testid="rule-conflict-reason"]').setValue('这条管合并，那条管跑')
  await submit()
  expect(callsOf('kite_write_rule')[1].args.distinctFrom).toEqual([{ ruleId: 'r1', reason: '这条管合并，那条管跑' }])
  expect(page!.find('[data-testid="rule-dialog"]').exists()).toBe(false)

  listed = {}
  await draftRule(text)
  await submit()
  expect(page!.findAll('[data-testid="rule-conflict-merge"]').map((x) => x.text())).toEqual(['合并进 #1'])
  await click('[data-testid="rule-conflict-rewrite"]')
  expect(page!.find('[data-testid="rule-conflict"]').exists()).toBe(false)
  expect((page!.get('[data-testid="rule-line"]').element as HTMLInputElement).value).toBe(text)
  await submit()
  await click('[data-testid="rule-conflict-merge"]')
  expect(callsOf('kite_update_rule')[0].args).toMatchObject({ ruleId: 'r1', expectedVersion: 3, scenes: ['merge_ci'] })
})

it('守则空态、读取失败可重试；写失败只弹浮层、各行不动、不露错误码', async () => {
  h.errors[rulesList] = refused('rule_store_down')
  await openRules([])
  expect(page!.get('[data-testid="rules-failed"]').text()).toContain('守则没读出来，稍后再试')
  delete h.errors[rulesList]
  await click('[data-testid="rules-failed"] button')
  expect(page!.get('[data-testid="rules-empty"]').text()).toBe('还没有守则')
  page!.unmount()
  await openRules([rule(1, '一条')])
  const before = layout()
  h.errors.kite_retire_rule = refused('rule_something_new')
  await ruleMenu(1, 'retire')
  await click('[data-testid="rule-retire"]')
  expect(shownToasts()).toEqual(['操作没成功，稍后再试'])
  expect(layout()).toBe(before)

  h.replies[find] = () => ({ actions: [] })
  await click('[data-testid="rules-new"]')
  await click('[data-testid="rule-source-add"]')
  expect(page!.get('[data-testid="rule-source-empty"]').text()).toBe('还没有可选的会话')
})

it('守则版本冲突：填的留着，说清别处改成了什么，再存用新版本', async () => {
  const live = rule(1, '一条')
  await openRules([live])
  await ruleMenu(1, 'edit')
  await page!.get('[data-testid="rule-line"]').setValue('我改的')
  h.errors.kite_update_rule = refused('rule_version_conflict')
  Object.assign(live, { oneLine: '别处改的', version: 8 })
  await submit()
  expect(page!.get('[data-testid="rule-status"]').text()).toBe('刚在别处改过，现在是「别处改的」。核对后再保存')
  delete h.errors.kite_update_rule
  await submit()
  expect(callsOf('kite_update_rule')[1].args).toMatchObject({ expectedVersion: 8, oneLine: '我改的' })
})

it('守则满 20 条不能新建，超限另有说法', async () => {
  const many = (n: number) => Array.from({ length: n }, (_, i) => rule(i + 1, `第 ${i + 1} 条`))
  await openRules(many(20))
  expect(page!.get('[data-testid="rules-new"]').attributes('disabled')).toBeDefined()
  expect(page!.get('[data-testid="rules-usage"]').text()).toBe('已满 20 条，合并或退役几条才能新建')
  page!.unmount()
  await openRules(many(22))
  expect(page!.get('[data-testid="rules-usage"]').text()).toBe('在用 22 条，超过上限 20 条，请合并或退役几条')
})

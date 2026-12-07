// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { locale } from '../../i18n'

// 设置 → 守则：走真实的 REST 客户端，只在 fetch 这一层换成假服务端。夹具照 relay 的 ruleView / ruleError.detail() 原样形态。
const CODE = /rule_[a-z_]+|http_\d+|secret_like_content|undefined|NaN|\[object/

type Rule = Record<string, unknown>
const rule = (seq: number, line: string, extra: Rule = {}): Rule => ({
  id: `r${seq}`, seq, oneLine: line, scenes: ['member'], state: 'active', status: 'in_use', version: 3,
  sources: [{ kind: 'action', id: 'tk_a', label: '汇流' }], createdAt: '2026-10-20T00:00:00Z', updatedAt: '2026-10-21T00:00:00Z', ...extra,
})
const wrap = (rules: Rule[], over: Rule = {}) => ({ rules, inUse: rules.filter((r) => r.status === 'in_use').length, retired: rules.filter((r) => r.status === 'retired').length, limit: 20, revision: 7, ...over })

let table: Rule[]
let calls: { method: string; url: string; body: Record<string, unknown> }[]
let reply: (method: string, url: string, body: Record<string, unknown>) => { status: number; json: unknown } | null

function install() {
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const body = init?.body ? (JSON.parse(init.body as string) as Record<string, unknown>) : {}
    const method = init?.method ?? 'GET'
    calls.push({ method, url, body })
    const custom = reply(method, url, body)
    const r = custom ?? (method === 'GET' && url.startsWith('/api/rules?') ? { status: 200, json: wrap(table) } : method === 'GET' ? { status: 200, json: [{ id: 'tk_a', codename: '汇流' }, { id: 'tk_b', codename: '牵线' }] } : { status: 200, json: {} })
    return { ok: r.status < 400, status: r.status, json: async () => r.json } as Response
  }))
}

async function open(): Promise<VueWrapper> {
  const { default: SettingsRules } = await import('./SettingsRules.vue')
  const w = mount(SettingsRules, { attachTo: document.body })
  await flushPromises()
  return w
}
const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const click = async (sel: string) => { $(sel)!.dispatchEvent(new MouseEvent('click', { bubbles: true })); await flushPromises() }
async function type(sel: string, text: string) {
  const el = $<HTMLInputElement>(sel)!
  el.value = text
  el.dispatchEvent(new Event('input', { bubbles: true }))
  await flushPromises()
}

// 「选一个会话」：点开下拉，选第一个（汇流）。
async function pickSource() {
  await click('[data-testid="rule-source-add"]')
  await click('[data-testid="rule-source-pick"]')
  await click('[data-testid="rule-source-pick-opt-tk_a"]')
}

describe('设置 → 守则', () => {
  beforeAll(() => {
    HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) { this.setAttribute('open', '') }
  })
  beforeEach(async () => {
    locale.value = 'zh'
    calls = []
    reply = () => null
    table = []
    vi.resetModules()
    vi.doMock('../../api/config', async (orig) => ({ config: { ...(await orig<typeof import('../../api/config')>()).config, apiBase: '/api', mock: false } }))
    vi.doMock('@lumenlanai/kite-web/auth', async (orig) => ({ ...(await orig<object>()), accessToken: async () => 'tok' }))
    install()
  })
  afterEach(() => { vi.unstubAllGlobals(); vi.doUnmock('../../api/config'); vi.doUnmock('@lumenlanai/kite-web/auth'); document.body.innerHTML = '' })

  it('列表：用量与已退役分开；久未用上的提示在行里且可点', async () => {
    table = [
      rule(1, '功能 PR 只跑自动轻量 CI', { scenes: ['merge_ci'], lastInjected: { actionId: 'tk_a', codename: '汇流', at: '2026-11-05T00:00:00Z' } }),
      rule(2, '换方案时删净旧代码', { sources: [{ kind: 'action', id: 'a', label: '汇流' }, { kind: 'action', id: 'b', label: '牵线' }, { kind: 'action', id: 'c', label: '清库' }] }),
      rule(3, '界面改动先给用户过目'),
      rule(4, '推送前跑文档门', { flags: [{ flag: 'retire_candidate', idleStreak: 5 }] }),
      rule(6, '旧的一句', { state: 'retired', status: 'retired', mergedInto: 'r1' }),
    ]
    const w = await open()
    expect($('[data-testid="rules-usage"]')!.textContent).toContain('4 / 20 条在用')
    expect($('[data-testid="rule-row-1"]')!.textContent).toContain('汇流 · 11/5')
    expect($('[data-testid="rule-row-2"]')!.textContent).toContain('汇流 及另外 2 处')
    expect($('[data-testid="rule-hint-4"]')!.textContent).toBe('连续 5 个会话没用上，可以退役 ›')
    expect($('[data-testid="rule-retired-6"]')).toBeNull()
    await click('[data-testid="rules-retired-toggle"]')
    expect($('[data-testid="rule-retired-6"]')!.textContent).toContain('已并入 #1')
    // 久未用上的提示直接进「确认退役」，不用先开菜单；确认后按这一条的版本退役。
    await click('[data-testid="rule-hint-4"]')
    await click('[data-testid="rule-retire-confirm"]')
    expect(calls.find((c) => c.url === '/api/rules/r4/retire')!.body).toMatchObject({ expectedVersion: 3 })
    // 筛选：按时机只留命中的条目。
    await click('[data-testid="rules-filter-merge_ci"]')
    expect($('[data-testid="rule-row-3"]')).toBeNull()
    expect($('[data-testid="rule-row-1"]')).not.toBeNull()
    expect(w.text()).not.toMatch(CODE)
  })

  it('撞上相近守则：不是一回事要写理由再保存；合并进它是改那一条；改写这一条收起提示', async () => {
    table = [rule(1, '功能 PR 只跑自动轻量 CI，不手动触发全量', { scenes: ['merge_ci'] })]
    const cand = { id: 'r1', seq: 1, oneLine: table[0].oneLine, scenes: ['merge_ci'], similarity: 0.8, shared: ['pr'] }
    reply = (m, url, body) => (m === 'POST' && url === '/api/rules' && !body.distinctFrom ? { status: 409, json: { error: 'rule_conflict', candidates: [cand], sameScene: [] } } : null)
    await open()
    await click('[data-testid="rules-new"]')
    await type('[data-testid="rule-line"]', '功能 PR 只跑轻量 CI，别手动触发全量')
    await click('[data-testid="rule-scene-merge_ci"]')
    await pickSource()
    await click('[data-testid="rule-edit-save"]')
    expect($('[data-testid="rule-conflict"]')!.textContent).toContain('和已有的守则说的可能是同一件事')
    expect($<HTMLButtonElement>('[data-testid="rule-edit-save"]')!.disabled).toBe(true)
    // 不是一回事：理由写够 4 个字才能再保存，请求里带上 distinctFrom。
    await click('[data-testid="rule-conflict-distinct"]')
    await type('[data-testid="rule-conflict-reason"]', '这条管合并，那条管跑')
    await click('[data-testid="rule-edit-save"]')
    const posts = calls.filter((c) => c.method === 'POST' && c.url === '/api/rules')
    expect(posts).toHaveLength(2)
    expect(posts[1].body.distinctFrom).toEqual([{ ruleId: 'r1', reason: '这条管合并，那条管跑' }])
    expect($('[data-testid="rule-edit-dialog"]')).toBeNull()

    // 合并进 #1：不新建，改的是 #1 的时机与出处。
    await click('[data-testid="rules-new"]')
    await type('[data-testid="rule-line"]', '功能 PR 只跑轻量 CI，别手动触发全量')
    await click('[data-testid="rule-scene-merge_ci"]')
    await pickSource()
    reply = (m, url) => (m === 'POST' && url === '/api/rules' ? { status: 409, json: { error: 'rule_conflict', candidates: [cand] } } : null)
    await click('[data-testid="rule-edit-save"]')
    await click('[data-testid="rule-conflict-merge"]')
    const patch = calls.find((c) => c.method === 'PATCH')!
    expect(patch.url).toBe('/api/rules/r1')
    expect(patch.body).toMatchObject({ expectedVersion: 3, scenes: ['merge_ci'] })
    // 改写这一条：提示收起，句子还在输入框里。
    await click('[data-testid="rules-new"]')
    await type('[data-testid="rule-line"]', '功能 PR 只跑轻量 CI，别手动触发全量')
    await click('[data-testid="rule-scene-merge_ci"]')
    await pickSource()
    await click('[data-testid="rule-edit-save"]')
    await click('[data-testid="rule-conflict-rewrite"]')
    expect($('[data-testid="rule-conflict"]')).toBeNull()
    expect($<HTMLInputElement>('[data-testid="rule-line"]')!.value).toContain('别手动触发全量')
  })

  it('空态、读取失败可重试、任何错误码都落兜底句不露码', async () => {
    reply = (m, url) => (m === 'GET' && url.startsWith('/api/rules?') && calls.length === 1 ? { status: 503, json: { error: 'rule_store_down' } } : null)
    const w = await open()
    expect($('[data-testid="rules-load-failed"]')!.textContent).toContain('守则没读出来，稍后再试')
    await click('[data-testid="rules-load-failed"] button')
    expect($('[data-testid="rules-empty"]')!.textContent).toContain('还没有守则')
    expect($('[data-testid="rules-new"]')).not.toBeNull()
    table = [rule(1, '一条')]
    await w.unmount()
    reply = (m, url) => (m === 'POST' && url.endsWith('/retire') ? { status: 500, json: { error: 'rule_something_new' } } : null)
    const w2 = await open()
    await click('[data-testid="rule-more-1"]')
    await click('[data-testid="rule-menu-retire"]')
    await click('[data-testid="rule-retire-confirm"]')
    expect($('[data-testid="rules-notice"]')!.textContent).toBe('操作没成功，稍后再试')
    expect(w2.text()).not.toMatch(CODE)
  })

  it('满 20 条禁用新建并说明原因；超限单独提示', async () => {
    table = Array.from({ length: 20 }, (_, i) => rule(i + 1, `第 ${i + 1} 条`))
    const w = await open()
    expect($<HTMLButtonElement>('[data-testid="rules-new"]')!.disabled).toBe(true)
    expect($('[data-testid="rules-full"]')!.textContent).toBe('已满 20 条。合并相近的，或退役用不上的，再新建。')
    await w.unmount()
    reply = (m, url) => (m === 'GET' && url.startsWith('/api/rules?') ? { status: 200, json: wrap([...table, rule(21, '第 21 条'), rule(22, '第 22 条')]) } : null)
    await open()
    expect($('[data-testid="rules-over"]')!.textContent).toBe('在用 22 条，超过上限 20 条。合并或退役几条。')
    expect($('[data-testid="rules-full"]')).toBeNull()
  })
})

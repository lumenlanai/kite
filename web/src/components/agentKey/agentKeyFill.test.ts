import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installAuthProvider } from '@lumenlanai/kite-web/auth'
import { installPluginSurfaces } from '@lumenlanai/kite-web/surface'
import { useToasts } from '../../composables/useToast'
import { useAgentKeyStore } from '../../stores/agentKey'
import AgentKeyHost from '../keytail/AgentKeyHost.vue'
import AgentKeyDecisionCard from '../agentloop/AgentKeyDecisionCard.vue'
import type { DecisionView, KeySupport } from '../../wire/events'

vi.mock('../../api/config', async (orig) => {
  const m = await orig<typeof import('../../api/config')>()
  return { ...m, config: { ...m.config, mock: false, apiBase: '/api' } }
})

const SECRET = 'sk-local-test-0123456789'
// 账号里已经保存过一把（授权编号 rb_1、保险箱第 3 版），从机器设置点「更换」。
const actions = { canSetup: false, canReplace: true, canStop: true }
const SUPPORT: KeySupport = {
  account: { state: 'ready' }, binding: { active: true, bindingId: 'rb_1', authSeq: 1 }, actions, machines: [],
  agentKey: { account: { state: 'A1', checkedAt: '2026-11-30T00:00:00Z', keyVersion: { bindingId: 'rb_1', vaultVersion: 3 } }, machines: [], actions: { ...actions, canManage: false, canRetry: false } },
}

it('没有版本给填写框时用云鸢自带的输入框：每次保存恰好一次请求、不缓存，直填带打开时的钥匙版本、卡里由 relay 按卡上的基线比；值用完即清、不出现在页面与提示里；失败按码说人话、认不出的码兜底，提示是浮层不插进表单；钥匙已变的那次不算保存成功', async () => {
  setActivePinia(createPinia())
  installPluginSurfaces([])
  installAuthProvider({ bootstrap: async () => null, login: async () => {}, logout: async () => {}, accessToken: async () => 'tok' })
  const ok: [number, unknown] = [200, { keyVersion: { bindingId: 'rb_1', vaultVersion: 4 } }]
  const replies: [number, unknown][] = [[400, { error: 'invalid_request' }], [500, { error: 'something_new' }], ok, [409, { error: 'conflict' }], ok, ok]
  const fills: [string, RequestInit][] = []
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
    if (url.endsWith('/agent-keys/deepseek/support')) return new Response(JSON.stringify(SUPPORT))
    if (url.includes('/decisions')) return new Response(JSON.stringify({ decisions: [] }))
    fills.push([url, init])
    const [status, body] = replies.shift()!
    return new Response(JSON.stringify(body), { status })
  }))

  const store = useAgentKeyStore()
  mount(AgentKeyHost, { attachTo: document.body })
  store.handle('replace', { agent: 'deepseek', machineId: '', support: SUPPORT })
  await flushPromises()
  const form = () => document.querySelector<HTMLFormElement>('[data-testid="agent-key-fill-form"]')!
  const input = () => document.querySelector<HTMLInputElement>('[data-testid="agent-key-fill-input"]')!
  const lastToast = () => useToasts().items.value.map((x) => [x.kind, x.message]).at(-1)
  const save = async () => {
    input().value = SECRET
    input().dispatchEvent(new Event('input'))
    form().dispatchEvent(new Event('submit'))
    await flushPromises()
  }
  expect([document.querySelector('[data-testid="agent-key-fill-dialog"] h2')?.textContent, input().type]).toEqual(['更换 DeepSeek 密钥', 'password'])
  const shape = form().querySelectorAll('*').length

  // 认得的码说人话，输入框标成错误态；认不出的码兜底一句。值都已清掉，表单里没有多出提示条。
  await save()
  expect([lastToast(), input().value, input().getAttribute('aria-invalid'), form().querySelectorAll('*').length]).toEqual([['error', '请检查填写内容'], '', 'true', shape])
  await save()
  expect([lastToast(), input().value, form().querySelectorAll('*').length]).toEqual([['error', '暂时没能保存，请稍后再试'], '', shape])
  // 成功：框收起，说一句已保存
  await save()
  expect([store.dialog, lastToast()]).toEqual([null, ['success', '密钥已保存']])
  // 对话页打开的框（带「已保存」回调）：钥匙刚在别处换过（409）只说已变更、读回，不回调；下一次真写进去才回调，恰好一次。
  const onSaved = vi.fn()
  for (const changed of [true, false]) {
    store.handle('replace', { agent: 'deepseek', machineId: '', support: SUPPORT, onSaved })
    await flushPromises()
    await save()
    expect([store.dialog, onSaved.mock.calls.length, changed ? lastToast() : null]).toEqual([null, changed ? 0 : 1, changed ? ['error', '密钥已变更，请查看当前状态'] : null])
  }

  // 「等你决定」里的更换卡：带卡号、不带 expected（发 null 会和卡上的旧钥匙对不上）。
  const at = new Date().toISOString()
  const card = { id: 'akd_1', kind: 'agent_key.fill', status: 'pending', question: '', asker: { kind: 'session', name: '主持' }, createdAt: at, agentKey: { id: 'akd_1', kind: 'agent_key.fill', status: 'pending', agent: 'deepseek', intent: 'replace', target: { bindingId: 'rb_1', authSeq: 1 }, createdAt: at, expiresAt: at } } as DecisionView
  mount(AgentKeyDecisionCard, { props: { decision: card }, attachTo: document.body })
  await flushPromises()
  await save()

  const direct = ['/api/agent-keys/deepseek/fill', 'POST', 'no-store', { intent: 'replace', expected: { bindingId: 'rb_1', vaultVersion: 3 }, key: SECRET }]
  expect(fills.map(([url, init]) => [url, init.method, init.cache, JSON.parse(String(init.body))])).toEqual(
    [...Array(5).fill(direct), ['/api/agent-keys/deepseek/fill', 'POST', 'no-store', { decisionId: 'akd_1', intent: 'replace', key: SECRET }]],
  )
  expect(document.body.innerHTML + JSON.stringify(useToasts().items.value)).not.toContain(SECRET)
  vi.unstubAllGlobals()
})

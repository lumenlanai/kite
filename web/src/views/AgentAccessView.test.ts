// @vitest-environment jsdom
/// <reference types="node" />
import { spawnSync } from 'node:child_process'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../i18n'
import { config } from '../api/config'
import { useToasts } from '../composables/useToast'

// 「智能体接入」页：只剩接入本身与生态入口（原 MCP 服务 / Skills 页签已并进设置 · 插件）；生态入口的地址、命令、说明页链接全部来自配置层，复制的就是屏幕上写的那一条。
vi.mock('../api/agentAuth', async (orig) => ({ ...(await orig<typeof import('../api/agentAuth')>()), agentAPI: vi.fn(async () => ({ credentials: [] })) }))

const writeText = vi.fn(async (_text: string) => {})
beforeEach(() => { Element.prototype.scrollIntoView = () => {}; locale.value = 'zh'; setActivePinia(createPinia()); Object.assign(navigator, { clipboard: { writeText } }) })
afterEach(() => vi.clearAllMocks())

it('生态入口：远程地址与本机命令各有一个复制按钮，说明与 Skill 链接取自配置，中英文案齐全', async () => {
  const { default: AgentAccessView } = await import('./AgentAccessView.vue')
  history.replaceState({}, '', '/settings/agents')
  const w = mount(AgentAccessView)
  await flushPromises()
  const eco = w.get('[data-testid="eco-mcp"]')
  expect([w.find('h1').exists(), w.find('[role="tablist"]').exists()]).toEqual([false, false]) // 没有页标题，也没有页签
  expect(eco.get('[data-testid="eco-remote"]').text()).toBe(config.ecosystemMcpUrl)
  expect(eco.get('[data-testid="eco-local"]').text()).toBe('lumenlan mcp')
  expect(eco.get('[data-testid="eco-guides"]').attributes('href')).toBe(config.ecosystemMcpGuideUrl)
  expect(eco.get('[data-testid="eco-skill"]').attributes('href')).toBe(`${config.ecosystemMcpGuideUrl}#skill`)

  await eco.get('[data-testid="eco-copy-remote"]').trigger('click')
  await eco.get('[data-testid="eco-copy-local"]').trigger('click')
  expect(writeText.mock.calls.map((c) => c[0])).toEqual([config.ecosystemMcpUrl, 'lumenlan mcp'])
  expect(eco.get('[data-testid="eco-copy-local"]').text()).toBe('已复制')
  expect(eco.text()).toContain('在任何编程智能体里接入生态应用：只配一个入口，登录一次，就能用你开通的全部产品。')

  locale.value = 'en'
  await nextTick()
  expect(eco.text()).toContain('Connect any coding agent to the ecosystem apps: one entry, one sign-in, all your products.')
  expect(eco.get('[data-testid="eco-guides"]').text()).toBe('View instructions →')
  expect(eco.text()).not.toMatch(/[一-鿿]/)

  // 页首一句话配「去插件」；不再有服务、说明两个页签与面板；生态区块在接入内容下方。
  locale.value = 'zh'
  await nextTick()
  const { useSettingsUiStore } = await import('../stores/settingsUi')
  const ui = useSettingsUiStore()
  expect(w.get('main').element.firstElementChild?.getAttribute('data-testid')).toBe('agent-access-plugins')
  expect(w.get('[data-testid="agent-access-plugins"]').text()).toBe('它能用的能力与说明，在「插件」里管理。去插件')
  expect(['[role="tab"]', '[data-testid="mcp-services-panel"]', '[data-testid="skill-panel"]'].map((q) => w.find(q).exists())).toEqual([false, false, false])
  expect(w.get('[data-testid="agent-auth"]').element.nextElementSibling?.getAttribute('data-testid')).toBe('eco-mcp')
  await w.get('[data-testid="agent-access-plugins"] button').trigger('click')
  expect([ui.open, ui.activeTab]).toEqual([true, 'plugins'])
  locale.value = 'en'
  await nextTick()
  expect(w.get('[data-testid="agent-access-plugins"]').text()).toBe('Manage the abilities and guides they can use in Plugins.Go to Plugins')

  // 旧链接 /settings/agents?mcp=x&mcpFocus=egress（真实路由导航）：宽、窄两种视口都先归一化再分流，落到设置 · 插件并带 plugin / focus；不带 mcp 的仍落到智能体接入。
  const { createRouter, createMemoryHistory } = await import('vue-router')
  const { legacyRedirectRoutes } = await import('../router/legacyRedirects')
  for (const narrow of [false, true]) {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/', component: { template: '<div />' } }, ...legacyRedirectRoutes({ dialogLanding: (q) => ({ path: '/', query: q }), isNarrow: () => narrow })],
    })
    await router.push('/settings/agents?mcp=x&mcpFocus=egress')
    expect([narrow, router.currentRoute.value.path, router.currentRoute.value.query]).toEqual([narrow, '/', { settings: 'plugins', plugin: 'x', focus: 'egress' }])
    await router.push('/settings/agents?skill=s1')
    expect([narrow, router.currentRoute.value.path, router.currentRoute.value.query]).toEqual([narrow, '/', { settings: 'plugins', plugin: 's1' }])
    await router.push('/settings/agents')
    expect([narrow, router.currentRoute.value.path, router.currentRoute.value.query]).toEqual(narrow ? [narrow, '/settings/agents', {}] : [narrow, '/', { settings: 'agents' }])
  }
})

const KEY = 'demo_example_only_a1b2c3d4e5f6_9x4k'
const CRED = { id: 'c1', name: 'Demo', source: 'manual', scopes: ['machines.read'], machines: null, createdAt: '2026-01-01T00:00:00Z', expiresAt: '2099-01-01T00:00:00Z', lastUsedAt: null, revoked: false }

async function mountPage() {
  const { agentAPI } = await import('../api/agentAuth')
  vi.mocked(agentAPI).mockImplementation((async (_path: string, method = 'GET') => (method === 'POST' ? { access_token: KEY } : { credentials: [CRED] })) as typeof agentAPI)
  config.mock = false
  HTMLDialogElement.prototype.showModal = function () { this.setAttribute('open', '') }
  const { default: View } = await import('./AgentAccessView.vue')
  const w = mount(View, { attachTo: document.body, global: { stubs: { teleport: true } } })
  await flushPromises()
  const click = async (sel: string) => { await w.get(sel).trigger('click'); await flushPromises() }
  const create = async () => { await click('[data-testid="agent-create"]'); await w.get('[data-testid="agent-name"]').setValue('Demo'); await click('[data-testid="agent-generate"]') }
  return { w, agentAPI, click, create }
}
/** 完整明文不在任何属性里（含输入框的当前值）。 */
const inAttributes = () => [...document.querySelectorAll('*')].some((el) => [...el.attributes].some((a) => a.value.includes(KEY)) || (el as HTMLInputElement).value?.includes?.(KEY))

it('手工创建走弹框：三处文案分开；结果只露头尾、复制的是完整密钥，没复制就关要再确认', async () => {
  const { w, agentAPI, click, create } = await mountPage()
  await click('[data-testid="agent-create"]')
  expect([w.get('[data-testid="agent-create"]').text(), w.get('#rds-title').text(), w.get('[data-testid="agent-generate"]').text()]).toEqual(['手工创建', '新建接入凭据', '生成密钥'])
  expect(w.get('[data-testid="agent-generate"]').attributes('disabled')).toBeDefined()
  await create()
  expect(agentAPI).toHaveBeenCalledWith('/credentials', 'POST', { name: 'Demo', scopes: ['machines.read'], machines: [], days: 90 })
  expect([w.find('.credential').exists(), w.get('#rds-title').text(), w.get('[data-testid="agent-key"]').text()]).toEqual([false, '密钥已生成', 'demo_exa…9x4k'])
  expect([w.html().includes(KEY), inAttributes()]).toEqual([false, false])
  await click('[data-testid="agent-done"]')
  expect(w.get('[data-testid="agent-lose-key"]').text()).toContain('密钥还没复制')
  await click('[data-testid="agent-lose-key"] .cd-cancel')
  expect(w.find('[data-testid="agent-lose-key"]').exists()).toBe(false)
  await click('[data-testid="agent-done"]')
  await click('[data-testid="agent-lose-key"] .cd-confirm')
  expect(w.find('[data-testid="agent-dialog"]').exists()).toBe(false)
  await create()
  await click('[aria-label="复制密钥"]')
  expect(writeText).toHaveBeenLastCalledWith(KEY)
  expect(useToasts().items.value.at(-1)?.message).toBe('已复制')
  expect(w.get('[data-testid="agent-done"]').text()).toBe('完成')
  await click('[data-testid="agent-done"]')
  expect(w.find('[data-testid="agent-dialog"]').exists()).toBe(false)
  w.unmount()
})

it('复制失败原地展开并选中完整密钥，手动复制后可直接关；三种客户端各有命令或地址；英文界面不带中文', async () => {
  const { w, click, create } = await mountPage()
  locale.value = 'en'
  await create()
  writeText.mockRejectedValueOnce(new Error('denied'))
  await click('[aria-label="Copy key"]')
  expect([w.get('[data-testid="agent-key"]').text(), window.getSelection()?.toString(), inAttributes()]).toEqual([KEY, KEY, false])
  await w.get('[data-testid="agent-key"]').trigger('copy')
  expect(w.get('[data-testid="agent-done"]').text()).toBe('Done')
  const { CONNECT_CLIENTS, buildAgentConnectCommand } = await import('../util/agentAccessManual')
  const endpoint = w.get('[data-testid="agent-panel-2"] code').text()
  const wanted = [...CONNECT_CLIENTS.map((c) => buildAgentConnectCommand(c, endpoint)), endpoint]
  expect(w.findAll('[role="tab"]').map((tab) => tab.text())).toEqual(['Claude Code', 'Codex', 'Other'])
  for (const [id, want] of wanted.entries()) {
    await click(`[data-client="${id}"]`)
    expect(w.findAll('.aa-panel:not(.off)').map((p) => p.attributes('data-testid'))).toEqual([`agent-panel-${id}`])
    const shown = useToasts().items.value.length
    await click(`[data-testid="agent-panel-${id}"] [data-testid="copy-btn"]`)
    expect(useToasts().items.value.slice(shown).map((it) => it.message)).toEqual(['Copied'])
    expect(writeText).toHaveBeenLastCalledWith(want)
  }
  await w.get('[data-client="2"]').trigger('keydown', { key: 'ArrowRight' })
  expect(w.get('[data-client="0"]').attributes('aria-selected')).toBe('true')
  expect(w.get('[data-testid="agent-dialog"]').text()).not.toMatch(/[一-鿿]/)
  await click('[data-testid="agent-done"]')
  expect(w.find('[data-testid="agent-dialog"]').exists()).toBe(false)
  w.unmount()
})

it('改名与撤销走弹框，确认后才调接口', async () => {
  const { w, agentAPI, click } = await mountPage()
  await click('.aa-acts button:first-child')
  const input = w.get('[data-testid="agent-rename"] input')
  expect((input.element as HTMLInputElement).value).toBe('Demo')
  await input.setValue(' ')
  expect(w.get('[data-testid="agent-rename-save"]').attributes('disabled')).toBeDefined()
  await input.setValue('Demo 2')
  await input.trigger('keydown', { key: 'Enter' })
  await flushPromises()
  expect(agentAPI).toHaveBeenCalledWith('/credentials/c1', 'PATCH', { name: 'Demo 2' })
  await click('.aa-acts button:last-child')
  expect(w.get('[data-testid="agent-revoke"]').text()).toContain('撤销「Demo」？')
  expect(agentAPI).not.toHaveBeenCalledWith('/credentials/c1', 'DELETE')
  await click('[data-testid="agent-revoke"] .cd-confirm')
  expect(vi.mocked(agentAPI).mock.calls.slice(-2).map((c) => c[1] ?? 'GET')).toEqual(['DELETE', 'GET']) // 撤销后刷新列表
  expect(w.find('[data-testid="agent-revoke"]').exists()).toBe(false)
  w.unmount()
})

it('授权页：选了「选择机器」后取消机器权限，可直接允许且不带机器', async () => {
  const { agentAPI } = await import('../api/agentAuth')
  vi.mocked(agentAPI).mockImplementation((async () => ({ name: 'Demo', scopes: ['remote.exec', 'machines.read'], createdAt: '2026-01-01T00:00:00Z', expiresAt: '2099-01-01T00:00:00Z' })) as typeof agentAPI)
  config.mock = false
  const { default: View } = await import('./AgentAuthView.vue')
  const { createRouter, createMemoryHistory } = await import('vue-router')
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:p(.*)*', component: View }] })
  await router.push('/agent-auth?code=K7QM-4TXR')
  const w = mount(View, { global: { plugins: [router] } })
  await flushPromises()
  const allow = () => [w.get('button.primary').attributes('disabled') !== undefined, w.text().includes('至少选择一台机器')]
  w.findComponent({ name: 'AgentGrantFields' }).vm.$emit('update:limited', true)
  await nextTick()
  expect(allow()).toEqual([true, true])
  await w.get('input[value="remote.exec"]').setValue(false)
  expect(allow()).toEqual([false, false])
  await w.get('button.primary').trigger('click')
  expect(agentAPI).toHaveBeenLastCalledWith('/decision', 'POST', expect.objectContaining({ decision: 'allow', machines: [] }))
  w.unmount()
})

it('密钥缩略不回完整明文；接入命令在 bash 里：读到的密钥只经环境变量传入，空输入不接入，网址不被展开', async () => {
  const { CONNECT_CLIENTS, buildAgentConnectCommand, maskAgentToken } = await import('../util/agentAccessManual')
  expect(['abcd', 'abcdefgh', 'abcdefghijkl', 'abcdefghijklm'].map(maskAgentToken)).toEqual(['…', 'ab…gh', 'ab…kl', 'abcdefgh…jklm'])
  const url = "https://x.test/mcp?a=1&b='$(echo boom)"
  for (const client of CONNECT_CLIENTS) {
    const bin = client.add('').split(' ')[0]
    const command = buildAgentConnectCommand(client, url)
    expect([command.includes(KEY), /read\s+-\w*p/.test(command)]).toEqual([false, false])
    const run = (input: string) => spawnSync('bash', ['-c', `${bin}() { printf '[%s]' "$@" "$KITE_AGENT_TOKEN"; }\n${command}`], { input, encoding: 'utf8', env: { PATH: process.env.PATH } }).stdout
    expect(run(`${KEY}\n`)).toContain(`[${url}]`)
    expect(run(`${KEY}\n`)).toContain(`[${KEY}]`)
    expect(run('\n')).toContain('No key entered.')
    expect(run('\n')).not.toContain('[')
  }
})

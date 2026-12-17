// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../i18n'
import { config } from '../api/config'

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

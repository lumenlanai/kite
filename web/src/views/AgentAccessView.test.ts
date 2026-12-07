// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../i18n'
import { config } from '../api/config'

// 「MCP / Skills」页顶部的生态入口：地址、命令、说明页链接全部来自配置层，复制的就是屏幕上写的那一条。
vi.mock('../api/agentAuth', async (orig) => ({ ...(await orig<typeof import('../api/agentAuth')>()), agentAPI: vi.fn(async () => ({ credentials: [] })) }))

const writeText = vi.fn(async (_text: string) => {})
beforeEach(() => { Element.prototype.scrollIntoView = () => {}; locale.value = 'zh'; setActivePinia(createPinia()); Object.assign(navigator, { clipboard: { writeText } }) })
afterEach(() => vi.clearAllMocks())

it('生态入口：远程地址与本机命令各有一个复制按钮，说明与 Skill 链接取自配置，中英文案齐全', async () => {
  const { default: AgentAccessView } = await import('./AgentAccessView.vue')
  history.replaceState({}, '', '/settings/agents?tab=mcp')
  const w = mount(AgentAccessView)
  await flushPromises()
  const eco = w.get('[data-testid="eco-mcp"]')
  expect([w.find('h1').exists(), w.get('[role="tablist"]').attributes('aria-label')]).toEqual([false, 'MCP / Skills']) // 没有可见的页标题，页签条带无障碍名称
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

  // 页面最上面一排横向页签「接入 / MCP 服务 / Skills」，一次只显示一个区块；不带参数默认落在「接入」；生态入口在 MCP 服务页签里、紧挨着服务块。
  // 深链 ?mcp=<服务 id> 直接打开那个服务的绑定弹框，并把参数从地址栏抹掉。
  locale.value = 'zh'
  await nextTick()
  history.replaceState({}, '', '/settings/agents')
  const w2 = mount(AgentAccessView)
  await flushPromises()
  const tabs = () => w2.findAll('[role="tab"]')
  const shown = () => [w2.find('[data-testid="agent-auth"]').exists(), w2.find('[data-testid="mcp-services-panel"]').exists(), w2.find('[data-testid="skill-panel"]').exists()]
  expect(w2.get('main').element.firstElementChild?.getAttribute('data-testid')).toBe('agent-access-tabs') // 页签条就是页面最上面一行
  expect(tabs().map((x) => [x.text(), x.attributes('aria-selected')])).toEqual([['接入', 'true'], ['MCP 服务', 'false'], ['Skills', 'false']])
  expect(shown()).toEqual([true, false, false]) // 默认「接入」：「让你的 AI 自己接入」整块——说明句 + 手工创建、复制框、已接入列表；没有重复小标题
  const connect = w2.get('[data-testid="agent-auth"]')
  expect([connect.find('h2').exists(), connect.get('.mcs-desc').text(), connect.get('.mcs-head [data-testid="agent-create"]').text(), (connect.get('.invite input').element as HTMLInputElement).value.includes('/skill.md')]).toEqual([false, '把这句话发给它，它会读说明、发起申请，你在这里点一下允许就好。', '手工创建', true])
  await tabs()[1]!.trigger('click') // 切到 MCP 服务：生态入口紧挨着服务块；页签状态写进地址
  expect([shown(), location.search]).toEqual([[false, true, false], '?tab=mcp'])
  const eco2 = w2.get('[data-testid="eco-mcp"]')
  expect(eco2.element.nextElementSibling?.getAttribute('data-testid')).toBe('mcp-services-panel')
  await tabs()[2]!.trigger('click') // 切到 Skills：只剩 Skill 块，生态入口消失
  expect([shown(), w2.find('[data-testid="eco-mcp"]').exists(), location.search]).toEqual([[false, false, true], false, '?tab=skills'])
  expect(w2.find('[data-testid="skill-panel"] h2').exists()).toBe(false) // Skills 页签下同理，没有重复小标题
  // 与 MCP 服务页签同一版式：说明句在左、「新建 Skill」在右，同一个页头
  expect([w2.get('[data-testid="skill-panel"] .mcs-desc').text(), w2.get('[data-testid="skill-panel"] header [data-testid="skill-add"]').text()]).toEqual(['把常用做法写成 Skill，你的智能体会在合适的时候照着做。', '新建 Skill'])
  await tabs()[0]!.trigger('click')
  expect([shown(), location.search]).toEqual([[true, false, false], '?tab=connect'])
  locale.value = 'en'
  await nextTick()
  expect(tabs().map((x) => x.text())).toEqual(['Connect', 'MCP services', 'Skills'])
  locale.value = 'zh'
  await nextTick()
  // 刷新后保持：地址里是 ?tab=skills 就直接落在 Skills；?tab=connect 落在接入；带 ?mcp= 的深链一律落在 MCP 服务，不管 ?tab= 写什么。
  history.replaceState({}, '', '/settings/agents?tab=skills')
  const reloaded = mount(AgentAccessView)
  await flushPromises()
  expect([reloaded.find('[data-testid="skill-panel"]').exists(), reloaded.find('[data-testid="mcp-services-panel"]').exists(), reloaded.findAll('[role="tab"]')[2]!.attributes('aria-selected')]).toEqual([true, false, 'true'])
  history.replaceState({}, '', '/settings/agents?tab=connect')
  const connected = mount(AgentAccessView)
  await flushPromises()
  expect([connected.find('[data-testid="agent-auth"]').exists(), connected.find('[data-testid="mcp-services-panel"]').exists(), connected.findAll('[role="tab"]')[0]!.attributes('aria-selected')]).toEqual([true, false, 'true'])
  history.replaceState({}, '', '/settings/agents?tab=mcp')
  const mcpTab = mount(AgentAccessView)
  await flushPromises()
  expect([mcpTab.find('[data-testid="mcp-services-panel"] h2').exists(), mcpTab.get('[data-testid="mcp-services-panel"]').attributes('aria-label')]).toEqual([false, 'MCP 服务']) // 页签已叫「MCP 服务」，页签下不再重复小标题
  expect(mcpTab.find('[data-testid="mcp-bind-dialog"]').exists()).toBe(false)
  history.replaceState({}, '', '/settings/agents?tab=skills&mcp=svc_unbound')
  const linked = mount(AgentAccessView)
  await flushPromises()
  await vi.waitFor(() => expect(linked.find('[data-testid="mcp-bind-dialog"]').exists()).toBe(true))
  expect(linked.find('[data-testid="skill-panel"]').exists()).toBe(false)
  expect(location.search).toBe('?tab=skills')
})

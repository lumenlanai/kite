// @vitest-environment jsdom
// 新建会话首条消息不重复：首条消息随起会话一次提交（initialPrompt + 键 = requestId），不再在会话落地后另发一条；
// 没等到回音后再点沿用原键，改了正文或已明确失败才换新键。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { routerKey } from 'vue-router'
import { locale, t } from '../i18n'
import { kite } from '../api/ws'
import { useFleetStore } from '../stores/fleet'
import { useUiModeStore } from '../stores/uiMode'
import { useDeliveriesStore } from '../stores/deliveries'
import { dismissToast, useToasts } from '../composables/useToast'
import type { Machine } from '../wire/view'
import type { SessionError, SessionStarted } from '../wire/events'

vi.mock('../api/agentCatalog', async (orig) => ({ ...(await orig<typeof import('../api/agentCatalog')>()), fetchAgentCatalog: async () => [] }))
vi.mock('../api/modelOptions', async (orig) => ({ ...(await orig<typeof import('../api/modelOptions')>()), fetchRunOptions: async () => ({ models: [], efforts: [] }) }))
vi.mock('../api/memory', async (orig) => ({ ...(await orig<typeof import('../api/memory')>()), fetchMemoryFacts: async () => [] }))

import NewWorkComposer from './NewWorkComposer.vue'

const machine = {
  id: 'm1', online: true, owned: true, pending: 0, os: 'linux', workspace: '/work/proj',
  agents: [{ name: 'claude', vendor: 'claude-code', installed: true, state: 'idle' }],
  supportedAgents: [{ name: 'claude', vendor: 'claude-code', display: 'Claude Code', installed: true }],
} as unknown as Machine

let outcome: (o: SessionStarted | SessionError) => void
let keys = 0

async function mountComposer() {
  const pinia = createPinia()
  useFleetStore(pinia).machines = [structuredClone(machine)]
  useUiModeStore(pinia).mode = 'easy'
  const w = mount(NewWorkComposer, {
    props: { initialMachineId: 'm1', initialAgent: 'claude' },
    global: { plugins: [pinia], provide: { [routerKey as symbol]: { push: vi.fn() } } },
    attachTo: document.body,
  })
  await flushPromises()
  await vi.waitFor(() => expect(w.get('[data-testid="nwc-send"]').attributes('aria-busy')).toBe('false'))
  return { w, pinia }
}

beforeEach(() => {
  vi.useFakeTimers()
  locale.value = 'zh'
  localStorage.clear()
  keys = 0
  vi.spyOn(kite, 'startSession').mockImplementation(() => undefined)
  vi.spyOn(kite, 'newSessionRequestID').mockImplementation(() => `req-${++keys}`)
  vi.spyOn(kite, 'onSessionStartOutcome').mockImplementation((listener) => {
    outcome = listener
    return () => {}
  })
})
afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

const calls = () => vi.mocked(kite.startSession).mock.calls as unknown[][]
const requestIdOf = (call: number) => calls()[call]![7]

it('首条消息随起会话一次提交：快速双击、连按回车、回车后点击都只起一次，落地后不再另发', async () => {
  const { w, pinia } = await mountComposer()
  const send = vi.spyOn(useDeliveriesStore(pinia), 'send')
  const input = w.get('[data-testid="nwc-input"]')
  await input.setValue('帮我看看这个仓库')
  const click = () => w.get('[data-testid="nwc-send"]').trigger('click')
  await click(); await click()
  await input.trigger('keydown', { key: 'Enter' }); await input.trigger('keydown', { key: 'Enter' })
  await click()
  await flushPromises()
  expect(calls()).toHaveLength(1)
  const args = calls()[0]!
  expect(args.slice(0, 2)).toEqual(['m1', 'claude'])
  expect(args[4]).toBe('帮我看看这个仓库') // initialPrompt：首条消息随起会话一起提交
  expect(args[7]).toBe('req-1') // 键 = requestId（ws.startSession 把它同时作为 initialDeliveryId）
  outcome({ requestId: 'req-1', sessionId: 's1', machineId: 'm1' } as SessionStarted)
  await flushPromises()
  expect(w.emitted('started')).toEqual([['s1']])
  expect(send).not.toHaveBeenCalled() // 落地后不再另发首条消息
})

it('没等到回音后再点沿用原键；改了正文换新键；收到失败回执后再点换新键', async () => {
  const { w } = await mountComposer()
  const input = w.get('[data-testid="nwc-input"]')
  const click = async () => { await w.get('[data-testid="nwc-send"]').trigger('click'); await flushPromises() }
  const unconfirm = async () => { await vi.advanceTimersByTimeAsync(151_000); await flushPromises() }
  await input.setValue('第一版')
  await click()
  await unconfirm()
  expect(w.get('[data-testid="nwc-status"]').text()).toContain(t('newTerm.stateUnconfirmed'))
  await click()
  expect(calls()).toHaveLength(2)
  expect(requestIdOf(1)).toBe(requestIdOf(0)) // 没等到回音：沿用原键，服务端按它认出同一次提交
  await unconfirm()
  await input.setValue('改了说法')
  await click()
  expect(calls()).toHaveLength(3)
  expect(requestIdOf(2)).not.toBe(requestIdOf(1)) // 内容改了：换新键
  outcome({ requestId: requestIdOf(2) as string, code: 'start_timeout', message: 'x' } as SessionError)
  await flushPromises()
  await click()
  expect(calls()).toHaveLength(4)
  expect(requestIdOf(3)).not.toBe(requestIdOf(2)) // 已有明确失败回执：换新键

  // 起会话被拒（审批方式用不了）：原因只用浮层说一次；输入框下方不新增文字，也不留错误节点（提示出现前后布局不变）。
  const toasts = useToasts()
  for (const item of [...toasts.items.value]) dismissToast(item.id)
  const before = w.get('.nwc-row').element.parentElement!.children.length
  outcome({ requestId: requestIdOf(3) as string, code: 'permission_mode_unsupported', message: '服务端原句（不应出现）' } as SessionError)
  await flushPromises()
  const reason = '这个智能体用不了所选的审批方式。'
  const status = w.find('[data-testid="nwc-status"]')
  expect(status.exists() ? status.text() : '').not.toContain(reason)
  expect(w.get('.nwc-row').element.parentElement!.children.length).toBe(before)
  expect(toasts.items.value.map((item) => [item.kind, item.message])).toEqual([['error', reason]])
})

// S-C3②：电脑报了「能接收存好的密钥的档」时，审批方式菜单里不能接收的选项带后缀，能接收的不带。
it('审批方式选项：不能接收存好的密钥的带后缀，能接收的不带', async () => {
  const agent = { name: 'claude', vendor: 'claude-code', installed: true, state: 'idle', caps: { permissionModes: ['default', 'auto', 'bypassPermissions'], secretDelivery: true, secretModes: ['default', 'auto'] } }
  const pinia = createPinia()
  useFleetStore(pinia).machines = [structuredClone({ ...machine, agents: [agent] }) as unknown as Machine]
  useUiModeStore(pinia).mode = 'easy'
  const w = mount(NewWorkComposer, { props: { initialMachineId: 'm1', initialAgent: 'claude' }, global: { plugins: [pinia], provide: { [routerKey as symbol]: { push: vi.fn() } } }, attachTo: document.body })
  await flushPromises()
  await vi.waitFor(() => expect(w.find('[data-testid="nwc-chip-approval"]').exists()).toBe(true))
  await w.get('[data-testid="nwc-chip-approval"]').trigger('click')
  const rows = Array.from(document.body.querySelectorAll('.nwc-opt')).map((el) => el.textContent ?? '')
  expect(rows).toHaveLength(3)
  expect(rows.filter((r) => r.includes('不能接收存好的密钥'))).toHaveLength(1)
  expect(rows.find((r) => r.includes('bypassPermissions'))).toContain('不能接收存好的密钥')
})

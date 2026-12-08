// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { h } from 'vue'
import { createAdminRun } from '../api/adminRuns'
import { useDecisionsStore } from '../stores/decisions'
import { useFleetStore } from '../stores/fleet'
import type { AdminRunAvailability, AgentSandbox, DecisionView } from '../wire/events'
import type { Machine } from '../wire/view'
import MachineSettingsModal from './MachineSettingsModal.vue'

vi.mock('../api/adminRuns', async (orig) => ({ ...(await orig<object>()), createAdminRun: vi.fn() }))
vi.mock('./AdminTerminalDialog.vue', () => ({ __esModule: true, default: { props: ['admin'], setup: (p: { admin: { runId: string } }) => () => h('div', { 'data-testid': 'admin-dialog' }, p.admin.runId) } }))

// 机器设置·默认审批：沙箱支持按钮各状态的文案、发起与确认；通道用不了时置灰并悬停说明；各状态下行结构不变。
const tpl = (name: string) => ({ name, summary: { zh: '', en: '' }, params: [{ name: 'agent', values: ['antigravity'] }] })
const OK: AdminRunAvailability = { available: true, templates: [tpl('sandbox_userns_enable'), tpl('sandbox_userns_disable')] }
const machine = (over: Partial<Machine> = {}, sandbox?: AgentSandbox['state']): Machine => ({
  id: 'm1', online: true, pending: 0, adminRun: OK,
  supportedAgents: [{ name: 'agy', vendor: 'antigravity', display: 'Antigravity', installed: true }, { name: 'codex', vendor: 'codex', display: 'Codex', installed: true }],
  agents: [{ name: 'agy', vendor: 'antigravity', installed: true, sandbox: sandbox ? { state: sandbox } : undefined }],
  ...over,
} as Machine)
const card = (): DecisionView => ({
  id: 'am_adm_x', kind: 'access', status: 'pending', question: '', asker: { kind: 'agent', name: '' }, createdAt: new Date().toISOString(),
  access: { sub: 'admin', sourceId: 'adm_x', admin: { runId: 'adm_x', state: 'requested', kind: 'template', summary: {}, command: '', full: '', initiator: { name: '' }, initiatorKind: 'user', timeoutSeconds: 120, opens: 0 } },
} as unknown as DecisionView)

beforeEach(() => {
  setActivePinia(createPinia())
  vi.mocked(createAdminRun).mockReset().mockResolvedValue({ runId: 'adm_x', state: 'preparing' })
})
afterEach(() => { document.body.innerHTML = '' })

it('沙箱支持按钮：各状态文案与发起、关闭先确认、通道不可用置灰并悬停说明，行结构始终相同', async () => {
  const fleet = useFleetStore()
  const set = async (over: Partial<Machine> = {}, sandbox?: AgentSandbox['state']) => { fleet.machines = [machine(over, sandbox)]; await flushPromises() }
  await set({}, 'suggested')
  const w = mount(MachineSettingsModal, { props: { machineId: 'm1' }, attachTo: document.body })
  await w.findAll('.ms-nav-item')[2]!.trigger('click')
  const btn = () => w.find('[data-testid="sandbox-agy"]')
  const rows = () => w.findAll('.sc-perm').map((r) => [...r.element.children].map((c) => `${c.tagName}.${c.classList[0]}`).join('|'))
  const tip = async (show: boolean) => { await btn().trigger(show ? 'mouseenter' : 'mouseleave'); await flushPromises(); return document.querySelector('[data-testid="sandbox-tip"]')?.textContent ?? '' }
  const base = rows()
  expect(base.length).toBe(2)

  // 缺省 → 操作位为空；其余各态的文案逐字对上，行的子节点结构不变。
  await set({}, undefined)
  expect(btn().exists()).toBe(false)
  expect(w.get('[data-testid="sandbox-slot-agy"]').text()).toBe('')
  for (const [state, text] of [['suggested', '开启沙箱支持'], ['enabled', '沙箱已开启'], ['stale', '重新开启沙箱支持'], ['failed', '沙箱没起作用']] as const) {
    await set({}, state)
    expect(btn().text(), state).toBe(text)
    expect(rows(), state).toEqual(base)
  }
  // 能点时悬停说本项是做什么的（含智能体显示名）。
  await set({}, 'suggested')
  expect(await tip(true)).toContain('这台电脑的安全设置不让 Antigravity 使用它自带的沙箱')
  await tip(false)

  // 正在处理：灰色不可点，点了不发起。
  await set({ adminRunActive: { runId: 'adm_y', template: 'sandbox_userns_enable', args: { agent: 'antigravity' }, state: 'trial' } }, 'suggested')
  expect(btn().text()).toBe('正在处理…')
  expect(btn().attributes('aria-disabled')).toBe('true')
  await btn().trigger('click')
  expect(createAdminRun).not.toHaveBeenCalled()
  expect(rows()).toEqual(base)

  // 点「开启沙箱支持」：只发起一次，参数是登记的模板与厂商名；授权终端弹框随那张卡打开。
  await set({}, 'suggested')
  expect(w.find('[data-testid="admin-dialog"]').exists()).toBe(false)
  await btn().trigger('click')
  await flushPromises()
  expect(createAdminRun).toHaveBeenCalledTimes(1)
  expect(vi.mocked(createAdminRun).mock.calls[0]![0]).toMatchObject({ machineId: 'm1', template: 'sandbox_userns_enable', args: { agent: 'antigravity' } })
  useDecisionsStore().items.push(card())
  await flushPromises()
  expect(w.get('[data-testid="admin-dialog"]').text()).toBe('adm_x')

  // 关闭要先确认：确认前不发起，确认后发起关闭模板；「没起作用」同样先确认。
  for (const state of ['enabled', 'failed'] as const) {
    vi.mocked(createAdminRun).mockClear()
    await set({}, state)
    await btn().trigger('click')
    await flushPromises()
    expect(createAdminRun).not.toHaveBeenCalled()
    expect(document.body.textContent).toContain('关闭 Antigravity 的沙箱支持？')
    ;[...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === '关闭沙箱支持')!.click()
    await flushPromises()
    expect(vi.mocked(createAdminRun).mock.calls.map((c) => [c[0].template, c[0].args])).toEqual([['sandbox_userns_disable', { agent: 'antigravity' }]])
  }

  // 通道用不了：照状态显示但置灰，点了不发起，悬停文字就是对应的词条。
  vi.mocked(createAdminRun).mockClear()
  const cases: [Partial<Machine>, string][] = [
    [{ adminRun: undefined }, '这台电脑上的云鸢需要更新后才能做这件事'],
    [{ adminRun: { available: false, reason: 'extra_auth', templates: [] } }, '这台电脑用指纹、安全密钥或验证码确认管理员操作，远程输入密码用不了'],
    [{ adminRun: { available: true, templates: [tpl('sandbox_userns_disable')] } }, '这台电脑上的云鸢需要更新后才能做这件事'],
    [{ online: false }, '这台电脑现在不在线'],
    [{ adminRunActive: { runId: 'adm_z', template: 'diag_whoami', state: 'running' } }, '这台电脑有一项管理员操作还没处理完'],
  ]
  for (const [over, text] of cases) {
    await set(over, 'suggested')
    expect(btn().text()).toBe('开启沙箱支持')
    expect(btn().attributes('aria-disabled')).toBe('true')
    await btn().trigger('click')
    expect(await tip(true)).toBe(text)
    await tip(false)
    expect(rows()).toEqual(base)
  }
  expect(createAdminRun).not.toHaveBeenCalled()
  // 界面上看不到命令原文与系统层面的词。
  expect(w.text() + document.body.textContent).not.toMatch(/sudo|sysctl|apparmor|sandbox_userns/i)
  w.unmount()
})

// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import type { DecisionAccessAdmin, DecisionView } from '../../wire/events'
import type { Machine } from '../../wire/view'
import AccessDecisionCard from './AccessDecisionCard.vue'

const cancelAdminRun = vi.hoisted(() => vi.fn())
vi.mock('../../api/adminRuns', async (orig) => ({ ...(await orig<object>()), cancelAdminRun }))

// 管理员操作卡：每个状态的胶囊文字中英逐字对得上，命令原文原样展示，各状态下卡内节点结构一致，「拒绝」取消这一项。
const RAW = "/usr/bin/sudo -k -- /bin/sh -euc 'echo \"$1\"' kite-admin 'a b; rm -rf / #'"
const admin = (over: Partial<DecisionAccessAdmin> = {}): DecisionAccessAdmin => ({
  runId: 'adm_x', state: 'requested', kind: 'template', template: 'sandbox_enable', summary: { zh: '为 Antigravity 开启沙箱支持', en: 'Turn on sandbox support for Antigravity' },
  command: 'sandbox_enable --agent antigravity', full: RAW, initiator: { name: '修沙箱' }, initiatorKind: 'agent', timeoutSeconds: 120, opens: 0, ...over,
})
const card = (over: Partial<DecisionAccessAdmin> = {}, status: DecisionView['status'] = 'pending'): DecisionView => ({
  id: 'am_adm_x', kind: 'access', status, question: '', asker: { kind: 'agent', name: '' }, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 1_800_000).toISOString(), machineId: 'm1',
  access: { sub: 'admin', sourceId: 'adm_x', cardStatus: 'pending', origin: { id: 's1', name: '修沙箱', kind: 'session' }, target: { id: 'm1', name: 'lgt-pc', kind: 'machine' }, admin: admin(over) },
} as DecisionView)
const shape = (el: Element): string => `${el.tagName}[${[...el.children].map(shape).join(',')}]`

// 名称、卡片内容、顶层状态、中文胶囊、英文胶囊。
const ROWS: [string, Partial<DecisionAccessAdmin>, DecisionView['status'], string, string][] = [
  ['requested', {}, 'pending', '等你处理', 'Waiting for you'],
  ['awaiting_password', { state: 'awaiting_password' }, 'pending', '正在输入密码', 'Entering password'],
  ['running', { state: 'running' }, 'pending', '正在执行', 'Running'],
  ['running_unreachable', { state: 'running', unreachable: true }, 'pending', '正在执行，电脑暂时连不上', 'Running; the computer is temporarily unreachable'],
  ['succeeded', { state: 'succeeded', exitCode: 0 }, 'answered', '已完成', 'Done'],
  ['failed', { state: 'failed', exitCode: 2 }, 'answered', '没有完成（结束码 2）', "Didn't finish (exit code 2)"],
  ['failed_prepare', { state: 'failed', reason: 'template_unavailable' }, 'answered', '这台电脑现在做不了这件事', "This computer can't do this right now"],
  ['no_prompt', { state: 'failed', reason: 'no_prompt' }, 'answered', '这台电脑没有出现密码提示，没有执行', 'This computer never asked for a password. Nothing ran'],
  ['auth_failed', { state: 'auth_failed' }, 'answered', '没有通过：密码不对，或这个账号没有管理员权限', "Not accepted: wrong password, or this account isn't an administrator"],
  ['timeout_password', { state: 'timeout', phase: 'password' }, 'answered', '等密码超时，没有执行', 'Timed out waiting for the password. Nothing ran'],
  ['timeout_run', { state: 'timeout', phase: 'run', exitConfirmed: true }, 'answered', '执行超时，已让它停下', 'Took too long and was stopped'],
  ['timeout_run_unconfirmed', { state: 'timeout', phase: 'run', exitConfirmed: false }, 'answered', '执行超时，没能确认它已停下', "Took too long; couldn't confirm it stopped"],
  ['cancelled_user', { state: 'cancelled', cancelledBy: 'user' }, 'answered', '你拒绝了', 'You declined'],
  ['cancelled_initiator', { state: 'cancelled', cancelledBy: 'initiator' }, 'answered', '发起方取消了', 'Cancelled by whoever started it'],
  ['machine_offline', { state: 'machine_offline', outcomeKnown: true }, 'answered', '电脑断开了，这次没有执行', 'The computer disconnected. Nothing ran'],
  ['machine_offline_unknown', { state: 'machine_offline', outcomeKnown: false }, 'answered', '电脑断开了，结果不确定', 'The computer disconnected; the result is unknown'],
  ['daemon_restarted', { state: 'daemon_restarted' }, 'answered', '电脑上的云鸢重启了，结果不确定', 'Kite restarted on that computer; the result is unknown'],
  ['expired', { state: 'expired' }, 'expired', '已过期', 'Expired'],
  ['stale', { state: 'stale' }, 'answered', '电脑上的情况变了，请重新发起', 'Things changed on the computer. Start again'],
]

beforeEach(() => { vi.useFakeTimers(); setActivePinia(createPinia()); cancelAdminRun.mockReset().mockResolvedValue({ state: 'cancelled' }) })
afterEach(() => { vi.useRealTimers(); locale.value = 'zh' })

it('管理员操作卡：各状态胶囊逐字、命令原样、结构一致，离线时不能确认，拒绝即取消', async () => {
  const text = (w: ReturnType<typeof mount>, id: string) => w.get(`[data-testid="${id}"]`).text()
  const mounted = ROWS.map(([name, over, status, zh, en]) => ({ name, zh, en, w: mount(AccessDecisionCard, { props: { decision: card(over, status) } }) }))
  const shapes = new Set(mounted.map(({ w }) => shape(w.element)))
  expect(shapes.size).toBe(1)
  for (const { name, zh, w } of mounted) expect(text(w, 'admin-pill'), name).toBe(zh)
  locale.value = 'en'
  await nextTick()
  for (const { name, en, w } of mounted) expect(text(w, 'admin-pill'), name).toBe(en)
  locale.value = 'zh'
  await nextTick()

  // 命令原文一个字不改地显示（展开前节点就在，只是收起）。
  const open = mounted[0]!.w
  expect(open.get('[data-testid="admin-cmd-body"]').attributes('style')).toContain('display: none')
  await open.get('[data-testid="admin-cmd-toggle"]').trigger('click')
  expect(open.get('[data-testid="admin-command"]').element.textContent).toBe('sandbox_enable --agent antigravity')
  expect(open.get('[data-testid="admin-full"]').element.textContent).toBe(RAW)
  expect(text(open, 'admin-summary')).toBe('为 Antigravity 开启沙箱支持')
  expect(text(open, 'admin-by')).toContain('修沙箱')
  expect(text(open, 'admin-valid')).toBe('30 分钟内有效')

  // 终态收起按钮位（节点在、不可见），仍在等的卡有「拒绝」「确认并执行」。
  const buttons = (w: ReturnType<typeof mount>) => w.findAll('.ac-foot button').map((b) => [b.text(), b.classes().includes('am-off')])
  expect(buttons(open)).toEqual([['拒绝', false], ['确认并执行', false]])
  expect(buttons(mounted.find((m) => m.name === 'running')!.w).map((b) => b[1])).toEqual([true, true])
  expect(buttons(mounted.find((m) => m.name === 'succeeded')!.w)).toEqual([['拒绝', true], ['知道了', false]])

  // 电脑不在线：胶囊写「电脑离线」，「确认并执行」置灰。
  useFleetStore().machines = [{ id: 'm1', online: false } as Machine]
  const offline = mount(AccessDecisionCard, { props: { decision: card() } })
  await vi.advanceTimersByTimeAsync(700)
  expect(text(offline, 'admin-pill')).toBe('电脑离线')
  expect(offline.get('[data-testid="admin-run"]').attributes('disabled')).toBeDefined()

  // 「拒绝」直接取消这一项：卡留在原位，胶囊写「你拒绝了」。
  const store = useDecisionsStore()
  store.applyUpdate(card())
  const w = mount(AccessDecisionCard, { props: { decision: store.items.find((x) => x.id === 'am_adm_x')! } })
  await vi.advanceTimersByTimeAsync(700)
  await w.get('[data-testid="access-reject"]').trigger('click')
  await vi.advanceTimersByTimeAsync(10)
  expect(cancelAdminRun).toHaveBeenCalledWith('adm_x')
  await w.setProps({ decision: store.items.find((x) => x.id === 'am_adm_x')! })
  expect(text(w, 'admin-pill')).toBe('你拒绝了')
})

it('「以后都允许」不展开就写明哪台电脑、哪类操作、有效多久；示例请求仍在折叠块里', async () => {
  const command = (scope: string, sub = 'command') => ({
    ...card(), id: scope,
    access: { sub, scope, sourceId: scope, cardStatus: 'pending', action: 'remote_exec', text: 'ls', origin: { id: 'm2', name: 'studio', kind: 'machine' }, target: { id: 'm1', name: 'lgt-pc', kind: 'machine' }, workdir: { recorded: true, value: '/srv' } },
  } as unknown as DecisionView)
  for (const [scope, sub, op] of [['command.daemon_text', 'command', '执行命令'], ['command.mcp_params', 'command', '执行命令'], ['', 'command', '执行命令'], ['attach.route', 'attach', '控制']] as const) {
    const w = mount(AccessDecisionCard, { props: { decision: command(scope, sub) } })
    const text = w.get('[data-testid="access-always-scope"]').text()
    for (const part of ['lgt-pc', op, '长期有效，直到你收回']) expect(text, scope).toContain(part)
    expect(text).not.toMatch(/remote_exec|m1|\{/)
    expect(w.find('[data-testid="access-example"]').exists()).toBe(false)
    await w.get('[data-testid="access-scope-toggle"]').trigger('click')
    expect(w.get('[data-testid="access-example-workdir"]').text()).toContain('/srv')
  }
})

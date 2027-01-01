// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import type { DecisionView, OpsActor, OpsCallView } from '../../wire/events'

// 「等你决定」里的运维确认卡（来源是自动时）：来源行写自动与那次运行，「看这次运行」直达；自动已删除时只写「已删除的自动」，没有链接。
const push = vi.hoisted(() => vi.fn())
vi.mock('vue-router', () => ({ useRouter: () => ({ push }) }))
vi.mock('../../api/ops', async (original) => {
  const real = await original<typeof import('../../api/ops')>()
  return { ...real, opsApi: { ...real.opsApi, confirm: vi.fn(), reject: vi.fn() } }
})
import { OpsApiError, opsApi, opsErrorText } from '../../api/ops'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { dismissToast, useToasts } from '../../composables/useToast'
import { useDecisionsStore } from '../../stores/decisions'
import OpsCallCard from './OpsCallCard.vue'
import { pluginsApi, type PluginView } from '../../api/plugins'

const card = (who: OpsActor): DecisionView => ({
  id: 'mx_1', kind: 'ops_call', status: 'pending', question: '', asker: { kind: 'agent', name: who.name }, createdAt: '2026-12-07T09:00:00Z', expiresAt: '2026-12-08T09:00:00Z',
  opsCall: {
    callId: 'mx_1', serviceId: 'github', serviceName: 'GitHub', tool: 'delete_branches', toolLabel: '删除分支', risk: 'delete', status: 'awaiting_confirmation', kind: 'call', who,
    preview: { summary: { zh: '删除 3 个已合入的远端分支', en: 'Delete 3 merged remote branches' }, lines: [{ zh: 'task/v0.46-ops-spot', en: 'task/v0.46-ops-spot' }], previewHash: 'h1' },
    createdAt: '2026-12-07T09:00:00Z', expiresAt: '2026-12-08T09:00:00Z',
  },
} as unknown as DecisionView)
beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh'; push.mockClear() })

describe('运维确认卡的自动来源', () => {
  it('来源行写自动与那次运行，「看这次运行」跳到那次运行', async () => {
    const w = mount(OpsCallCard, { props: { decision: card({ kind: 'automation', name: '清理旧分支', botId: 'bot_b', runId: 'r9', runAt: '2026-12-07T09:00:00Z' }) } })
    expect(w.find('.dc-asker').text()).toContain('自动「清理旧分支」')
    expect(w.find('[data-testid="ops-call-automation-note"]').exists()).toBe(true)
    await w.find('[data-testid="ops-call-open-run"]').trigger('click')
    expect(push).toHaveBeenCalledExactlyOnceWith({ path: '/automations', query: { automation: 'bot_b', run: 'r9' } })
    // 手机上控制台交给手机应用，自动化页打不开：不给这个去处。
    const wide = window.innerWidth
    installPluginHooks([{ id: 'phone-app', shells: { zhaoye: { render: () => null } } }])
    Object.defineProperty(window, 'innerWidth', { value: 390, configurable: true })
    window.dispatchEvent(new Event('resize'))
    await flushPromises()
    expect(w.find('[data-testid="ops-call-open-run"]').exists()).toBe(false)
    Object.defineProperty(window, 'innerWidth', { value: wide, configurable: true })
    window.dispatchEvent(new Event('resize'))
    installPluginHooks([])
  })

  it('自动已删除：来源行写「已删除的自动」，没有「看这次运行」，卡照常能处理', () => {
    const decision = card({ kind: 'automation', name: '已删除的自动' })
    decision.opsCall!.preview!.deletes = [{ kind: 'dns_record', name: 'www.example.test', detail: { zh: 'A，192.0.2.1', en: 'A, 192.0.2.1' } }]
    const w = mount(OpsCallCard, { props: { decision } })
    expect(w.find('.dc-asker').text()).toBe('已删除的自动')
    expect(w.find('[data-testid="ops-call-open-run"]').exists()).toBe(false)
    expect(w.find('[data-testid="ops-call-approve"]').exists()).toBe(true)
    expect(w.text()).toContain('www.example.test · A，192.0.2.1')
  })
})

it('要你连接账号、选应用权限的卡：前者去那个插件的连接账号，后者逐项选完才能保存，都不走普通答复', async () => {
  const decision = card({ kind: 'agent', name: 'Codex' })
  Object.assign(decision.opsCall!, { kind: 'connect', installId: 'ad_board', serviceName: '看板助手', connectSite: { zh: '云帆', en: 'Sailboard' } })
  const w = mount(OpsCallCard, { props: { decision } })
  expect(w.find('[data-testid="ops-call-connect-body"]').text()).toBe('它想用「看板助手」，要先连接你的云帆账号。这一步由你本人来做，连接一次就好。')
  await w.find('[data-testid="ops-call-connect"]').trigger('click')
  expect(push).toHaveBeenCalledExactlyOnceWith({ path: '/', query: { settings: 'plugins', plugin: 'ad_board', open: 'connect' } })
  // 智能体点名了一把已存的密钥：带过去预选。
  decision.opsCall!.credential = { id: 'vi_1', name: '看板密钥', fit: 'matched' }
  decision.opsCall!.connectMethod = 'token'
  await mount(OpsCallCard, { props: { decision } }).find('[data-testid="ops-call-connect"]').trigger('click')
  expect(push).toHaveBeenLastCalledWith({ path: '/', query: { settings: 'plugins', plugin: 'ad_board', open: 'connect', cred: 'vi_1', method: 'token' } })

  const app = ['conversations', 'action_files'].map((id) => ({ id, name: { zh: id, en: id }, detail: { zh: '', en: '' }, state: 'pending' }))
  const plugin = { installId: 'ad_board', permissions: { tools: [], hosts: [], runOptions: [], app } } as unknown as PluginView
  vi.spyOn(pluginsApi, 'get').mockResolvedValue(plugin)
  const save = vi.spyOn(pluginsApi, 'setPermissions').mockResolvedValue(plugin)
  decision.opsCall!.kind = 'app_permission'
  const p = mount(OpsCallCard, { props: { decision } })
  await flushPromises()
  const go = p.get('[data-testid="app-permission-save"]')
  const pick = (id: string, v: string) => p.get(`[data-testid="app-permission-${id}"] [data-v="${v}"]`).trigger('click')
  expect([p.find('.dc-question').text(), p.findAll('[aria-checked="true"]').length, p.find('[data-testid="ops-call-approve"]').exists()]).toEqual(['「看板助手」想要这些权限', 0, false])
  await pick('conversations', 'allow')
  expect([go.attributes('disabled'), p.get('[data-testid="app-permission-left"]').text()]).toEqual(['', '还有 1 项没选'])
  await pick('action_files', 'deny')
  await go.trigger('click')
  await flushPromises()
  expect(save).toHaveBeenCalledExactlyOnceWith('ad_board', { conversations: 'allow', action_files: 'deny' })
  expect([vi.mocked(opsApi.confirm).mock.calls.length, vi.mocked(opsApi.reject).mock.calls.length]).toEqual([0, 0])
})

describe('运维确认卡同意只点一次', () => {
  const toasts = () => useToasts().items.value.map((x) => x.message)
  const clear = () => { for (const x of [...useToasts().items.value]) dismissToast(x.id) }
  const who: OpsActor = { kind: 'agent', name: 'Codex' }
  const ended = (status: string, code = '', tool = '') => ({ callId: 'mx_1', status, code, tool }) as OpsCallView
  const back = async () => {
    window.dispatchEvent(new Event('blur'))
    window.dispatchEvent(new Event('focus'))
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
  }

  it('只差解锁：原位说明、不弹提示、卡高不变；回到页面用同一份预览自动继续一次', async () => {
    clear()
    const open = vi.spyOn(window, 'open').mockReturnValue(null)
    const forget = vi.spyOn(useDecisionsStore(), 'forget')
    const confirm = vi.mocked(opsApi.confirm)
    confirm.mockReset().mockRejectedValue(new OpsApiError('ops_needs_you', 409, '', null, '', 'sync'))
    const w = mount(OpsCallCard, { props: { decision: card(who) } })
    Object.defineProperty(w.element, 'offsetHeight', { value: 212 })
    await w.get('[data-testid="ops-call-approve"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-testid="ops-call-foot"]').text()).toBe('已同意，还差在密钥保管应用里解锁一次，完成后自动继续')
    expect((w.element as HTMLElement).style.height).toBe('212px')
    expect(w.find('[data-testid="ops-call-approve"]').exists()).toBe(false)
    expect(w.find('[data-testid="ops-call-reject"]').exists()).toBe(true)
    await w.get('[data-testid="ops-call-vault"]').trigger('click')
    expect(open).toHaveBeenCalledOnce()
    window.dispatchEvent(new Event('focus')) // 没离开过页面：不自动提交
    expect(confirm).toHaveBeenCalledTimes(1)
    await back() // 回来但仍未就绪：保持原样，只多提交一次
    expect(confirm).toHaveBeenCalledTimes(2)
    expect(toasts()).toEqual([])
    confirm.mockRejectedValueOnce(new OpsApiError('ops_upstream_rejected', 502, '', ended('failed', 'ops_upstream_rejected')))
    await back()
    expect(confirm.mock.calls.at(-1)).toEqual(['mx_1', 'h1'])
    expect(toasts()).toEqual(['没有执行成功：对方拒绝了这次操作'])
    expect(forget).toHaveBeenCalledWith('mx_1')
    w.unmount()
    open.mockRestore()
    // 改点拒绝就收回同意（没送成也不再提交）；自动继续遇到别的问题同样收回并说明原因。
    clear()
    confirm.mockReset().mockRejectedValue(new OpsApiError('ops_needs_you', 409, '', null, '', 'sync'))
    vi.mocked(opsApi.reject).mockRejectedValueOnce(new Error('offline'))
    const again = mount(OpsCallCard, { props: { decision: card(who) } })
    Object.defineProperty(again.element, 'offsetHeight', { value: 212 })
    const tap = async (id: string) => { await again.get(`[data-testid="ops-call-${id}"]`).trigger('click'); await flushPromises() }
    await tap('approve')
    await tap('reject')
    confirm.mockClear()
    await back()
    expect(confirm).not.toHaveBeenCalled()
    expect(toasts()).toEqual([opsErrorText(new Error('offline'))])
    clear()
    await tap('approve')
    confirm.mockRejectedValueOnce(new OpsApiError('ops_permission_denied', 403))
    await back()
    expect(toasts()).toEqual([opsErrorText(new OpsApiError('ops_permission_denied'))])
    expect(again.find('[data-testid="ops-call-approve"]').exists()).toBe(true)
    expect((again.element as HTMLElement).style.height).toBe('')
    again.unmount()
  })

  it('已有结局的请求按真实结局说，不一律说已处理', async () => {
    for (const [call, said] of [
      [ended('succeeded'), '这项操作已执行成功'],
      [ended('failed', 'mcp_credential_gone'), '没有执行成功：凭据已删除或不能用了，请换一份凭据'],
      [ended('failed', 'mcp_upstream_timeout'), '没有执行成功：对方没有及时回应，请稍后再试'],
      [ended('failed', 'plugin_dependency_unavailable'), '没有执行成功：插件目录里没有能用的版本，还装不了。请到「全部」里看看有没有要用到的插件，或联系提供这个应用的人。'],
      [ended('failed', 'plugin_prefix_taken'), '没有执行成功：这个插件的名称已被占用：可能是你装过的插件或服务在用，也可能是官方插件保留的名称。请先卸载占用它的那一项，或到「全部」里安装官方的那一个。'],
      [ended('failed', 'server_billing_unknown', 'start_server'), '算不准这台服务器开机后的费用，所以没有发起开机。常见原因是按固定带宽计费，或镜像等需要另外付费。请到云厂商控制台启动它，费用以控制台显示为准。'],
      [ended('failed', 'server_billing_unknown', 'create_server'), '这项操作没有执行成功'],
      [ended('unknown', 'connect_outcome_unknown'), '操作可能已经执行，请先核对，再决定要不要重做。'],
      [ended('expired', 'ops_call_expired'), '请求已过期，没有执行'],
      [ended('rejected', 'ops_call_withdrawn'), '请求已撤回。'],
      [ended('rejected'), '请求已被拒绝，没有执行'],
    ] as const) {
      clear()
      vi.mocked(opsApi.confirm).mockReset().mockRejectedValueOnce(new OpsApiError('ops_call_settled', 409, '', call))
      const w = mount(OpsCallCard, { props: { decision: card(who) } })
      await w.get('[data-testid="ops-call-approve"]').trigger('click')
      await flushPromises()
      expect(toasts()).toEqual([said])
      w.unmount()
    }
  })
})

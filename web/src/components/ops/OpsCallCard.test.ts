// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import type { DecisionView, OpsActor } from '../../wire/events'

// 「等你决定」里的运维确认卡（来源是自动化时）：来源行写自动化与那次运行，「看这次运行」直达；自动化已删除时只写「已删除的自动化」，没有链接。
const push = vi.hoisted(() => vi.fn())
vi.mock('vue-router', () => ({ useRouter: () => ({ push }) }))
import OpsCallCard from './OpsCallCard.vue'

const card = (who: OpsActor): DecisionView => ({
  id: 'mx_1', kind: 'ops_call', status: 'pending', question: '', asker: { kind: 'agent', name: who.name }, createdAt: '2026-12-07T09:00:00Z', expiresAt: '2026-12-08T09:00:00Z',
  opsCall: {
    callId: 'mx_1', serviceId: 'github', serviceName: 'GitHub', tool: 'delete_branches', toolLabel: '删除分支', risk: 'delete', status: 'awaiting_confirmation', kind: 'call', who,
    preview: { summary: { zh: '删除 3 个已合入的远端分支', en: 'Delete 3 merged remote branches' }, lines: [{ zh: 'task/v0.46-ops-spot', en: 'task/v0.46-ops-spot' }], previewHash: 'h1' },
    createdAt: '2026-12-07T09:00:00Z', expiresAt: '2026-12-08T09:00:00Z',
  },
} as unknown as DecisionView)
beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh'; push.mockClear() })

describe('运维确认卡的自动化来源', () => {
  it('来源行写自动化与那次运行，「看这次运行」跳到那次运行', async () => {
    const w = mount(OpsCallCard, { props: { decision: card({ kind: 'automation', name: '清理旧分支', botId: 'bot_b', runId: 'r9', runAt: '2026-12-07T09:00:00Z' }) } })
    expect(w.find('.dc-asker').text()).toContain('自动化「清理旧分支」')
    expect(w.find('[data-testid="ops-call-automation-note"]').exists()).toBe(true)
    await w.find('[data-testid="ops-call-open-run"]').trigger('click')
    expect(push).toHaveBeenCalledExactlyOnceWith({ path: '/automations', query: { automation: 'bot_b', run: 'r9' } })
  })

  it('自动化已删除：来源行写「已删除的自动化」，没有「看这次运行」，卡照常能处理', () => {
    const decision = card({ kind: 'automation', name: '已删除的自动化' })
    decision.opsCall!.preview!.deletes = [{ kind: 'dns_record', name: 'www.example.test', detail: { zh: 'A，192.0.2.1', en: 'A, 192.0.2.1' } }]
    const w = mount(OpsCallCard, { props: { decision } })
    expect(w.find('.dc-asker').text()).toBe('已删除的自动化')
    expect(w.find('[data-testid="ops-call-open-run"]').exists()).toBe(false)
    expect(w.find('[data-testid="ops-call-approve"]').exists()).toBe(true)
    expect(w.text()).toContain('www.example.test · A，192.0.2.1')
  })
})

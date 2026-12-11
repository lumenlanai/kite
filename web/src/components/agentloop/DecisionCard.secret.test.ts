// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { useFleetStore } from '../../stores/fleet'
import type { DecisionView } from '../../wire/events'
import DecisionCard from './DecisionCard.vue'

// C1/C2/C3：使用已存的密钥时，问句是「想用你保存的」，来源行显示「代号 · 分路」，
// 用途行标明是智能体自述；说明用 C2 的新说法。
function secretCard(over: Record<string, unknown> = {}): DecisionView {
  return {
    id: 'sr_1', kind: 'secret', status: 'pending', question: 'q',
    asker: { kind: 'session', name: 'Codex' }, createdAt: new Date().toISOString(),
    sessionId: 's_member',
    secret: {
      kind: 'provide', cardStatus: 'pending', name: '部署令牌', purpose: '跑真机测试',
      deliver: true, usesSaved: true,
      source: { sessionId: 's_member', sessionName: 'codex · J3', machine: 'ubuntu' },
    },
    ...over,
  } as DecisionView
}

beforeEach(() => {
  setActivePinia(createPinia())
  // 在线会话来自前端已有的会话列表：成员显示「代号 · 分路」，relay 不加字段。
  const fleet = useFleetStore()
  fleet.sessions = [{ id: 's_member', title: '', workspace: '/w', task: { codename: '牵线', lane: 'J3', role: 'member' } } as never]
})
afterEach(() => { locale.value = 'zh' })

describe('使用已存密钥的确认卡', () => {
  it('问句是 C1、来源是「代号 · 分路」、用途标明智能体自述、说明是 C2', () => {
    const w = mount(DecisionCard, { props: { decision: secretCard() } })
    expect(w.get('.dc-asker').text()).toBe('牵线 · J3')
    expect(w.get('[data-testid="decision-secret-question"]').text()).toBe('「牵线 · J3」想用你保存的「部署令牌」')
    expect(w.get('[data-testid="decision-secret-purpose"]').text()).toBe('智能体说的用途：跑真机测试')
    expect(w.get('[data-testid="decision-secret-note"]').text()).toBe('确认后交给这个对话运行的命令使用，不用重新填写')
    expect(w.text()).not.toContain('Claude Code')
  })

  it('英文下 C1/C3 也不出现内部动作词', () => {
    locale.value = 'en'
    const w = mount(DecisionCard, { props: { decision: secretCard() } })
    expect(w.get('[data-testid="decision-secret-question"]').text()).toBe('“牵线 · J3” wants to use your saved “部署令牌”')
    expect(w.get('[data-testid="decision-secret-purpose"]').text()).toBe('Purpose given by the agent: 跑真机测试')
  })

  it('离线时回落到请求里的会话名', () => {
    useFleetStore().sessions = []
    const w = mount(DecisionCard, { props: { decision: secretCard() } })
    expect(w.get('.dc-asker').text()).toBe('codex · J3')
  })
})

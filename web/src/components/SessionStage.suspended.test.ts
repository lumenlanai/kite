// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { useFleetStore } from '../stores/fleet'
import { fixtureAgent, fixtureMachine } from '../test/fleetFixture'
import type { AgentInfo, Session } from '../wire/view'
import SessionStage from './SessionStage.vue'

const TerminalStub = { name: 'TerminalView', template: '<div />', setup: (_: unknown, { expose }: { expose: (o: object) => void }) => expose({ refit: () => {}, focus: () => {} }) }
const STUBS = { TerminalView: TerminalStub, AttachPip: true, TermInputRecovery: true, DeliveryNotice: true, LoginHelpDialog: true, PopupMenu: true }

beforeEach(() => {
  setActivePinia(createPinia())
  vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
})
afterEach(() => vi.restoreAllMocks())

const NOTE = '[data-testid="session-suspend-banner"] .note'

// 挂起中的会话：智能体那一行来自 daemon 真实投影夹具，变体在副本上改。
function suspended(agent: string, change: (row: AgentInfo) => void = () => {}, over: object = {}) {
  const machine = fixtureMachine()
  const row = fixtureAgent(machine, agent)
  change(row)
  useFleetStore().machines = [machine]
  const session = { id: 's1', machineId: 'm1', agent: row.name, vendor: row.vendor, kind: 'agent', tui: true, running: false, suspendedAt: '2026-12-10T00:00:00Z', ...over } as unknown as Session
  return mount(SessionStage, { props: { session }, global: { stubs: STUBS } })
}

it('C18 恢复提示只在后台明确说「恢复后接不上上下文」时出现：false 提示；true、缺失都不提示', () => {
  expect(suspended('claude').find(NOTE).text()).toContain('恢复后可能接不上之前的上下文')
  expect(suspended('codex').find(NOTE).exists()).toBe(false)
  expect(suspended('claude', (r) => { delete r.caps!.resumeKeepsContext }).find(NOTE).exists()).toBe(false)
})

it('C18 移除会话的文案看会话本身：智能体会话是归档文案；shell 无归档；没有智能体身份用中性文案；PTY 智能体不在任何名单里也是归档', async () => {
  const copy = async (agent: string, over: object = {}) => {
    const w = suspended(agent, () => {}, over)
    await w.get('[data-testid="session-delete-action"]').trigger('click')
    // 确认框是 fixed 遮罩，挂在 body 下、不在会话页骨架（.conv-body 尺寸容器）里，按视口定位。
    const box = document.body.querySelector<HTMLElement>('[data-testid="session-delete-confirm"]')!
    expect(box.parentElement).toBe(document.body)
    expect(w.element.contains(box)).toBe(false)
    const got = [box.querySelector('.ttl')!.textContent!.trim(), box.querySelector('.desc')!.textContent!.trim().slice(0, 7), box.querySelector('[data-testid="session-delete-ok"]')!.classList.contains('primary')]
    w.unmount()
    return got
  }
  expect(await copy('qwen-code')).toEqual(['从列表移除该对话？', '移除后将不能再', true])
  expect(await copy('codex', { kind: 'shell', vendor: '' })).toEqual(['移除该对话？', '将从列表移除这', false])
  expect(await copy('codex', { vendor: '' })).toEqual(['移除该对话？', '这会从列表移除', false])
})

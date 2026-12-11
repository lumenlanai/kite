// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../../api/ws'
import { useFleetStore } from '../../stores/fleet'
import { useUiModeStore } from '../../stores/uiMode'
import { fixtureAgent, fixtureLegacyMachine, fixtureMachine } from '../../test/fleetFixture'
import type { AgentInfo, Session } from '../../wire/view'
import CompanionTaskPanel from './CompanionTaskPanel.vue'

afterEach(() => vi.restoreAllMocks())

// 对话页挂不挂只看后台上报的能力：每个变体都是 daemon 真实投影夹具里 claude 那一行的副本。
function chatShown(change: (row: AgentInfo) => void, online = true, make = fixtureMachine): boolean {
  setActivePinia(createPinia())
  vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
  useUiModeStore().mode = 'easy'
  const machine = make({ online })
  const row = fixtureAgent(machine, 'claude')
  change(row)
  const session = { id: 's1', machineId: 'm1', agent: row.name, vendor: row.vendor, workspace: '/w', kind: 'agent', tui: true, running: true, startedAt: '2026-12-10T00:00:00Z', updatedAt: '2026-12-10T00:00:00Z', task: { id: 'tk_1', role: 'main', codename: 'KD', lane: 's1' } } as unknown as Session
  const fleet = useFleetStore()
  fleet.machines = [machine]
  fleet.sessions = [session]
  const w = mount(CompanionTaskPanel, { props: { groupKey: 'task:tk_1', sessionId: 's1' }, global: { stubs: { CompanionHead: true, SessionAside: true, ChatPane: true, SessionStage: true } } })
  return w.find('chat-pane-stub').exists()
}

it('C18 对话页只看后台声明的对话能力：声明了就挂；没声明、没有对话信息、电脑离线都不挂；没有终端的挂；换成任意名字结果不变', () => {
  expect(chatShown(() => {})).toBe(true)
  expect(chatShown((r) => { delete r.conversation!.features })).toBe(false)
  expect(chatShown((r) => { delete r.conversation })).toBe(false)
  expect(chatShown(() => {}, false)).toBe(false)
  expect(chatShown((r) => { r.terminal = false; delete r.conversation!.features })).toBe(true)
  expect(chatShown((r) => { r.name = r.vendor = 'zz-random' })).toBe(true)
  // 旧版 daemon 自己不报，对话页那一位由 relay 入库时补：网页照常挂载。
  expect(chatShown(() => {}, true, fixtureLegacyMachine)).toBe(true)
})

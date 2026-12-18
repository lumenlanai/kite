// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installFakeLayout } from '../../test/fakeLayout'
import { locale } from '../../i18n'
import { loadSessionChanges } from '../../api/chatData'
import { convKey, useConvStore } from '../../stores/conv'
import type { ConvItem } from '../../wire/events'
import type { Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'

// 变更小条：同一个「轮次边界」只取一次；在途时边界又变了，等在途那次回来后补取一次，不叠发。
const held = vi.hoisted(() => ({ on: false, gates: [] as (() => void)[] }))
vi.mock('../../api/chatData', async (orig) => ({
  ...(await orig<typeof import('../../api/chatData')>()),
  loadSessionChanges: vi.fn(() => held.on ? new Promise((resolve) => held.gates.push(() => resolve({ state: 'unavailable' }))) : Promise.resolve({ state: 'unavailable' })),
}))
vi.mock('../../api/convApi', async (orig) => ({
  ...(await orig<typeof import('../../api/convApi')>()),
  listMessages: async () => ({ items: [], pendingDeliveryCount: 0 }),
  getDraft: async () => ({ text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: '' }),
  putDraft: async (_s: string, d: { text: string }) => ({ text: d.text, rev: 1, deliveryId: '', clientId: '', updatedAt: '' }),
}))

const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const session = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session
const turn = (n: number, state: 'done' | 'running' = 'done'): ConvItem => ({ id: `t${n}`, seq: n * 2, kind: 'turn', state, startedAt: n * 1000, ...(state === 'done' ? { endedAt: n * 1000 + 500 } : {}) })
let layout: ReturnType<typeof installFakeLayout>
let pane: VueWrapper | undefined

beforeEach(() => {
  layout = installFakeLayout({ height: 600, width: 1280, gutterWidth: 200, rowHeight: () => 40 })
  setActivePinia(createPinia())
  locale.value = 'zh'
  held.on = false
  held.gates.length = 0
  vi.mocked(loadSessionChanges).mockClear()
})
afterEach(() => {
  pane?.unmount()
  pane = undefined
  layout.restore()
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

it('打开会话时变更小条只取一次，往前翻页不重取，轮结束补取一次', async () => {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  const key = convKey('s1', 'live')
  conv.entries[key] = {
    items: [turn(3)], epoch: 'e1', rev: 1, lastSeq: 6, live: null, olderSeq: 4,
    support: { vendor: 'claude-code', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
  // 对话仓的条目表是浅响应式：改条目要换整个对象（与仓里 patch 的写法一致）。
  const put = (change: Partial<(typeof conv.entries)[string]>) => { conv.entries[key] = { ...conv.entries[key]!, ...change } }
  pane = mount(ChatPane, { props: { session }, global: { stubs: STUBS }, attachTo: document.body })
  await flushPromises()
  expect(loadSessionChanges).toHaveBeenCalledTimes(1)

  // 快照又到一份，随后往前翻两页补进更早的轮：边界没变，不重取。
  put({ rev: 2, items: [turn(2), turn(3)] })
  await flushPromises()
  put({ items: [turn(1), turn(2), turn(3)] })
  await flushPromises()
  expect(loadSessionChanges).toHaveBeenCalledTimes(1)

  // 新一轮开始：取一次；这次还在途时那一轮就结束了：只记一笔，在途那次回来后补取一次。
  held.on = true
  put({ items: [turn(1), turn(2), turn(3), turn(4, 'running')] })
  await flushPromises()
  expect(loadSessionChanges).toHaveBeenCalledTimes(2)
  put({ items: [turn(1), turn(2), turn(3), turn(4)] })
  await flushPromises()
  expect(loadSessionChanges).toHaveBeenCalledTimes(2)
  held.gates.shift()!()
  await flushPromises()
  expect(loadSessionChanges).toHaveBeenCalledTimes(3)
  held.gates.shift()!()
  await flushPromises()
  expect(loadSessionChanges).toHaveBeenCalledTimes(3)
})

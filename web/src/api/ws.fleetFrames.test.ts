import { afterEach, expect, it, vi } from 'vitest'
import { createPinia } from 'pinia'
import { useAgentWorkStore } from '../stores/agentWork'
import { convKey, useConvStore } from '../stores/conv'
import { useFleetStore } from '../stores/fleet'
import fixture from '../test/fixtures/fleetFrames.relay.json'
import type { Frame } from '../wire/events'
import type { FleetSnapshot } from '../wire/view'
import { listCompanionTasks } from './tasks'
import { KiteSocket } from './ws'

vi.mock('./tasks', async (orig) => ({ ...(await orig<object>()), listCompanionTasks: vi.fn(async () => Object.assign([], { endedNext: '' })) }))

function client() {
  const pinia = createPinia()
  const socket = new KiteSocket() as unknown as { pinia: typeof pinia; dispatch: (raw: string) => void }
  socket.pinia = pinia
  return {
    pinia,
    fleet: useFleetStore(pinia),
    dispatch: (frame: Frame) => socket.dispatch(JSON.stringify(frame)),
  }
}
const hidden = (v: boolean) => {
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => v })
  document.dispatchEvent(new Event('visibilitychange'))
}
afterEach(() => {
  hidden(false)
  vi.useRealTimers()
  vi.mocked(listCompanionTasks).mockClear()
})

it('增量帧与静态拆分应用后与全量快照显示一致', () => {
  const split = client()
  const legacy = client()
  for (const frame of fixture.split as unknown as Frame[]) split.dispatch(frame)
  const full = fixture.legacy as unknown as Frame & { payload: FleetSnapshot }
  legacy.dispatch(full)
  expect(split.fleet.machines).toEqual(legacy.fleet.machines)
  expect(split.fleet.sessions).toEqual(legacy.fleet.sessions)
  expect(split.fleet.snapshotSeq).toBe(3)
  expect(legacy.fleet.snapshotSeq).toBe(1)

  const fallback = structuredClone(full)
  delete fallback.payload.machines[0]!.supportedAgents
  split.dispatch(fallback)
  expect(split.fleet.machines).toEqual(fallback.payload.machines)
})

it('心跳增量帧与无变化帧不触发行动记录重读，快照帧与回前台补拉照常', async () => {
  vi.useFakeTimers()
  const c = client()
  const release = useAgentWorkStore(c.pinia).trackRecords()
  const [agents, snapshot, delta] = fixture.split as unknown as Frame[]
  for (const frame of [agents!, snapshot!, delta!]) c.dispatch(frame)
  await vi.advanceTimersByTimeAsync(10_000)
  expect(listCompanionTasks).toHaveBeenCalledTimes(1)
  for (let n = 0; n < 30; n++) {
    const beat = structuredClone(delta!) as Frame & { payload: { machines: { lastSeen: string }[] } }
    beat.payload.machines[0]!.lastSeen = new Date(Date.now() + n * 1000).toISOString()
    c.dispatch(beat)
    c.dispatch({ type: 'fleet.same', payload: {} } as unknown as Frame)
    await vi.advanceTimersByTimeAsync(20_000)
  }
  expect(listCompanionTasks).toHaveBeenCalledTimes(1)
  const changed = structuredClone(snapshot!) as Frame & { payload: FleetSnapshot }
  changed.payload.sessions = changed.payload.sessions.slice(1)
  c.dispatch(changed)
  await vi.advanceTimersByTimeAsync(10_000)
  expect(listCompanionTasks).toHaveBeenCalledTimes(2)
  hidden(true)
  c.dispatch(snapshot!)
  await vi.advanceTimersByTimeAsync(10_000)
  expect(listCompanionTasks).toHaveBeenCalledTimes(2)
  hidden(false)
  await vi.advanceTimersByTimeAsync(10_000)
  expect(listCompanionTasks).toHaveBeenCalledTimes(3)
  release()
})

it('回包先于机群快照到达时，对话内容仍在对话仓里', async () => {
  vi.useFakeTimers()
  const c = client()
  const conv = useConvStore(c.pinia)
  const asked: string[] = []
  conv.setTransport({ watch: () => {}, requestSnapshot: (_sid, requestId) => void asked.push(requestId) })
  conv.watch('s1')
  conv.ensureLoaded('s1')
  await vi.advanceTimersByTimeAsync(10)
  expect(asked).toHaveLength(1)
  const reply = { type: 'conv.snapshot', payload: { requestId: asked[0], sessionId: 's1', epoch: 'e1', rev: 1, lastSeq: 1, support: { vendor: 'claude', version: '1', supported: true }, items: [{ id: 'i1', seq: 1, kind: 'text', text: '先到的回包' }], compacting: null } }
  c.dispatch(reply as unknown as Frame)
  for (const frame of fixture.split as unknown as Frame[]) c.dispatch(frame)
  await vi.advanceTimersByTimeAsync(10)
  expect(conv.entries[convKey('s1', 'live')]!.items.map((x) => x.text)).toEqual(['先到的回包'])
})

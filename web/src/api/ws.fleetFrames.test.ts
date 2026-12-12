import { expect, it } from 'vitest'
import { createPinia } from 'pinia'
import { useFleetStore } from '../stores/fleet'
import fixture from '../test/fixtures/fleetFrames.relay.json'
import type { Frame } from '../wire/events'
import type { FleetSnapshot } from '../wire/view'
import { KiteSocket } from './ws'

it('增量帧与静态拆分应用后与全量快照显示一致', () => {
  function client() {
    const pinia = createPinia()
    const socket = new KiteSocket() as unknown as { pinia: typeof pinia; dispatch: (raw: string) => void }
    socket.pinia = pinia
    return {
      fleet: useFleetStore(pinia),
      dispatch: (frame: Frame) => socket.dispatch(JSON.stringify(frame)),
    }
  }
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

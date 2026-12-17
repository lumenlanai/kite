import { describe, expect, it } from 'vitest'
import { machineUpdateBadge, machineUpdateNote } from './machineUpgrade'
import type { Machine } from '../wire/view'

// 冻结期（自动更新已暂停）的设备卡：只能本人手动升级，入口与徽标由 machineUpdateBadge 决定。
const frozen = (over: Partial<Machine> = {}) => ({ updateState: 'busy', updateHeld: true, upgradePendingTarget: 'v0.29.5', owned: true, online: true, ...over }) as Machine

describe('冻结期的更新徽标', () => {
  it('在线且归自己时按忙闲给出安装入口，未知状态无入口', () => {
    for (const state of ['ready', 'busy', 'idle'] as const) {
      const b = machineUpdateBadge(frozen({ updateState: state }))
      expect(b).toMatchObject({ kind: 'held', label: '有新版本', open: state === 'busy' ? 'when_idle' : 'now' })
    }
    expect(machineUpdateBadge(frozen({ updateState: 'unavailable', updateUnavailable: 'activity_unknown' }))).toMatchObject({ kind: 'held', open: null })
    expect(machineUpdateBadge(frozen({ updateState: 'unavailable', updateUnavailable: 'offline', online: false }))).toBeNull()
    expect(machineUpdateNote(frozen({ updateState: 'unavailable', updateUnavailable: 'offline' }))).toBeNull()
    expect(machineUpdateBadge(frozen({ updateState: 'scheduled' }))).toMatchObject({ kind: 'scheduled', open: 'cancel' })
    expect(machineUpdateBadge(frozen({ online: false }))).toMatchObject({ kind: 'held', open: null })
    expect(machineUpdateBadge(frozen({ owned: false }))).toMatchObject({ kind: 'held', open: null })
    expect(machineUpdateBadge(frozen({ updateState: 'ready', upgradePendingTarget: undefined }))).toBeNull()
  })

  it('对话情况的那句不再说「会自动更新」；没暂停时仍是原来的说法', () => {
    const held = machineUpdateNote(frozen({ upgradeBlockersKnown: true, upgradeWaitingSessions: 2 }))
    expect(held).toEqual({ key: 'dev.update.held.busy', params: { n: 2 } })
    expect(machineUpdateNote(frozen({ updateHeld: false, upgradeBlockersKnown: true, upgradeWaitingSessions: 2 }))?.key).toBe('dev.update.busy')
    expect(machineUpdateBadge(frozen({ updateHeld: false }))?.kind).toBe('busy')
    const schedule = { updateState: 'scheduled', updateScheduledUntil: '2026-12-17T10:00:00Z' } as const
    const turn = { scope: 'scheduled', code: 'turn', sessionId: 's1' } as const
    const stability = { scope: 'scheduled', code: 'stability' } as const
    expect(machineUpdateNote(frozen({ ...schedule, updateWaitingFor: [
      turn, turn, { ...turn, sessionId: 's2' }, { ...turn, scope: 'activity', sessionId: 's3' }, stability,
    ] }))).toMatchObject({ key: 'dev.update.scheduled.waiting', params: { n: 2 } })
    expect(machineUpdateNote(frozen({ ...schedule, updateWaitingFor: [stability] }))?.key).toBe('dev.update.scheduled')
    expect(machineUpdateNote(frozen({ updateWindowUntil: '2026-12-17T10:00:00Z' }))?.key).toBe('dev.update.window')
  })
})

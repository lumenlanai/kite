// 电脑更新的 dev 夹具（只在 DEV && config.mock 下动态引入，生产构建里没有它）。
// 场景由 ?mockUpdate= 选，见 api/config.ts。确认之后夹具把机群里那台电脑的更新状态一并改掉，和真实一样。
import { config } from './config'
import { t } from '../i18n'
import { useFleetStore } from '../stores/fleet'
import type { MachineUpdateMode, MachineUpdateOutcome, MachineUpdatePreview, MachineUpdateSessionRow } from './machineUpdate'
import { MachineUpdateError } from './machineUpdate'

const scene = config.updateMock
const wait = (ms: number) => new Promise((r) => setTimeout(r, ms))
let staleOnce = scene === 'stale'

// i18n-allow-block: dev-only sample data; real content comes from the relay.
const LONG_TITLE = '一个名字特别特别长的对话，用来看单行省略和悬停提示是不是正常工作，名字还要再长一点'

function rows(machineId: string): MachineUpdateSessionRow[] {
  const fleet = useFleetStore()
  if (scene === 'many') {
    return Array.from({ length: 20 }, (_, i) => ({
      sessionId: `s_upd_${i}`,
      title: i === 2 ? LONG_TITLE : `整理第 ${i + 1} 个模块的登录回调`,
      agent: i % 4 === 0 ? 'codex' : 'claude',
      activity: i % 5 === 0 ? 'working' : 'idle',
      ...(i % 5 === 0 ? { workingReason: 'turn' as const } : {}),
      afterUpdate: i % 6 === 3 ? 'not_resumed' : 'auto_resume',
      ...(i % 6 === 3 ? { notResumedReason: 'shell' as const } : {}),
    }))
  }
  // 自动更新已暂停（?mockUpdate=held）：PC-B 上有两个对话正在工作，对应设备卡与弹框里「不会自动更新」那一句。
  if (scene === 'held') {
    return [
      { sessionId: 's_held_1', title: '修登录页', agent: 'claude', activity: 'working', workingReason: 'turn', afterUpdate: 'auto_resume' },
      { sessionId: 's_held_2', title: LONG_TITLE, agent: 'codex', activity: 'working', workingReason: 'turn', afterUpdate: 'auto_resume' },
    ]
  }
  return fleet.sessionsOf(machineId, null).filter((s) => s.running).map((s, i) => {
    const working = scene !== 'idle' && i === 0
    const shell = s.kind === 'shell'
    return {
      sessionId: s.id,
      title: s.title || s.id,
      agent: s.agent,
      activity: working ? 'working' : 'idle',
      ...(working ? { workingReason: 'turn' as const } : {}),
      afterUpdate: shell ? 'not_resumed' : 'auto_resume',
      ...(shell ? { notResumedReason: 'shell' as const } : {}),
    }
  })
}
// i18n-allow-block-end

export async function mockPreviewUpdate(id: string, mode: MachineUpdateMode): Promise<MachineUpdatePreview> {
  await wait(220)
  if (scene === 'down') throw new MachineUpdateError('', 500, t('dev.update.err.generic'))
  const m = useFleetStore().machines.find((x) => x.id === id)
  if (!m) throw new MachineUpdateError('not_found', 404, t('dev.update.err.notOwner'))
  return {
    mode,
    state: m.updateState,
    waitingSince: m.updateWaitingSince,
    windowUntil: m.updateWindowUntil,
    machine: { id, name: m.displayName || m.hostname || id, currentVersion: m.daemonVersion, targetVersion: m.upgradePendingTarget ?? 'v0.26.11' },
    sessions: mode === 'cancel' || mode === 'skip' ? [] : rows(id),
    activeRemoteCommands: [],
    expiresAt: new Date(Date.now() + 5 * 60_000).toISOString(),
    confirmationToken: `mock-update-${mode}-${Math.random().toString(36).slice(2)}`,
  }
}

export async function mockConfirmUpdate(id: string, token: string): Promise<MachineUpdateOutcome> {
  await wait(260)
  if (!token.startsWith('mock-update-')) return { kind: 'stale' }
  if (staleOnce) {
    staleOnce = false
    return { kind: 'stale' }
  }
  const m = useFleetStore().machines.find((x) => x.id === id)
  if (!m) throw new MachineUpdateError('not_found', 404, t('dev.update.err.notOwner'))
  const now = new Date().toISOString()
  const mode = token.split('-')[2]
  if (mode === 'skip') {
    if (m.updateState !== 'window') return { kind: 'stale' }
    m.updateState = 'busy'
    m.updateStateSince = now
    m.updateWindowUntil = undefined
    return { kind: 'skipped' }
  }
  if (mode === 'cancel') {
    m.updateState = 'busy'
    m.updateStateSince = now
    m.updateScheduledUntil = undefined
    return { kind: 'cancelled' }
  }
  if (mode === 'when_idle') {
    const until = new Date(Date.now() + 24 * 3600_000).toISOString()
    m.updateState = 'scheduled'
    m.updateStateSince = now
    m.updateScheduledUntil = until
    return { kind: 'scheduled', until }
  }
  m.updateState = 'installing'
  m.updateStateSince = now
  return { kind: 'started' }
}

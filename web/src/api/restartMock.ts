// 行动「设备」页签与重启接入程序的 dev 夹具（只在 DEV && config.mock 下动态引入，生产构建里没有它）。
// ?mockRestart=many：预览里有 30 个会话（含一个超长名称）；manual：所有电脑都只能在本机重启；stale：确认时预览已过期；slow：重启后一直连不上；
// syncing：刚连上、还在核对上次重启结果（只能在本机重启）；rejected：这台电脑拒绝了这次重启；pending：已安排好「等会话停下来再重启」；empty：这场行动没用到任何电脑；down：读不到。
// 确认之后夹具会让机群里那台电脑先掉线、再带着新的启动时间回来，和真实的重启一样。
import { config } from './config'
import { t } from '../i18n'
import { useFleetStore } from '../stores/fleet'
import restartCommands from '../../shared/machine-restart-commands.json'
import type { ActionDevice } from './actionDevices'
import type { MachineRestartConfirmation, MachineRestartDispatch, MachineRestartPlan } from './machine'

const scene = config.restartMock
const wait = (ms: number) => new Promise((r) => setTimeout(r, ms))

// i18n-allow-block: dev-only sample data; real content comes from the relay.
const HOST_ACTION = { id: 'tk_mock_host', codename: '合流' }
// 同一个会话在「设备」页签和重启弹框里叫同一个名字。
const demoTitle = (s: { id: string; title?: string }) => s.title ?? (s.id === 's_demo' ? '修登录页的回调地址' : '')

export async function mockListActionDevices(_actionId: string): Promise<{ actionId: string; devices: ActionDevice[] }> {
  await wait(160)
  if (scene === 'down') throw new Error(t('devTab.loadFailed'))
  const fleet = useFleetStore()
  const devices = scene === 'empty' ? [] : fleet.machines.map((m): ActionDevice => ({
    id: m.id,
    displayName: m.displayName,
    hostname: m.hostname,
    os: m.os,
    online: m.online,
    connectedAt: m.connectedAt,
    offlineSince: m.offlineSince,
    lastSeen: m.lastSeen,
    daemonVersion: m.daemonVersion,
    daemonStartedAt: m.daemonStartedAt,
    agents: m.agents,
    sessions: fleet.sessions.filter((s) => s.machineId === m.id).map((s) => ({ id: s.id, title: demoTitle(s), agent: s.agent, role: s.id === 's_demo' ? 'main' : 'member' })),
  }))
  return { actionId: _actionId, devices }
}

export async function mockPreviewRestart(id: string, mode: MachineRestartConfirmation['mode'] = 'now'): Promise<MachineRestartPlan> {
  await wait(220)
  const fleet = useFleetStore()
  const m = fleet.machines.find((x) => x.id === id)
  if (!m) throw new Error(t('restart.loadFailed'))
  const steps = restartCommands.filter((c) => c.os === m.os || !['linux', 'darwin', 'windows'].includes(m.os ?? ''))
  const base = { machineId: id, mode, idleSessionsDisconnect: true as const, remoteCommandsDisconnect: true as const, activeRemoteCommands: [], manualSteps: steps, sessions: [], hostedActions: [] }
  if (!m.online) return { ...base, method: 'manual', reason: 'machine_offline' }
  if (scene === 'manual') return { ...base, method: 'manual', reason: 'restart_plan_unsupported' }
  if (scene === 'syncing') return { ...base, method: 'manual', reason: 'restart_audit_unavailable' }
  const running = fleet.sessions.filter((s) => s.machineId === id && s.running)
  if (scene === 'many') {
    const sessions = Array.from({ length: 30 }, (_, i) => ({
      id: `s_many_${i}`,
      title: i === 2 ? '一个名字特别特别长的会话，用来看单行省略和悬停提示是不是正常工作'.repeat(2) : `整理第 ${i + 1} 个模块的登录回调`,
      agent: i % 4 === 0 ? 'codex' : 'claude',
      resumable: i % 3 === 0,
    }))
    return { ...base, method: 'daemon', sessions, hostedActions: [HOST_ACTION], activeRemoteCommands: [{ id: 'rc_1', summary: '同步 staging 配置', startedAt: new Date(Date.now() - 4 * 60_000).toISOString() }, { id: 'rc_2', summary: '跑一遍部署前检查', startedAt: new Date(Date.now() - 90_000).toISOString() }], planToken: `mock-plan-${Math.random().toString(36).slice(2)}`, expiresAt: new Date(Date.now() + 5 * 60_000).toISOString() }
  }
  return {
    ...base,
    method: 'daemon',
    sessions: running.map((s) => ({
      id: s.id,
      title: demoTitle(s),
      agent: s.agent,
      resumable: s.agent === 'claude',
      ...(s.id === 's_demo' ? { action: HOST_ACTION } : {}),
    })),
    hostedActions: running.some((s) => s.id === 's_demo') ? [HOST_ACTION] : [],
    ...(scene === 'pending' ? { pendingRestartId: 'ab'.repeat(32) } : {}),
    planToken: `mock-plan-${Math.random().toString(36).slice(2)}`,
    expiresAt: new Date(Date.now() + 5 * 60_000).toISOString(),
  }
}
// i18n-allow-block-end

const runs = new Map<string, { status: 'dispatched' | 'draining' | 'exiting'; machineId: string }>()
const hex = () => Array.from({ length: 64 }, () => Math.floor(Math.random() * 16).toString(16)).join('')

export async function mockConfirmRestart(id: string, c: MachineRestartConfirmation): Promise<MachineRestartDispatch> {
  await wait(260)
  if (scene === 'stale' && c.mode !== 'cancel') throw new Error(t('fleet.restart.planChanged'))
  const requestId = hex()
  if (c.mode === 'cancel') return { machineId: id, requestId, mode: 'cancel', status: 'dispatched', dispatched: true }
  const fleet = useFleetStore()
  const m = fleet.machines.find((x) => x.id === id)
  runs.set(requestId, { status: 'dispatched', machineId: id })
  if (scene === 'rejected') return { machineId: id, requestId, mode: c.mode, status: 'dispatched', dispatched: true }
  const restart = async () => {
    const run = runs.get(requestId)
    if (run) run.status = 'exiting'
    await wait(700)
    if (!m) return
    m.online = false
    m.offlineSince = new Date().toISOString()
    if (scene === 'slow') return
    await wait(1800)
    m.online = true
    m.offlineSince = undefined
    m.connectedAt = new Date().toISOString()
    m.daemonStartedAt = new Date().toISOString()
  }
  if (c.mode === 'drain') {
    const run = runs.get(requestId)
    if (run) run.status = 'draining'
    void wait(2500).then(restart)
  } else {
    void restart()
  }
  return { machineId: id, requestId, mode: c.mode, status: 'dispatched', dispatched: true }
}

export async function mockRestartResult(id: string, requestId: string) {
  const run = runs.get(requestId)
  // 真实的结果接口只回 status / at / code / startedAt。
  if (scene === 'rejected') return { machineId: id, requestId, status: 'rejected', events: [{ status: 'rejected', at: new Date().toISOString(), code: 'restart_busy', startedAt: '' }] }
  return { machineId: id, requestId, status: run?.status ?? 'dispatched', events: [] as Array<{ status: string; at: string; code: string; startedAt: string }> }
}

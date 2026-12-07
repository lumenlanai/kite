// 重启接入程序之后「这台电脑回来没有」的前端记录。
//
// 服务端只回「已下发」；有没有真正重启、有没有重新连上，要看这台电脑自己：
// 重启后它会带着新的启动时间重新连上（daemonStartedAt 变了）。设备页与行动「设备」页签读同一份，
// 所以确认之后无论用户停在哪一页，机器行都显示同样的进度。
import { defineStore } from 'pinia'
import { onScopeDispose, ref, watch } from 'vue'
import { useFleetStore } from './fleet'
import { confirmMachineRestart, getMachineRestartResult, previewMachineRestart, type MachineRestartDispatch } from '../api/machine'

/** 确认后多久还没连上，就改成告诉用户去这台电脑上看。 */
const RESTART_RECONNECT_MS = 120_000
const POLL_MS = 3_000

export type RestartPhase = 'restarting' | 'draining' | 'back' | 'timeout' | 'failed' | 'unconfirmed'

export interface RestartRun {
  machineId: string
  phase: RestartPhase
  mode: 'now' | 'drain'
  requestId: string
  /** 确认那一刻这台电脑的启动时间；之后读到不同的启动时间才算重新连上。 */
  baselineStartedAt?: string
  /** 老版本不报启动时间时，只能看它掉线又回来。 */
  wentOffline: boolean
  backVersion?: string
  backStartedAt?: string
  /** 这台电脑拒绝这次重启时给的原因码；界面按码说用户话，没见过的码走通用说法。 */
  failCode?: string
}

const WAITING: readonly RestartPhase[] = ['restarting', 'draining', 'timeout']

export const useMachineRestartStore = defineStore('machineRestart', () => {
  const fleet = useFleetStore()
  const runs = ref<Record<string, RestartRun>>({})
  const timers = new Map<string, { deadline?: ReturnType<typeof setTimeout>; poll?: ReturnType<typeof setInterval> }>()

  function slot(id: string) {
    let s = timers.get(id)
    if (!s) timers.set(id, (s = {}))
    return s
  }
  function stopTimers(id: string) {
    const s = timers.get(id)
    if (!s) return
    clearTimeout(s.deadline)
    clearInterval(s.poll)
    timers.delete(id)
  }
  function patch(id: string, p: Partial<RestartRun>) {
    const cur = runs.value[id]
    if (cur) runs.value = { ...runs.value, [id]: { ...cur, ...p } }
  }
  function drop(id: string) {
    stopTimers(id)
    const { [id]: _gone, ...rest } = runs.value
    runs.value = rest
  }

  function armDeadline(id: string) {
    const s = slot(id)
    clearTimeout(s.deadline)
    s.deadline = setTimeout(() => {
      const r = runs.value[id]
      if (r && (r.phase === 'restarting')) {
        patch(id, { phase: 'timeout' })
        clearInterval(timers.get(id)?.poll)
      }
    }, RESTART_RECONNECT_MS)
  }

  async function pollResult(id: string) {
    const r = runs.value[id]
    if (!r || (r.phase !== 'restarting' && r.phase !== 'draining')) return
    try {
      const out = await getMachineRestartResult(id, r.requestId)
      const cur = runs.value[id]
      if (!cur || cur.requestId !== r.requestId) return
      if (out.status === 'rejected') {
        patch(id, { phase: 'failed', failCode: out.events?.find((e) => e.status === 'rejected')?.code || undefined })
        stopTimers(id)
      } else if (out.status === 'canceled') {
        drop(id)
      } else if (out.status === 'draining' && cur.phase !== 'draining' && cur.mode === 'drain') {
        patch(id, { phase: 'draining' })
      } else if (out.status === 'exiting' && cur.phase === 'draining') {
        patch(id, { phase: 'restarting' })
        armDeadline(id)
      }
    } catch {
      // 查不到进度不算失败：是否回来最终看这台电脑自己的连接。
    }
  }

  /** 确认之后调用：记下基线，开始等这台电脑回来。 */
  function begin(machineId: string, mode: 'now' | 'drain', dispatch: MachineRestartDispatch) {
    stopTimers(machineId)
    const m = fleet.machines.find((x) => x.id === machineId)
    const run: RestartRun = {
      machineId,
      phase: dispatch.status === 'dispatch_unconfirmed' ? 'unconfirmed' : mode === 'drain' ? 'draining' : 'restarting',
      mode,
      requestId: dispatch.requestId,
      baselineStartedAt: m?.daemonStartedAt,
      wentOffline: false,
    }
    runs.value = { ...runs.value, [machineId]: run }
    if (run.phase === 'unconfirmed') return
    const s = slot(machineId)
    s.poll = setInterval(() => void pollResult(machineId), POLL_MS)
    if (mode === 'now') armDeadline(machineId)
  }

  /** 取消「等会话停下来再重启」的安排：重新预览拿一张新票，再按取消确认。 */
  async function cancelDrain(machineId: string) {
    const plan = await previewMachineRestart(machineId)
    if (!plan.planToken || !plan.pendingRestartId) {
      drop(machineId)
      return
    }
    await confirmMachineRestart(machineId, { planToken: plan.planToken, mode: 'cancel', idempotencyKey: crypto.randomUUID() })
    drop(machineId)
  }

  function dismiss(machineId: string) {
    drop(machineId)
  }

  watch(
    () => fleet.machines.map((m) => `${m.id}|${m.online ? 1 : 0}|${m.daemonStartedAt ?? ''}`).join(','),
    () => {
      for (const r of Object.values(runs.value)) {
        const m = fleet.machines.find((x) => x.id === r.machineId)
        // 「已重新连上」只在这台电脑此刻在线时才成立：读到新的启动时间之后又掉线了，就撤掉这条，
        // 让卡片、右栏与顶栏的离线状态说话，别同一屏既写重新连上又写离线（之后再连上也不翻出旧的启动时间）。
        if (r.phase === 'back') {
          if (!m || !m.online) drop(r.machineId)
          continue
        }
        if (!WAITING.includes(r.phase)) continue
        if (!m) continue
        if (!m.online) {
          if (!r.wentOffline) patch(r.machineId, { wentOffline: true })
          continue
        }
        const changed = !!r.baselineStartedAt && !!m.daemonStartedAt && m.daemonStartedAt !== r.baselineStartedAt
        const cameBack = !r.baselineStartedAt && r.wentOffline
        if (changed || cameBack) {
          stopTimers(r.machineId)
          patch(r.machineId, { phase: 'back', backVersion: m.daemonVersion, backStartedAt: m.daemonStartedAt })
        }
      }
    },
  )

  onScopeDispose(() => {
    for (const id of [...timers.keys()]) stopTimers(id)
  })

  return { runs, begin, cancelDrain, dismiss }
})

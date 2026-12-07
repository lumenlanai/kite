import { containerApprovalHook, type ContainerConfirmation } from '@lumenlanai/kite-web/hooks'
// 云电脑的开机 / 关机 / 重启：设备页详情栏、新建对话的下拉、对话页的横条共用这一处。
// 只管「发请求 + 把被拒的情形整理成界面能说的话」；开机前要不要确认费用由调用方按 quote 决定（U4：只在首次确认）。
import { ContainerError, restartContainer, startContainer, stopContainer } from '../api/containers'
import { useContainersStore } from '../stores/containers'
import type { ContainerState } from '../wire/events'

/** 占着名额的状态：同一账号同时只能开一台（U6）。 */
const IN_USE = ['starting', 'running', 'idle', 'saving']

export type PowerResult =
  | { ok: true }
  /** 首次开机要先确认费用：带报价（票 + 这次要补确认的部分）。 */
  | { ok: false; code: string; confirmation: ContainerConfirmation }
  /** 另一台云电脑正开着：带它的编号，界面给「关掉它并开这台」。 */
  | { ok: false; code: 'container_busy'; busyId: string }
  | { ok: false; code: string }

const STOP_WAIT_MS = 3 * 60_000

export function useContainerPower() {
  const containers = useContainersStore()

  /** 除它之外正占着名额的那一台。 */
  const otherActive = (id: string): ContainerState | undefined => containers.list.find((c) => c.containerId !== id && IN_USE.includes(c.state))

  async function startOne(id: string): Promise<PowerResult> {
    try {
      containers.apply(await startContainer(id))
      return { ok: true }
    } catch (e) {
      if (!(e instanceof ContainerError)) return { ok: false, code: 'network' }
      const confirmation = containerApprovalHook()?.fromError(e.code, e.extra)
      if (confirmation) return { ok: false, code: e.code, confirmation }
      if (e.code === 'container_busy') return { ok: false, code: e.code, busyId: String(e.extra.containerId ?? otherActive(id)?.containerId ?? '') }
      return { ok: false, code: e.code }
    }
  }

  async function stopOne(id: string): Promise<void> {
    containers.apply(await stopContainer(id))
  }

  async function restartOne(id: string): Promise<void> {
    containers.apply(await restartContainer(id))
  }

  /** 「关掉它并开这台」：先让占着名额的那台关机，等它停稳（保存文件要一会儿），再开这台。 */
  async function stopOtherThenStart(otherId: string, id: string): Promise<PowerResult> {
    try {
      await stopOne(otherId)
    } catch (e) {
      return { ok: false, code: e instanceof ContainerError ? e.code : 'network' }
    }
    const t0 = Date.now()
    while (containers.get(otherId) && containers.get(otherId)!.state !== 'stopped' && Date.now() - t0 < STOP_WAIT_MS) await new Promise((r) => setTimeout(r, 400))
    return startOne(id)
  }

  return { otherActive, startOne, stopOne, restartOne, stopOtherThenStart }
}

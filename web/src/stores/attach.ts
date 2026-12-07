import { defineStore } from 'pinia'
import { ref } from 'vue'

import { t } from '../i18n'
import { toast } from '../composables/useToast'
import { useFleetStore } from './fleet'
import { closeAttach, controlAttach, listAttaches, type AttachSessionDTO } from '../api/attach'

// 接管其他机 store：
//   - active：在途「接管观察」接入（PiP 渲染源，带镜像会话 id + 接手态）。
// 智能体请求接入时，待审批条目由「等你决定」以 kind=access 展示。
// WS 帧 attach.closed（TTL 到期 / 远端断开 → 拆 PiP）驱动增量态；真态以 REST refresh 纠偏。
export const useAttachStore = defineStore('attach', () => {
  const active = ref<AttachSessionDTO[]>([])

  // ── 大小屏互换──
  // PiP 是「缩略直播 + 切换器」而非阅读面：点击小屏把镜像会话换进主视图（可全屏看/接手打字），
  // PiP 转显换出去的那个会话。swap 是纯视图态（不进 relay）；同一时刻至多一个接入处于互换中。
  const swap = ref<{ attachId: string; prevSessionId: string } | null>(null)

  // pipSessionId：某接入的 PiP 此刻应显示的会话——互换中显「换出去的主屏会话」，否则显镜像会话。
  function pipSessionId(att: AttachSessionDTO): string | undefined {
    return swap.value?.attachId === att.id ? swap.value.prevSessionId : att.mirrorSessionId
  }

  // toggleSwap：点击 PiP 互换/换回。主视图切换经 fleet.selectSession（单一真相源）。
  function toggleSwap(attachId: string): void {
    const att = active.value.find((a) => a.id === attachId)
    if (!att?.mirrorSessionId) return
    const fleet = useFleetStore()
    if (swap.value?.attachId === attachId) {
      const back = swap.value.prevSessionId
      swap.value = null
      fleet.selectSession(back)
      return
    }
    const cur = fleet.currentSession?.id
    if (!cur || cur === att.mirrorSessionId) return
    swap.value = { attachId, prevSessionId: cur }
    fleet.selectSession(att.mirrorSessionId)
  }

  // syncSwap：主视图被用户从别处切走（侧栏/tab，不再显示镜像会话）→ 互换态失效，PiP 回显镜像。
  // AttachPip 监听 fleet.currentSession 变化时调用。
  function syncSwap(currentSessionId: string | undefined): void {
    if (!swap.value) return
    const att = active.value.find((a) => a.id === swap.value?.attachId)
    if (!att || currentSessionId !== att.mirrorSessionId) swap.value = null
  }

  // mirrorAttachOf：某会话此刻是否某在途接入的镜像（会话舞台的接管控制条 / MachineTree 被控中判据，
  // 与 relay 快照 attachControlled 互补——本 tab 即时性 + 跨 tab 权威性）。
  function mirrorAttachOf(sessionId: string | null | undefined): AttachSessionDTO | undefined {
    if (!sessionId) return undefined
    return active.value.find((a) => a.mirrorSessionId === sessionId)
  }

  async function refresh(): Promise<void> {
    const atts = await listAttaches().catch(() => [])
    // 只把带镜像会话的 observe 接入纳入 PiP 渲染（tool 接入无 PiP）。
    active.value = atts.filter((a) => a.mode === 'observe' && a.mirrorSessionId)
  }

  // 登记一个新建的 observe 接入（PiP）。dialog 起好镜像会话 + 绑定后调用。
  function addActive(att: AttachSessionDTO): void {
    if (!att.mirrorSessionId) return
    active.value = [att, ...active.value.filter((a) => a.id !== att.id)]
  }

  async function takeover(id: string): Promise<void> {
    const att = await controlAttach(id, 'takeover')
    patchActive(id, att)
  }
  async function handback(id: string): Promise<void> {
    const att = await controlAttach(id, 'handback')
    patchActive(id, att)
  }
  async function detach(id: string): Promise<void> {
    await closeAttach(id)
    removeActive(id)
    toast(t('attach.toast.detached'))
  }

  function patchActive(id: string, att: AttachSessionDTO): void {
    active.value = active.value.map((a) => (a.id === id ? { ...a, ...att } : a))
  }
  function removeActive(id: string): void {
    // 互换中被收回（断开/联动关闭）：把主视图切回换出去的会话，不留「主屏挂着已拆接入的镜像」的悬空态。
    if (swap.value?.attachId === id) {
      const back = swap.value.prevSessionId
      swap.value = null
      useFleetStore().selectSession(back)
    }
    active.value = active.value.filter((a) => a.id !== id)
  }

  // ── WS 增量（真态由 refresh 纠偏）──
  function applyClosed(payload: { attachId?: string }): void {
    if (!payload?.attachId) return
    removeActive(payload.attachId)
  }

  return {
    active,
    swap,
    pipSessionId,
    toggleSwap,
    syncSwap,
    mirrorAttachOf,
    refresh,
    addActive,
    takeover,
    handback,
    detach,
    removeActive,
    applyClosed,
  }
})

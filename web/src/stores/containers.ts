// 我的容器的状态：relay 只发给本人的 container.state 帧，按 containerId 覆盖。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { listContainers } from '../api/containers'
import type { ContainerState } from '../wire/events'

export const useContainersStore = defineStore('containers', () => {
  const byId = ref<Record<string, ContainerState>>({})
  /** 会话 → 容器：网页用 session.start{containerId} 起的会话，起来时记下（停止的容器被唤醒时，会话所在的机器还没有，只能靠这条）。 */
  const sessionContainer = ref<Record<string, string>>({})

  function apply(c: ContainerState) {
    if (!c?.containerId) return
    byId.value = { ...byId.value, [c.containerId]: c }
  }
  function bindSession(sessionId: string, containerId: string) {
    if (sessionId && containerId) sessionContainer.value = { ...sessionContainer.value, [sessionId]: containerId }
  }
  function reset(list: ContainerState[] = []) {
    byId.value = Object.fromEntries(list.map((c) => [c.containerId, c]))
  }

  /** 进页面时读一次列表（之后靠 container.state 帧更新）；读不到就保持现状，不弹错误。已有的更新帧比列表新，不被盖掉。 */
  async function load(): Promise<void> {
    try {
      for (const c of await listContainers()) if (!byId.value[c.containerId]) apply(c)
    } catch {
      /* 保持现状 */
    }
  }

  /** 交互容器里没被释放的，按名称排（托管运行不在设备页出现）。 */
  const list = computed(() => Object.values(byId.value).filter((c) => c.purpose === 'interactive' && c.state !== 'released').sort((a, b) => a.name.localeCompare(b.name)))
  const get = (id: string) => byId.value[id]
  /** 容器的电脑端（machineId）对应的那台容器。 */
  const byMachine = (machineId: string) => list.value.find((c) => c.machineId === machineId)

  /** 会话属于哪台容器：先看会话启动时带的 containerId，没有再看会话所在机器在机群快照里对应的 containerId。 */
  function ofSession(sessionId: string, machineId?: string): ContainerState | undefined {
    const bound = sessionContainer.value[sessionId]
    if (bound) return byId.value[bound]
    return machineId ? byMachine(machineId) : undefined
  }
  /** 这台容器上最近起的会话（「回到对话」去哪）。 */
  function latestSession(containerId: string, sessions: { id: string; machineId: string; startedAt?: string }[]): string {
    const machineId = byId.value[containerId]?.machineId
    const mine = sessions.filter((x) => sessionContainer.value[x.id] === containerId || (machineId && x.machineId === machineId))
    mine.sort((a, b) => String(b.startedAt ?? '').localeCompare(String(a.startedAt ?? '')))
    return mine[0]?.id ?? ''
  }

  return { byId, list, get, byMachine, ofSession, latestSession, bindSession, apply, reset, load }
})

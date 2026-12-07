// 账号下的电脑用途表。事实在 relay：用途、各台电脑的引用、「不派活」开关都落在服务端，
// 这里只缓存一份给设备页的筛选与设置浮层用；电脑身上带哪些用途、能不能派活，读机群快照里每台自己的 purposes / dispatchable，
// 不在这里再算一遍（一个事实一个真相源）。每次改完重新读一遍表，不在本地推算结果。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import * as api from '../api/machinePurposes'
import { useFleetStore } from './fleet'
import type { MachinePurpose } from '../wire/view'

export const usePurposesStore = defineStore('purposes', () => {
  const list = ref<api.PurposeRow[]>([])
  // idle 还没读过；ok 读到了；unavailable 服务端读不到用途存储，此时浮层如实说「暂时看不到」，不拿空表冒充。
  const phase = ref<'idle' | 'ok' | 'unavailable'>('idle')
  let seq = 0

  async function load(): Promise<void> {
    const mine = ++seq
    try {
      const rows = await api.listPurposes()
      if (mine !== seq) return
      list.value = rows
      phase.value = 'ok'
    } catch {
      if (mine !== seq) return
      phase.value = 'unavailable'
    }
  }

  // 改完以服务端为准重读；机群快照随后广播回来，电脑身上的 purposes 自己会变。
  async function afterChange<T>(run: () => Promise<T>): Promise<T> {
    const out = await run()
    await load()
    return out
  }

  const create = (name: string, noDispatch = false) => afterChange(() => api.createPurpose(name, noDispatch))
  const rename = (id: string, name: string) => afterChange(() => api.patchPurpose(id, { name }))
  const setNoDispatch = (id: string, on: boolean) => afterChange(() => api.patchPurpose(id, { noDispatch: on }))
  const previewDelete = (id: string) => api.previewDeletePurpose(id)
  const confirmDelete = (id: string, ticket: string) => afterChange(() => api.deletePurpose(id, ticket))
  const setForMachine = (machineId: string, ids: string[]) => afterChange(() => api.setMachinePurposes(machineId, ids))

  const byId = computed(() => new Map(list.value.map((p) => [p.id, p])))
  /** 用户自己建的 + 预置的，预置在前（服务端已排好序，这里不再改序）。 */
  const purposes = computed<MachinePurpose[]>(() => list.value)

  /** 机群里用途的签名：任何一台的用途、名字或开关变了就变，设备页据它重读表（别处新建 / 改名的也跟得上）。 */
  const signature = computed(() => {
    const fleet = useFleetStore()
    return fleet.machines.map((m) => `${m.id}:${(m.purposes ?? []).map((p) => `${p.id}/${p.name}/${p.noDispatch ? 1 : 0}`).join(',')}`).join('|')
  })

  return { list, phase, purposes, byId, signature, load, create, rename, setNoDispatch, previewDelete, confirmDelete, setForMachine }
})

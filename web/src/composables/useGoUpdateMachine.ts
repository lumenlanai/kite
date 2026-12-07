import { inject } from 'vue'
import { routerKey } from 'vue-router'

// 「这台电脑需要更新」的就近入口：带去设备页，选中那台并弹出「现在更新」的确认（不替用户点确认）。
// 没有路由时（单元测试里单独挂的组件）什么也不做。
export function updateMachineLocation(machineId: string) {
  return { path: '/devices', query: { machine: machineId, upgrade: '1' } }
}

export function useGoUpdateMachine() {
  const router = inject(routerKey, null)
  return (machineId: string) => {
    if (machineId) void router?.push(updateMachineLocation(machineId))
  }
}

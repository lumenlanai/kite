// 拖拽机器引用：机群节点拖出 → 会话/放置区接住 → 发起委派。
// 对照现网 x-kite-fileref（拖文件注入路径），新增 x-kite-machineref（拖机器发起跨机委派）。纯函数便于单测。

const MACHINE_REF_MIME = 'application/x-kite-machineref'

export interface MachineRef {
  machineId: string
  label: string
}

// 从放置事件解析机器引用；非机器拖拽 / 解析失败 → null（调用方回落其它拖拽分支）。
export function readMachineRef(dt: DataTransfer | null | undefined): MachineRef | null {
  if (!dt) return null
  const raw = dt.getData(MACHINE_REF_MIME)
  if (!raw) return null
  try {
    const obj = JSON.parse(raw) as Partial<MachineRef>
    if (obj && typeof obj.machineId === 'string' && obj.machineId) {
      return { machineId: obj.machineId, label: typeof obj.label === 'string' ? obj.label : obj.machineId }
    }
  } catch {
    /* 坏 JSON → 非本类拖拽 */
  }
  return null
}

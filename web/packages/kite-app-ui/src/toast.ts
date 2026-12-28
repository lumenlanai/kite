import { shallowRef } from 'vue'

interface ToastAction {
  label: string
  run: () => void
}

export interface ToastItem {
  id: number
  message: string
  tone: 'info' | 'warn' | 'bad'
  /** 带一个动作按钮（如「改权限」）：点了执行并收起这条提示。 */
  action?: ToastAction
}

/** 当前正在显示的提示；KToast 读它。 */
export const toastItems = shallowRef<ToastItem[]>([])
let seq = 0
const timers = new Map<number, ReturnType<typeof setTimeout>>()

/** 收起一条提示。 */
export function dismissToast(id: number): void {
  const timer = timers.get(id)
  if (timer) clearTimeout(timer)
  timers.delete(id)
  toastItems.value = toastItems.value.filter((x) => x.id !== id)
}

/** 弹一条浮层提示，默认 3 秒后收起；带动作时留得更久一点，来得及点。 */
export function toast(message: string, options: { tone?: ToastItem['tone']; duration?: number; action?: ToastAction } = {}): void {
  const item: ToastItem = { id: ++seq, message, tone: options.tone ?? 'info', ...(options.action ? { action: options.action } : {}) }
  toastItems.value = [...toastItems.value, item]
  const timer = setTimeout(() => {
    timers.delete(item.id)
    toastItems.value = toastItems.value.filter((x) => x.id !== item.id)
  }, options.duration ?? (options.action ? 8000 : 3000))
  timers.set(item.id, timer)
}

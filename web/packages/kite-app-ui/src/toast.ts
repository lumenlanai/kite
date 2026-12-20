import { shallowRef } from 'vue'

export interface ToastItem {
  id: number
  message: string
  tone: 'info' | 'warn' | 'bad'
}

/** 当前正在显示的提示；KToast 读它。 */
export const toastItems = shallowRef<ToastItem[]>([])
let seq = 0

/** 弹一条浮层提示，默认 3 秒后收起。 */
export function toast(message: string, options: { tone?: ToastItem['tone']; duration?: number } = {}): void {
  const item: ToastItem = { id: ++seq, message, tone: options.tone ?? 'info' }
  toastItems.value = [...toastItems.value, item]
  setTimeout(() => {
    toastItems.value = toastItems.value.filter((x) => x.id !== item.id)
  }, options.duration ?? 3000)
}

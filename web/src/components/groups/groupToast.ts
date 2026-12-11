// 群聊页的结果提示：一次只留一条（新的一条出现前先收起上一条，免得两条叠在同一位置互相压住）。提示一律是浮层，不进文档流。
import { dismissToast, toast as rawToast, useToasts } from '../../composables/useToast'
import type { ToastAction, ToastItem } from '../../composables/useToast'

const items = useToasts().items

export function groupToast(message: string, ttlMs = 4000, kind: ToastItem['kind'] = 'info', action?: ToastAction): void {
  for (const it of [...items.value]) dismissToast(it.id)
  rawToast(message, ttlMs, kind, action)
}
export const groupToastOk = (message: string) => groupToast(message, 3500, 'success')
export const groupToastError = (message: string) => groupToast(message, 5000, 'error')

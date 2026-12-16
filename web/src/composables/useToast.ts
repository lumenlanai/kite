import { ref } from 'vue'

// 轻量全局瞬时提示（toast）——把散落各组件的「notice ref + setTimeout(4s) + aria-live」范式
// （见 FileDrawer.vue flash() / NewWorkComposer.vue notify()）收敛成单一模块单例，
// 组件与 store 任意处都可 import { toast } 调用；渲染由 App.vue 单挂的 ToastHost.vue 负责。
// 不引第三方依赖、不持久化（瞬时反馈，刷新即清）；与站内信通知中心（notify store）正交。

export interface ToastAction {
  label: string
  run: () => void
}

export interface ToastItem {
  id: number
  message: string
  kind: 'info' | 'success' | 'warn' | 'error'
  /** 带一个动作按钮（如「撤销」）：点了执行并收起这条提示。 */
  action?: ToastAction
}

const items = ref<ToastItem[]>([])
let seq = 0

// 每条提示的倒计时：鼠标停留 / 键盘聚焦时暂停，离开后按剩下的时间继续（至少再留一小会儿，来得及点）。
const MIN_RESUME_MS = 1500
const timers = new Map<number, { timer: ReturnType<typeof setTimeout>; left: number; since: number }>()

function arm(id: number, ms: number) {
  const timer = setTimeout(() => dismissToast(id), ms)
  timers.set(id, { timer, left: ms, since: Date.now() })
}

export function dismissToast(id: number): void {
  const t = timers.get(id)
  if (t) clearTimeout(t.timer)
  timers.delete(id)
  items.value = items.value.filter((it) => it.id !== id)
}

/** 鼠标停留 / 键盘聚焦：先不收。 */
export function pauseToast(id: number): void {
  const t = timers.get(id)
  if (!t) return
  clearTimeout(t.timer)
  t.left = Math.max(0, t.left - (Date.now() - t.since))
  t.since = 0
}

/** 离开 / 失焦：按剩下的时间接着倒数。 */
export function resumeToast(id: number): void {
  const t = timers.get(id)
  if (!t || t.since !== 0) return
  arm(id, Math.max(MIN_RESUME_MS, t.left))
}

// toast：弹一条瞬时提示，ttlMs 后自动消失（默认 4s）；action 给一个动作按钮（如「撤销」）。
// 同一个失败的提示还在屏幕上时不再叠一条：留原来那条并重新计时。
export function toast(
  message: string,
  ttlMs = 4000,
  kind: ToastItem['kind'] = 'info',
  action?: ToastAction,
): void {
  const msg = (message ?? '').trim()
  if (!msg) return
  if (kind === 'error') {
    const dup = items.value.find((it) => it.kind === 'error' && it.message === msg)
    if (dup) {
      const timer = timers.get(dup.id)
      if (timer) clearTimeout(timer.timer)
      timers.delete(dup.id)
      arm(dup.id, ttlMs)
      return
    }
  }
  const id = ++seq
  items.value = [...items.value, { id, message: msg, kind, ...(action ? { action } : {}) }]
  arm(id, ttlMs)
}

export function toastSuccess(message: string, ttlMs = 3500): void {
  toast(message, ttlMs, 'success')
}

export function toastError(message: string, ttlMs = 6000): void {
  toast(message, ttlMs, 'error')
}

// useToasts：供 ToastHost.vue 读取当前在显提示列表。
export function useToasts() {
  return { items }
}

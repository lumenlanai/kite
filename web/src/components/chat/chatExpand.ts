// 对话页统一保管动作组和过程说明等行的展开状态：
// 渲染窗会把滚出视野的行卸下，状态放在行自己身上就会丢；对话页按行键记着，卸载再挂回来照旧。
// 没有注入时（单测、别处复用）各行退回自己的局部状态。
import { computed, inject, ref, type InjectionKey, type Ref } from 'vue'

export interface ChatExpand {
  get(key: string): boolean
  set(key: string, v: boolean): void
}
export const chatExpandKey: InjectionKey<ChatExpand> = Symbol('chatExpand')

/** 一行的展开状态：有注入且给了行键就读写对话页那一份，否则用局部状态。 */
export function useExpand(key: () => string | undefined): Ref<boolean> {
  const store = inject(chatExpandKey, null)
  const local = ref(false)
  return computed({
    get: () => {
      const k = key()
      return store && k ? store.get(k) : local.value
    },
    set: (v: boolean) => {
      const k = key()
      if (store && k) store.set(k, v)
      else local.value = v
    },
  })
}

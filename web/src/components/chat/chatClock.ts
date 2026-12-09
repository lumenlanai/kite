// 对话页的秒级时钟：ChatView 提供，只有要计时的子组件（正在工作行、子任务行 / 条 / 弹框）自己读。
// ChatView 的渲染函数本身不读它——没有新消息时整列不重渲染（I4）。
import { inject, type InjectionKey, type Ref } from 'vue'

export const chatClockKey: InjectionKey<Readonly<Ref<number>>> = Symbol('chatClock')

/** 取当前时刻的读法：注入得到时间钟就跟着走；注入不到（单独挂载子组件）退回自己的一次性 Date.now()。 */
export function useChatClock(): () => number {
  const clock = inject(chatClockKey, null)
  if (clock) return () => clock.value
  const at = Date.now()
  return () => at
}

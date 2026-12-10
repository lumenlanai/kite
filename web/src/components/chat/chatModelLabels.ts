// 对话页里的「取值 → 模型显示名」表：ChatView 把后台给的名字表提供出去，
// 子任务行 / 条 / 弹框这类没有电脑与智能体上下文的子组件自己读；读不到就是空表，模型原样显示取值。
import { inject, type InjectionKey, type Ref } from 'vue'

export const chatModelLabelsKey: InjectionKey<Readonly<Ref<Readonly<Record<string, string>> | undefined>>> = Symbol('chatModelLabels')

export function useChatModelLabels(): () => Readonly<Record<string, string>> | undefined {
  const labels = inject(chatModelLabelsKey, null)
  return () => labels?.value
}

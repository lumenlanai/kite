// 往对话页的输入框里填一段话：「建议下一步」小签点了把建议追加进输入框并聚焦，不自动发送。由 ChatPane 实现。
import type { InjectionKey } from 'vue'

export interface ChatComposerFill {
  fill(text: string): void
}
export const chatComposerKey: InjectionKey<ChatComposerFill> = Symbol('chatComposer')

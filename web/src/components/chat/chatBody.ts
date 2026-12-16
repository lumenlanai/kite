// 对话里「查看完整输出」：动作行与命令块把要看的那段输出交给对话页，对话页在同一个预览弹框里打开。
import type { InjectionKey } from 'vue'
import type { ConvBodyRef } from '../../wire/events'

export interface ChatBodySource {
  open(ref: ConvBodyRef, name: string): void
}
export const chatBodyKey: InjectionKey<ChatBodySource> = Symbol('chatBody')

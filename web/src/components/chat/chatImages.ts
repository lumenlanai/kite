// 对话页里看大图的入口：整页只挂一个 ImageViewer（在 ChatView），气泡和动作行经这里把「哪一组、第几张、从哪儿点开」交过去。
// 别人发的 / 刷新后的图片没有本页的对象地址：按路径向会话所在那台电脑取，取回来之前卡片只画类型图标。
import type { InjectionKey } from 'vue'
import type { ViewerImage } from '../ImageViewer.vue'

export interface ChatImageViewer {
  open(images: ViewerImage[], index: number, from: MouseEvent): void
  /** 这个路径的图片在本页的预览地址；还没取回来 / 取不到是 undefined。读它不会触发取回。 */
  urlOf(path: string): string | undefined
  /** 要看这几张了：没取过的去取（同一路径只取一次，取不到不重试）。 */
  want(paths: string[]): void
}
export const chatImageViewerKey: InjectionKey<ChatImageViewer> = Symbol('chatImageViewer')

export interface ChatImageSource {
  urlOf(path: string): string | undefined
  want(paths: string[]): void
  dispose(): void
}

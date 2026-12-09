// 文本字节估算（I3.2）：按 text / prompt / detail / result.preview 的长度；条目不可变，按对象缓存。
// 对话 store 的内存窗口与浏览器本地缓存的大小估算共用这一份。
import type { ConvItem } from '../wire/events'

const weightMemo = new WeakMap<ConvItem, number>()
export function itemTextBytes(it: ConvItem): number {
  let n = weightMemo.get(it)
  if (n !== undefined) return n
  n = (it.text?.length ?? 0) + (it.prompt?.length ?? 0) + (it.detail?.length ?? 0) + (it.result?.preview?.length ?? 0)
  weightMemo.set(it, n)
  return n
}

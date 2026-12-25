// 弹框保存：提交中不能重复点、不能关；没存上时说明原因，已填的内容还在。
import { ref } from 'vue'
import type { DeliverySave, SaveDelivery } from './types'
export function useSaving(save: () => SaveDelivery, close: () => void) {
  const busy = ref(false)
  const failed = ref('')
  /** 知道是哪一条没收时，原因写在那一条上 */
  const items = ref<Record<string, string>>({})
  const reset = () => { busy.value = false; failed.value = ''; items.value = {} }
  async function send(value: DeliverySave) {
    if (busy.value) return
    busy.value = true
    failed.value = ''
    items.value = {}
    const got = await save()(value)
    busy.value = false
    if (!got) return close()
    if (typeof got === 'string') failed.value = got
    else ({ failed: failed.value, items: items.value } = got)
  }
  return { busy, failed, items, reset, send, leave: () => { if (!busy.value) close() } }
}

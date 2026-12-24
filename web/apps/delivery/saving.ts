// 弹框保存：提交中不能重复点、不能关；没存上时说明原因，已填的内容还在。
import { ref } from 'vue'
import type { DeliverySave, SaveDelivery } from './types'
export function useSaving(save: () => SaveDelivery, close: () => void) {
  const busy = ref(false)
  const failed = ref('')
  const reset = () => { busy.value = false; failed.value = '' }
  async function send(value: DeliverySave) {
    if (busy.value) return
    busy.value = true
    failed.value = ''
    failed.value = await save()(value)
    busy.value = false
    if (!failed.value) close()
  }
  return { busy, failed, reset, send, leave: () => { if (!busy.value) close() } }
}

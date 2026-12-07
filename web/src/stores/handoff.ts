import { defineStore } from 'pinia'
import { ref } from 'vue'

// 交接弹窗开给哪个任务组：侧栏主对话行、会话页「主对话」标识、右键菜单都从这里开同一个弹窗。
export const useHandoffStore = defineStore('handoff', () => {
  const groupKey = ref<string | null>(null)
  function open(key: string) {
    groupKey.value = key
  }
  function close() {
    groupKey.value = null
  }
  return { groupKey, open, close }
})

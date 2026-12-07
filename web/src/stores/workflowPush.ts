// 「这场工作流行动刚落过库」（relay 推 workflow.updated）。
//
// 只说「该回源看一眼了」，正文以读接口为准：推送丢了只是慢一点（面板另有低频兜底刷新），
// 不会据一条过期推送渲染出错误状态。
import { defineStore } from 'pinia'
import { ref } from 'vue'

export interface WorkflowUpdateSignal {
  runId: string
  status: string
  version: number
}

export const useWorkflowPushStore = defineStore('workflowPush', () => {
  // 单调递增：订阅方 watch 它就能拿到「又来了一条」，不依赖内容是否变化。
  const revision = ref(0)
  const last = ref<WorkflowUpdateSignal | null>(null)

  function updated(signal: WorkflowUpdateSignal) {
    const runId = signal.runId.trim()
    if (!runId) return
    last.value = { ...signal, runId }
    revision.value += 1
  }

  return { revision, last, updated }
})

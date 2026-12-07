// 「这个行动动了」的落点。
//
// 推送只说该看了，正文以读接口为准：行动中心据此把那个行动重新拉一遍，不等下一轮整页刷新。
// 行动里「有人在等你答复」不在这里：它以一张卡进「等你决定」（汇流 DC-1），行动页不再另挂提示条。
import { defineStore } from 'pinia'
import { ref } from 'vue'

export interface ActionProgressSignal {
  projectId: string
  revision: number
  state: string
  done: number
  total: number
  at: string
}

export const useActionAlertsStore = defineStore('actionAlerts', () => {
  // 单调递增：行动中心 watch 它就能拿到「又有新的一条」，不依赖内容是否变化。
  const progressRevision = ref(0)
  const lastProgress = ref<ActionProgressSignal | null>(null)

  function progressed(signal: Omit<ActionProgressSignal, 'at'>) {
    const id = signal.projectId.trim()
    if (!id) return
    lastProgress.value = { ...signal, projectId: id, at: new Date().toISOString() }
    progressRevision.value += 1
  }

  return { progressRevision, lastProgress, progressed }
})

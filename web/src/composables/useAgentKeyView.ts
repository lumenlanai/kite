// 三处入口（机器设置的 DeepSeek 一行、换模型小卡、新建会话）读 DeepSeek 密钥状态的统一口径：
// 取这台电脑 deepseek 那一行里 relay 下发的 keySupport.agentKey，经 projectKey 投影成「这一行说什么、给哪些按钮、能不能开」。
// 没有过渡显示：relay 的答案一变就是新的快照，这里只是纯投影。
import { computed } from 'vue'
import { modelsOf, projectKey } from '../components/agentKey/agentKeyRows'
import { useAgentKeyStore } from '../stores/agentKey'
import type { KeySupport } from '../wire/events'

interface KeyRow {
  keySupport?: KeySupport
  models?: string[]
  modelsReadState?: 'ok' | 'reading' | 'failed' | 'never'
  modelsReadReason?: string
}

export function useAgentKeyView(row: () => KeyRow | undefined | null, machineId: () => string) {
  const store = useAgentKeyStore()
  /**
   * 没有 deepseek 这一行、或这一行根本没带 keySupport（relay 还不会下发密钥状态）就是 null：调用方什么都不画、不拦。
   * 带了 keySupport 却没有 agentKey，是「暂时查不到」，由 projectKey 如实投影。
   */
  const view = computed(() => {
    const r = row()
    return r?.keySupport ? projectKey(r.keySupport.agentKey, machineId()) : null
  })
  const models = computed(() => modelsOf(row()))
  const stopped = computed(() => store.stoppedNoteFor(row()?.keySupport?.agentKey))
  return { view, models, stopped }
}

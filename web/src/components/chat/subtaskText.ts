// 子任务的现状文字（正文里的一行与弹窗头部共用同一份，I7）：状态、用时、步数、用量都只读那条父动作的 subtask。
// 不变量：现状只看子任务自己的状态（S1）；用时、步数、用量只来自记录上报，缺就不写（S2）；用量口径不是 claude 的不显示。
import { computed, type ComputedRef } from 'vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages, type ChatMessageKey } from '../../i18n/chat'
import { formatUsage } from '../../util/subtaskUsage'
import { agentModelLabel } from '../../util/modelLabel'
import { useChatModelLabels } from './chatModelLabels'
import { formatDuration, type ActionEntry } from './chatTypes'
import type { ConvSubtask } from '../../wire/events'

export type SubtaskState = 'running' | 'done' | 'failed' | 'stopped'

export function useSubtaskText(action: () => ActionEntry, now: () => number) {
  const labels = useChatModelLabels()
  const words = computed(() => chatMessages[locale.value])
  const w = (k: ChatMessageKey, p: Record<string, string | number> = {}) => interpolate(words.value[k], p)
  const st: ComputedRef<ConvSubtask> = computed(() => action().subtask!)
  // 认不出的状态当「已停止」，不当成完成（S7）。
  const state = computed<SubtaskState>(() => (st.value.state === 'running' || st.value.state === 'done' || st.value.state === 'failed' ? st.value.state : 'stopped'))
  const stateText = computed(() => {
    const s = state.value
    const base = s === 'running' ? w('subtaskStateRunning') : s === 'done' ? w('subtaskStateDone') : s === 'failed' ? w('subtaskStateFailed') : w('subtaskStateStopped')
    return st.value.rounds && st.value.rounds >= 2 ? `${base} · ${w('subtaskRound', { n: st.value.rounds })}` : base
  })
  const elapsed = computed(() => {
    const end = state.value === 'running' ? now() : (st.value.endedAt ?? 0)
    if (!st.value.startedAt || !end || end < st.value.startedAt) return ''
    return formatDuration(end - st.value.startedAt, { min: words.value.durMin, sec: words.value.durSec })
  })
  const stepsText = computed(() => (st.value.steps ? (st.value.steps === 1 ? w('subtaskStepsOne') : w('subtaskSteps', { n: st.value.steps })) : ''))
  const usageText = computed(() => (st.value.tokens && st.value.tokenBasis === 'claude' ? formatUsage(st.value.tokens, locale.value) : ''))
  // 模型与深度（D9）：只读这条子任务自己的 model / effort，写法与对话页其它处同一个函数；没有模型就整段不写（深度单独不成话）。
  const modelText = computed(() => (st.value.model ? agentModelLabel(st.value.model, st.value.effort, labels()) : ''))
  return { words, w, st, state, stateText, elapsed, stepsText, usageText, modelText }
}

const WHY = ['interrupted', 'killed', 'session_ended', 'thread_limit']
/** 没成功的原因：按码查文案，认不出写「没能做完」（S6：码不上屏）。 */
export function failureKey(st: ConvSubtask): ChatMessageKey {
  const code = st.failure ?? ''
  return `subtaskWhy_${WHY.includes(code) ? code : 'unknown'}` as ChatMessageKey
}

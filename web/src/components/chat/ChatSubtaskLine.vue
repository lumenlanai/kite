<script setup lang="ts">
// 消息流里的子任务行：一个子任务只占一行——图标、「子任务」、标题、状态点 + 现状、用时（宽屏另有步数与用量）、右箭头。
// 点这一行打开弹窗（ChatSubtaskDialog）；正文里不展开任何东西，行高恒定（I4）。
// 不变量：现状只看子任务自己的状态（S1）；用时、步数、用量只来自记录上报，缺就不写（S2）；用量口径不是 claude 的不显示；
// 角色、编号、路径这类内部字段不出现（S6）。
import { useSubtaskText } from './subtaskText'
import type { ActionEntry } from './chatTypes'

const props = defineProps<{
  action: ActionEntry
  /** 当前时刻（毫秒）：在跑的用时按它走。 */
  now: number
  /** 弹窗里嵌套的子任务：只显示，不能再点开。 */
  disabled?: boolean
  /** 子任务条的列表里：不画图标与「子任务」两个字（条本身已经说了）。 */
  bare?: boolean
  /** 二级信息（子任务条里已完成 / 已关闭那两组）：不写步数与用量。 */
  minor?: boolean
  /** 更早轮次派出的：行尾补一个淡色的派出时间。 */
  when?: string
}>()
const emit = defineEmits<{ open: [id: string, event: MouseEvent] }>()
const { words, w, st, state, stateText, elapsed, stepsText, usageText, modelText } = useSubtaskText(() => props.action, () => props.now)
</script>

<template>
  <div class="csl-wrap">
    <button
      type="button"
      class="csl"
      :class="{ plain: disabled }"
      :disabled="disabled"
      :aria-label="disabled ? undefined : w('subtaskOpenAria', { title: st.title })"
      :aria-haspopup="disabled ? undefined : 'dialog'"
      data-testid="chat-subtask-line"
      :data-state="state"
      :data-subtask-id="action.id"
      @click="(e) => emit('open', action.id, e)"
    >
      <template v-if="!bare">
        <i class="wb-ico csl-ic" style="--src: url(/icons/wb/agent.svg)" aria-hidden="true"></i>
        <span class="csl-kind">{{ words.subtaskLine }}</span>
      </template>
      <span class="csl-title" data-testid="chat-subtask-title">{{ st.title }}</span>
      <i class="csl-dot" :data-state="state" aria-hidden="true"></i>
      <span class="csl-meta csl-state" data-testid="chat-subtask-state">{{ stateText }}</span>
      <span v-if="elapsed" class="csl-meta" data-testid="chat-subtask-time">{{ elapsed }}</span>
      <span v-if="stepsText && !minor" class="csl-meta csl-wide" data-testid="chat-subtask-steps">{{ stepsText }}</span>
      <span v-if="usageText && !minor" class="csl-meta csl-wide" data-testid="chat-subtask-usage">{{ usageText }}</span>
      <span v-if="modelText && !minor" class="csl-meta csl-wide" data-testid="chat-subtask-model">{{ modelText }}</span>
      <span v-if="when" class="csl-meta csl-when" data-testid="chat-subtask-when">{{ when }}</span>
      <i v-if="!disabled" class="wb-ico csl-chev" style="--src: url(/icons/chat/chev-right.svg)" aria-hidden="true"></i>
    </button>
  </div>
</template>

<style scoped>
.csl-wrap { container-type: inline-size; min-width: 0; }
.csl {
  box-sizing: border-box; display: flex; align-items: center; gap: 8px; width: 100%; min-width: 0; padding: 3px 0; border: none; border-radius: 6px; background: none;
  font: inherit; font-size: 13.5px; color: var(--ink-2); text-align: left; cursor: pointer;
}
.csl:hover:not(:disabled) .csl-title { text-decoration: underline; text-decoration-color: var(--line); text-underline-offset: 3px; }
.csl:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.csl:disabled, .csl.plain { cursor: default; }
.csl-ic { flex: none; width: 15px; height: 15px; color: var(--ink-faint); }
.csl-kind { flex: none; color: var(--ink-faint); white-space: nowrap; }
.csl-title { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); }
.csl-dot { flex: none; width: 8px; height: 8px; border-radius: 50%; background: var(--ink-faint); }
.csl-dot[data-state='running'] { background: var(--azure); animation: csl-breathe 1.6s ease-in-out infinite; }
.csl-dot[data-state='done'] { background: var(--teal, #2a9d8f); }
.csl-dot[data-state='failed'] { background: var(--vermilion); }
@keyframes csl-breathe { 0%, 100% { opacity: 1; } 50% { opacity: .35; } }
@media (prefers-reduced-motion: reduce) { .csl-dot[data-state='running'] { animation: none; } }
.csl-meta { flex: none; font-size: 12px; color: var(--ink-faint); white-space: nowrap; font-variant-numeric: tabular-nums; }
.csl-state { margin-left: -2px; }
.csl-chev { flex: none; width: 12px; height: 12px; color: var(--ink-faint); }
/* 手机宽度（≤560px）：步数与用量收起来（弹窗头部照常显示）。 */
@container (max-width: 560px) {
  .csl-wide { display: none; }
}
</style>

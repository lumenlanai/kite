<script setup lang="ts">
// 对话末尾的状态行：风筝 + 「正在工作 · 用时」「在等你选择」「正在压缩上下文 · 用时」「正在准备」。
// 用时随秒级时钟走，时钟由 ChatView 提供、只在这里读——没有新消息时 ChatView 自己不重渲染。
import { computed } from 'vue'
import { interpolate, locale, t } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import ChatStatusKite from './ChatStatusKite.vue'
import { useChatClock } from './chatClock'
import { formatDuration } from './chatTypes'

const props = defineProps<{
  kite: 'preparing' | 'working' | 'compacting' | 'waiting'
  /** 这一轮开始的时刻（毫秒）；缺省从此刻算起。 */
  startedAt?: number
  /** 压缩上下文开始的时刻（毫秒）。 */
  compactingSince?: number
  /** 等你时那一句话（不随时钟变）。 */
  waitText: string
  /** 正在换成的模式（已取好叫法）；有值时这一行只说「正在换成…」，元素与位置不变。 */
  switchingMode?: string
  /** 这一轮的条目还没到：只说「正在工作」，不带用时（条目到了再开始计时）。 */
  bare?: boolean
}>()
const clock = useChatClock()
const words = computed(() => chatMessages[locale.value])
const durTpl = computed(() => ({ min: words.value.durMin, sec: words.value.durSec }))
const text = computed(() => {
  if (props.switchingMode) return t('sm.conv.switching', { mode: props.switchingMode })
  if (props.kite === 'preparing') return t('dsrUI.phase.preparing')
  if (props.kite === 'waiting') return props.waitText
  if (props.bare && props.kite === 'working') return words.value.workingBare
  const now = clock()
  if (props.kite === 'compacting') return interpolate(words.value.compactingLine, { t: formatDuration(Math.max(0, now - (props.compactingSince ?? now)), durTpl.value) })
  return interpolate(words.value.working, { t: formatDuration(Math.max(0, now - (props.startedAt ?? now)), durTpl.value) })
})
</script>

<template>
  <p class="chv-working" role="status">
    <ChatStatusKite :state="kite" />
    <Transition name="km-text" mode="out-in"><span :key="kite">{{ text }}</span></Transition>
  </p>
</template>

<style scoped>
.chv-working { display: inline-flex; align-items: center; gap: 8px; margin: 6px 0 0; font-size: 13px; color: var(--ink-2); }
.km-text-enter-active { transition: opacity var(--km-dur-text) var(--km-ease-out), transform var(--km-dur-text) var(--km-ease-out); }
.km-text-leave-active { transition: opacity var(--km-dur-text) var(--km-ease-in), transform var(--km-dur-text) var(--km-ease-in); }
.km-text-enter-from { opacity: 0; transform: translateY(3px); }
.km-text-leave-to { opacity: 0; transform: translateY(-3px); }
@media (prefers-reduced-motion: reduce) { .km-text-enter-from, .km-text-leave-to { transform: none; } }
</style>

<script setup lang="ts">
// 「模型报错停下」的原因行：一句原因，必要时一句「为什么没续 / 续了几次」。对话页（停下的那一轮底下）和成员动态共用。
// 文案只按归一码查表（i18n/modelStop.ts），读不到这一轮的原因（stop 为空）或码查不到都说「未识别」那一句；原文摘要、模型名、内部码一律不上屏。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { locale } from '../../i18n'
import { describeModelStop, modelStopMessages, type ModelStopLogin } from '../../i18n/modelStop'
import type { ModelStopView } from '../../wire/view'

const props = withDefaults(defineProps<{ stop?: ModelStopView | null; canTerminal?: boolean; login?: ModelStopLogin | null }>(), { canTerminal: true })
const emit = defineEmits<{ terminal: [] }>()
// 「{n} 秒后自动续上」要跟着时间走：只在已排好续接时才起计时。
const now = ref(new Date())
let clock: ReturnType<typeof setInterval> | undefined
watch(
  () => props.stop?.autoContinue?.state === 'scheduled',
  (on) => {
    clearInterval(clock)
    clock = on ? setInterval(() => (now.value = new Date()), 1000) : undefined
  },
  { immediate: true },
)
onBeforeUnmount(() => clearInterval(clock))
const text = computed(() => describeModelStop(props.stop, locale.value, now.value, props.login))
const terminalLabel = computed(() => modelStopMessages[locale.value].signIn)
</script>

<template>
  <div class="msl" :data-class="stop?.class ?? 'unknown'" data-testid="model-stop-line">
    <i class="wb-ico msl-ic" style="--src: url(/icons/chat/notice.svg)" aria-hidden="true"></i>
    <div class="msl-body">
      <p class="msl-reason" data-testid="model-stop-reason">{{ text.reason }}</p>
      <p v-if="text.note" class="msl-note" data-testid="model-stop-note">{{ text.note }}</p>
    </div>
    <button v-if="text.action === 'terminal' && canTerminal" type="button" class="msl-btn" data-testid="model-stop-terminal" @click="emit('terminal')">{{ terminalLabel }}</button>
  </div>
</template>

<style scoped>
.msl { display: flex; align-items: flex-start; gap: 8px; min-width: 0; box-sizing: border-box; padding: 6px 10px; border: 1px dashed var(--line); border-radius: 8px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); }
.msl[data-class='general'], .msl[data-class='needs_action'] { border-color: var(--gold-ink); }
.msl-ic { flex: none; width: 13px; height: 13px; margin-top: 4px; }
.msl-body { flex: 1 1 auto; min-width: 0; }
.msl-body p { margin: 0; overflow-wrap: anywhere; white-space: pre-line; }
.msl-btn { flex: none; align-self: center; min-height: 28px; padding: 0 10px; border: 1px solid var(--gold-ink); border-radius: 6px; background: none; color: var(--gold-ink); font: inherit; font-size: 12.5px; cursor: pointer; white-space: nowrap; }
.msl-btn:hover { background: var(--gold-wash); }
@media (max-width: 767px) { .msl { flex-wrap: wrap; } .msl-body { flex-basis: calc(100% - 21px); } .msl-btn { margin-left: 21px; min-height: 40px; } }
/* 附注和原因同一个字色：浅色主题下 --ink-faint 的对比度只有 2.7，达不到可读线。 */
.msl-note { font-size: 12px; }
</style>

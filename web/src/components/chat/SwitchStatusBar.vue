<script setup lang="ts">
// 输入框上方的一行：换模型 / 深度的排队、正在换、结果。只显示、不决定——文字由 useSessionSwitch 按切换槽翻好。
import { computed } from 'vue'
import { locale } from '../../i18n'
import { chatSwitchMessages } from '../../i18n/chatSwitch'
import type { SwitchResultLine } from '../../composables/useSessionSwitch'

defineProps<{
  strip: { state: 'queued' | 'applying'; text: string; canUndo: boolean } | null
  result: SwitchResultLine | null
}>()
const emit = defineEmits<{ undo: []; retry: []; dismiss: [] }>()
const words = computed(() => chatSwitchMessages[locale.value])
</script>

<template>
  <div v-if="strip" class="ssb ssb-strip" :data-state="strip.state" role="status" data-testid="switch-strip">
    <i class="wb-ico" style="--src: url(/icons/wb/swap.svg)" aria-hidden="true"></i>
    <span class="ssb-t">{{ strip.text }}</span>
    <button v-if="strip.canUndo" type="button" class="ssb-link" data-testid="switch-undo" @click="emit('undo')">{{ words.undo }}</button>
  </div>
  <div v-else-if="result" class="ssb ssb-result" :class="result.kind" :data-kind="result.kind" role="status" data-testid="switch-result">
    <p>
      <span class="ssb-t">{{ result.text }}</span>
      <button v-if="result.retry" type="button" class="ssb-link" data-testid="switch-retry" @click="emit('retry')">{{ words.retry }}</button>
      <button type="button" class="ssb-link" data-testid="switch-dismiss" @click="emit('dismiss')">{{ words.dismiss }}</button>
    </p>
    <p v-for="n in result.notes" :key="n" class="ssb-sub" data-testid="switch-result-note">{{ n }}</p>
  </div>
</template>

<style scoped>
.ssb-strip { display: flex; align-items: center; gap: 8px; margin: 0 8px 8px; padding: 7px 12px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); font-size: 12.5px; color: var(--ink-2); }
.ssb-strip .wb-ico { flex: none; width: 16px; height: 16px; color: var(--azure); }
.ssb-strip[data-state='applying'] .wb-ico { animation: ssb-pulse 1.2s ease-in-out infinite; }
@keyframes ssb-pulse { 50% { opacity: .3; } }
@media (prefers-reduced-motion: reduce) { .ssb-strip[data-state='applying'] .wb-ico { animation: none; } }
.ssb-t { flex: 1; min-width: 0; overflow-wrap: anywhere; }
.ssb-link { flex: none; margin-left: 8px; padding: 0; border: 0; background: transparent; font: inherit; font-size: 12.5px; color: color-mix(in srgb, var(--azure-ink) 62%, var(--ink)); cursor: pointer; }
.ssb-link:hover { text-decoration: underline; }
.ssb-result { margin: 0 14px 8px; font-size: 12.5px; color: var(--ink-2); }
.ssb-result p { margin: 0; overflow-wrap: anywhere; }
.ssb-result p::before { content: ''; display: inline-block; width: 7px; height: 7px; margin-right: 7px; border-radius: 50%; vertical-align: 1px; background: var(--teal); }
.ssb-result .ssb-t { flex: none; }
.ssb-result.fail p:first-child { color: color-mix(in srgb, var(--verm-ink) 72%, var(--ink)); }
.ssb-result.fail p:first-child::before { background: var(--vermilion); }
.ssb-result.partial p:first-child::before, .ssb-result.unconfirmed p:first-child::before, .ssb-result .ssb-sub::before { background: var(--gold); }
.ssb-result .ssb-sub { margin-top: 3px; }
</style>

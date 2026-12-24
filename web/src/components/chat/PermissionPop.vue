<script setup lang="ts">
// 对话中切换权限的小卡：每档一行名字、一行说明，当前档打勾。本组件不发请求，只把选择交给外面。
import { computed, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { interpolate, locale } from '../../i18n'
import { chatPermissionMessages } from '../../i18n/chatPermission'
import type { PermissionOption } from '../../util/chatPermission'

const props = defineProps<{
  open: boolean
  anchor: HTMLElement | null
  agent: string
  current: string
  options: readonly PermissionOption[]
  /** 正在回答：底部给「这一轮答完再换 / 现在就换」；空闲时直接换。 */
  busy: boolean
  /** 当前档是对话开始时的设置：说明一句，并且允许重选它（在终端里改过的能换回来）。 */
  atStart: boolean
  ownTimers: boolean
  locked: boolean
  /** 换不了的原因。 */
  blocked: string
  /** 排着 / 正在换成的那一档的名字。 */
  queued: string
  applying: string
}>()
const emit = defineEmits<{ close: []; pick: [mode: string, when: 'after_turn' | 'now']; undo: [] }>()
const w = computed(() => chatPermissionMessages[locale.value])
const when = ref<'after_turn' | 'now'>('after_turn')
watch(() => props.open, (open) => { if (open) when.value = 'after_turn' })
const note = computed(() => {
  if (props.blocked) return props.blocked
  if (props.applying) return interpolate(w.value.applying, { mode: props.applying })
  if (props.queued) return interpolate(w.value.queued, { mode: props.queued })
  return props.atStart ? w.value.startNote : ''
})
function choose(mode: string) {
  if (mode === props.current && !props.atStart) emit('close')
  else emit('pick', mode, props.busy ? when.value : 'now')
}
</script>

<template>
  <AnchoredPopover :open="open" :anchor="anchor" placement="top-start" :width="312" :label="interpolate(w.pop, { agent })" testid="permission-pop" @close="emit('close')">
    <div class="pp">
      <p class="pp-h">{{ interpolate(w.pop, { agent }) }}</p>
      <button v-for="o in options" :key="o.mode" type="button" class="pp-opt" :class="{ on: o.mode === current }" :disabled="locked" :aria-current="o.mode === current ? 'true' : undefined" data-testid="permission-option" :data-mode="o.mode" @click="choose(o.mode)">
        <span class="pp-l"><b>{{ o.label }}</b><small v-if="o.desc">{{ o.desc }}</small></span>
        <i v-if="o.mode === current" class="wb-ico pp-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
      </button>
      <div v-if="busy && !locked && !queued" class="pp-when" role="radiogroup" :aria-label="w.whenLabel">
        <button v-for="k in (['after_turn', 'now'] as const)" :key="k" type="button" role="radio" :aria-checked="when === k" :class="{ on: when === k }" :data-testid="`permission-when-${k}`" @click="when = k">{{ k === 'now' ? w.whenNow : w.whenAfter }}</button>
      </div>
      <p v-if="note" class="pp-note" role="status" data-testid="permission-note"><span>{{ note }}</span><button v-if="queued" type="button" data-testid="permission-undo" @click="emit('undo')">{{ w.undo }}</button></p>
      <p v-if="ownTimers && !locked" class="pp-note" data-testid="permission-timers">{{ w.ownTimers }}</p>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.pp { padding: 2px; max-height: calc(100dvh - 130px); overflow-y: auto; overscroll-behavior: contain; }
.pp-h { margin: 6px 8px 4px; font-size: 11.5px; color: var(--ink-faint); }
.pp-opt { display: flex; align-items: center; gap: 8px; width: 100%; padding: 6px 8px; border: 0; border-radius: 8px; background: none; font: inherit; color: var(--ink); text-align: left; cursor: pointer; }
.pp-opt:hover:not(:disabled) { background: var(--paper-3); }
.pp-opt:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.pp-opt:disabled { cursor: default; opacity: .55; }
.pp-l { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
.pp-l b { font-size: 13px; font-weight: 500; }
.pp-l small { font-size: 11.5px; line-height: 1.4; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.pp-opt.on b { color: var(--azure-ink); font-weight: 600; }
.pp-check { flex: none; width: 12px; height: 12px; color: var(--azure); }
.pp-when { display: flex; gap: 2px; margin: 6px 6px 4px; padding: 2px; border-radius: 8px; background: var(--paper-3); }
.pp-when button { flex: 1; padding: 4px 6px; border: 0; border-radius: 6px; background: none; font: inherit; font-size: 12px; color: var(--ink-2); cursor: pointer; }
.pp-when button.on { background: var(--paper); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(var(--shadow-rgb), .12); }
.pp-note { display: flex; align-items: center; gap: 8px; margin: 6px 6px 4px; padding-top: 7px; border-top: 1px solid var(--line-2); font-size: 12px; line-height: 1.5; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.pp-note span { flex: 1; }
.pp-note button { flex: none; padding: 3px 10px; border: 1px solid var(--line); border-radius: 7px; background: none; font: inherit; font-size: 12px; color: var(--ink); cursor: pointer; }
</style>

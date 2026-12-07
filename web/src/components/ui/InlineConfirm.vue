<script setup lang="ts">
// 行内确认。点了那一颗按钮，原位置换成并排两颗「确认…」「先不…」，
// 行高不变、不展开任何说明文字；点空白或按 Esc 等同「先不…」。全站同类的行内确认都走这一个。
// 收起走公用的那一摞层：开在弹框里时，Esc 先收这里，再按一次才关弹框。
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { pushLayer } from '../../util/layerStack'

const props = withDefaults(
  defineProps<{
    label: string
    confirmLabel: string
    cancelLabel: string
    /** 已经确认、请求在路上：按钮换成这句并且不能再点。 */
    busy?: boolean
    busyLabel?: string
    ariaLabel?: string
    disabled?: boolean
    confirmDisabled?: boolean
    inside?: () => (HTMLElement | null)[]
    /** 窄行里用：按钮矮一档、字小一号，行高不被撑开。 */
    compact?: boolean
    testid?: string
    /** 窄行里用：确认的两颗按钮浮在原按钮的位置右对齐展开、盖住左边一小段，原按钮的位置照占，这一行的宽高都不变。 */
    float?: boolean
  }>(),
  { busy: false, busyLabel: '', ariaLabel: '', disabled: false, confirmDisabled: false, compact: false, testid: 'inline-confirm', float: false },
)
const emit = defineEmits<{ confirm: []; open: []; cancel: [] }>()

const asking = ref(false)
const root = ref<HTMLElement | null>(null)
const trigger = ref<HTMLButtonElement | null>(null)
const keep = ref<HTMLButtonElement | null>(null)
let pop: (() => void) | null = null

function ask() {
  if (props.busy || props.disabled) return
  asking.value = true
  emit('open')
}
function cancel(refocus = true) {
  if (!asking.value) return
  asking.value = false
  emit('cancel')
  if (refocus) void nextTick(() => trigger.value?.focus())
}
function ok() {
  if (props.busy || props.confirmDisabled) return
  asking.value = false
  emit('confirm')
}

watch(asking, (on) => {
  pop?.()
  pop = on ? pushLayer({ inside: () => [root.value, ...(props.inside?.() ?? [])], close: () => cancel(false) }) : null
  // 焦点落在「先不…」上：手一抖回车不会直接结束掉。
  if (on) void nextTick(() => keep.value?.focus())
})
// 外面把它变成忙（例如另一处已经发起了同一件事）时，确认态一并收起。
watch(() => props.busy, (b) => { if (b) asking.value = false })
onBeforeUnmount(() => pop?.())
defineExpose({ cancel })
</script>

<template>
  <span ref="root" class="ic" :class="{ asking, compact, float }" :data-testid="testid">
    <template v-if="asking && !float">
      <button type="button" class="ic-btn ic-yes" :disabled="busy || confirmDisabled" :data-testid="`${testid}-ok`" @click="ok">{{ confirmLabel }}</button>
      <button ref="keep" type="button" class="ic-btn" :data-testid="`${testid}-keep`" @click="cancel()">{{ cancelLabel }}</button>
    </template>
    <button
      v-else ref="trigger" type="button" class="ic-btn ic-ask" :class="{ ghost: asking }" :disabled="busy || disabled"
      :aria-label="ariaLabel || undefined" :aria-hidden="asking ? 'true' : undefined" :tabindex="asking ? -1 : undefined" :data-testid="`${testid}-ask`" @click="ask"
    >
      <slot>{{ busy && busyLabel ? busyLabel : label }}</slot>
    </button>
    <span v-if="asking && float" class="ic-pop">
      <button type="button" class="ic-btn ic-yes" :disabled="busy || confirmDisabled" :data-testid="`${testid}-ok`" @click="ok">{{ confirmLabel }}</button>
      <button ref="keep" type="button" class="ic-btn" :data-testid="`${testid}-keep`" @click="cancel()">{{ cancelLabel }}</button>
    </span>
  </span>
</template>

<style scoped>
.ic { display: inline-flex; align-items: center; gap: 6px; flex: none; }
.ic-btn {
  flex: none; box-sizing: border-box; height: 26px; padding: 0 10px; font: inherit; font-size: 12px; line-height: 1;
  color: var(--ink-2); background: transparent; border: 1px solid var(--line); border-radius: 7px; cursor: pointer; white-space: nowrap;
}
.ic-btn:hover:not(:disabled) { background: var(--paper-3); }
.ic-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.ic-ask:hover:not(:disabled) { background: transparent; color: var(--verm-ink, var(--vermilion)); border-color: color-mix(in srgb, var(--vermilion) 40%, var(--line)); }
.ic-ask:disabled { color: var(--ink-faint); cursor: default; }
.ic-yes { color: var(--on-accent); background: var(--vermilion); border-color: var(--vermilion); font-weight: 600; }
.ic-yes:hover { background: color-mix(in srgb, var(--vermilion) 88%, #000); }
.ic.float { position: relative; }
.ic-ask.ghost { visibility: hidden; }
.ic-pop { position: absolute; right: 0; top: 50%; transform: translateY(-50%); display: inline-flex; gap: 6px; padding-left: 12px; background: linear-gradient(to right, transparent, var(--paper-2) 12px); }
.ic.compact { gap: 4px; }
.ic.compact .ic-btn { height: 18px; padding: 0 6px; font-size: 11px; border-radius: 6px; }
</style>

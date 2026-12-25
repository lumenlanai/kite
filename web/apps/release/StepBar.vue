<script setup lang="ts">
// 分段的步骤进度：每步一段，等宽铺满；悬停、点按或用左右键看是哪一步。名称浮在上面，不占位置。
import { computed, ref } from 'vue'
import { t } from './i18n'
import { STEP, type Look } from './view'

const props = defineProps<{ looks: Look[]; names?: string[]; at: number }>()
const emit = defineEmits<{ ask: [] }>()
const bar = ref<HTMLElement>()
const on = ref(-1)
function show(i: number) { on.value = Math.min(props.looks.length - 1, Math.max(0, i)); emit('ask') }
function point(e: PointerEvent) {
  const box = bar.value?.getBoundingClientRect()
  if (box?.width) show(Math.floor(((e.clientX - box.left) / box.width) * props.looks.length))
}
// 手指抬起也会触发离开，那时名称留着，点别处再收
const leave = (e: PointerEvent) => { if (e.pointerType !== 'touch') on.value = -1 }
const key = (by: number) => show((on.value < 0 ? props.at - 1 : on.value) + by)
const where = (i: number) => t('release.position', { n: i + 1, total: props.looks.length })
const middle = computed(() => ((on.value + 0.5) / props.looks.length) * 100)
</script>

<template>
  <div
    ref="bar" class="sb" :class="{ 'is-many': looks.length > 16 }" role="img" tabindex="0" :aria-label="on < 0 ? (at ? where(at - 1) : t('release.steps')) : `${names?.[on] ?? where(on)} ${t(`release.step.${looks[on]}`)}`" data-testid="release-bar"
    @pointermove="point" @pointerdown="point" @pointerleave="leave" @blur="on = -1" @keydown.left.prevent="key(-1)" @keydown.right.prevent="key(1)"
  >
    <i v-for="(look, i) in looks" :key="i" :data-look="look" :data-tone="STEP[look].tone" :class="{ 'is-at': i === at - 1 && look !== 'done', 'is-on': i === on }"></i>
    <span v-if="on >= 0 && looks[on]" class="sb-tip" :style="{ left: `${middle}%`, transform: `translateX(-${middle}%)` }"><b>{{ names?.[on] ?? where(on) }}</b> {{ t(`release.step.${looks[on]}`) }}</span>
  </div>
</template>

<style scoped>
.sb { position: relative; display: flex; align-items: center; gap: 4px; height: 14px; cursor: default; touch-action: pan-y; }
.sb.is-many { gap: 2px; }
.sb i { position: relative; flex: 1 1 0; min-width: 0; height: 6px; border-radius: 3px; background: var(--k-line); overflow: hidden; }
.sb i.is-at { height: 10px; border-radius: 5px; }
.sb i[data-look='done'] { background: var(--k-ok-solid); }
.sb i[data-look='running'] { background: var(--k-accent-solid); }
.sb i[data-look='running']::after { content: ''; position: absolute; inset: 0; background: linear-gradient(90deg, transparent, color-mix(in srgb, var(--k-surface) 65%, transparent), transparent); animation: sb-pass 1.8s ease-in-out infinite; }
.sb i[data-look='failed'] { background: var(--k-bad-solid); }
.sb i[data-look='unknown'], .sb i[data-look='halted'] { background: var(--k-warn-solid); }
.sb i[data-look='paused'] { background: var(--k-text-3); }
.sb i[data-look='skipped'] { background: none; border: 1px dashed var(--k-text-3); }
.sb i.is-on { outline: 2px solid var(--k-accent-soft); outline-offset: 1px; }
.sb-tip { position: absolute; top: calc(100% + 6px); z-index: 2; max-width: 100%; padding: 4px 10px; overflow: hidden; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-surface); box-shadow: var(--k-shadow-sm); color: var(--k-text-2); font-size: 12px; line-height: 18px; text-overflow: ellipsis; white-space: nowrap; pointer-events: none; }
.sb-tip b { color: var(--k-text); font-weight: 600; }
@keyframes sb-pass { from { transform: translateX(-100%); } to { transform: translateX(100%); } }
@media (prefers-reduced-motion: reduce) { .sb i::after { display: none; } }
</style>

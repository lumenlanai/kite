<script setup lang="ts">
// 所有「选一个」共用的能力卡片组（用户 11-09 定）：选项 × 维度的矩阵，每个选项一张卡，不用一句话解释。
//   mode=action：点卡底按钮进下一步；mode=select：单选，选中的那张按钮写「已选」。
//   1440 并排：卡片是子网格，第 i 条要点在各张卡里同高、按钮贴底对齐；
//   390 堆叠：纵向一张一张摆，要点全部展开、不折叠、无横向滚动。
// 放得下的宽度由 minCardWidth 决定；放不下就整组改成堆叠。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import ChoiceCard from './ChoiceCard.vue'
import type { ChoiceMode, ChoiceOption } from './choiceCards'

const props = withDefaults(defineProps<{ options: ChoiceOption[]; mode: ChoiceMode; label?: string; minCardWidth?: number; maxCardWidth?: number }>(), {
  label: '',
  minCardWidth: 220,
  maxCardWidth: 300,
})
const emit = defineEmits<{ pick: [id: string] }>()

const root = ref<HTMLElement | null>(null)
const stacked = ref(false)
const GAP = 16
let ro: ResizeObserver | null = null
function measure() {
  const w = root.value?.getBoundingClientRect().width ?? 0
  const n = props.options.length
  stacked.value = n > 1 && w > 0 && w < n * props.minCardWidth + (n - 1) * GAP
}
onMounted(() => {
  measure()
  if (typeof ResizeObserver !== 'undefined' && root.value) {
    ro = new ResizeObserver(measure)
    ro.observe(root.value)
  }
})
onBeforeUnmount(() => ro?.disconnect())

const rowCount = computed(() => props.options.reduce((n, o) => Math.max(n, o.rows.length), 0))
const style = computed(() => ({ '--cc-cols': String(Math.max(1, props.options.length)), '--cc-rows': String(4 + rowCount.value), '--cc-max': `${props.maxCardWidth}px` }))
</script>

<template>
  <div ref="root" class="cc" :class="{ stacked }" :data-mode="mode" :data-stacked="stacked || undefined" :role="mode === 'select' ? 'radiogroup' : 'group'" :aria-label="label || undefined" :style="style" data-testid="choice-cards">
    <ChoiceCard v-for="o in options" :key="o.id" :option="o" :mode="mode" @pick="emit('pick', $event)" />
  </div>
</template>

<style scoped>
.cc { display: grid; grid-template-columns: repeat(var(--cc-cols), minmax(0, var(--cc-max))); justify-content: center; column-gap: 16px; row-gap: 0; min-width: 0; }
.cc :deep(.cc-card) { grid-row: 1 / span var(--cc-rows); display: grid; grid-template-rows: subgrid; row-gap: 0; }
.cc.stacked { grid-template-columns: minmax(0, 1fr); justify-content: stretch; row-gap: 12px; }
.cc.stacked :deep(.cc-card) { grid-row: auto; display: flex; flex-direction: column; }
.cc.stacked :deep(.cc-foot) { margin-top: auto; }
</style>

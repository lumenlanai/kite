<script setup lang="ts">
// 标签页：左右方向键切换。右侧 extra 放筛选或按钮，高度固定，换内容、清空都不会让标签行变高变矮。
import type { KTabItem } from '../types'
const props = defineProps<{ tabs: KTabItem[]; modelValue: string }>()
const emit = defineEmits<{ 'update:modelValue': [key: string] }>()

function move(step: number) {
  const at = props.tabs.findIndex((t) => t.key === props.modelValue)
  const next = props.tabs[(at + step + props.tabs.length) % props.tabs.length]
  if (next) emit('update:modelValue', next.key)
}
</script>

<template>
  <div class="k-tabs" role="tablist" data-testid="k-tabs" @keydown.right.prevent="move(1)" @keydown.left.prevent="move(-1)">
    <button
      v-for="t in tabs" :key="t.key" type="button" role="tab" class="k-tab" :class="{ 'is-on': t.key === modelValue }"
      :aria-selected="t.key === modelValue" :tabindex="t.key === modelValue ? 0 : -1" :data-key="t.key" @click="emit('update:modelValue', t.key)"
    >
      {{ t.label }}<template v-if="t.count !== undefined"> <small>{{ t.count }}</small></template>
    </button>
    <div v-if="$slots.extra" class="k-tabs-extra"><slot name="extra" /></div>
  </div>
</template>

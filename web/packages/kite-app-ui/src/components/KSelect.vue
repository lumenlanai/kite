<script setup lang="ts">
// 下拉选择：药丸样式的原生选择框，键盘与读屏都可用。
import chevron from '../icons/chevron.svg'

import type { KSelectOption } from '../types'
defineOptions({ inheritAttrs: false })
defineProps<{ modelValue: string; options: KSelectOption[]; label: string }>()
const emit = defineEmits<{ 'update:modelValue': [value: string] }>()
</script>

<template>
  <span class="k-select">
    <select v-bind="$attrs" :value="modelValue" :aria-label="label" @change="emit('update:modelValue', ($event.target as HTMLSelectElement).value)">
      <option v-for="o in options" :key="o.value" :value="o.value">{{ o.label }}</option>
    </select>
    <span class="k-ico" :style="{ '--src': `url(&quot;${chevron}&quot;)` }" aria-hidden="true"></span>
  </span>
</template>

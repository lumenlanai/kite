<script setup lang="ts">
// 会平滑走到新值的数字；减少动态效果或页面不在眼前时直接换。
import { onBeforeUnmount, ref, watch } from 'vue'
import { calm } from './home'
const props = defineProps<{ value: number }>()
const shown = ref(props.value)
let frame = 0
watch(() => props.value, (to) => {
  cancelAnimationFrame(frame)
  if (calm() || document.hidden) { shown.value = to; return }
  const from = shown.value
  const start = performance.now()
  const step = (now: number) => {
    const p = Math.min(1, (now - start) / 700)
    shown.value = Math.round(from + (to - from) * (1 - (1 - p) ** 3))
    if (p < 1) frame = requestAnimationFrame(step)
  }
  frame = requestAnimationFrame(step)
})
onBeforeUnmount(() => cancelAnimationFrame(frame))
</script>
<template><span>{{ shown }}</span></template>

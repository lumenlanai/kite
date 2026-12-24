<script setup lang="ts">
// 系统侧栏：与核心工作台左栏同一视觉。只有一个选中块，选中项变化时它带着线上的亮珠弹性滑过去。
import { onBeforeUnmount, onMounted, provide, ref, toRef, watch } from 'vue'
import { RAIL_KEY } from './railContext'

const props = defineProps<{ modelValue?: string; label?: string }>()
const emit = defineEmits<{ 'update:modelValue': [key: string] }>()

const scroll = ref<HTMLElement>()
const ind = ref<HTMLElement>()
const bead = ref<HTMLElement>()
provide(RAIL_KEY, { active: toRef(props, 'modelValue'), select: (key) => emit('update:modelValue', key) })

function place() {
  const box = ind.value
  const dot = bead.value
  if (!box || !dot) return
  const on = scroll.value?.querySelector<HTMLElement>('.k-rail-item.is-on')
  if (!on) {
    box.style.opacity = '0'
    dot.style.opacity = '0'
    return
  }
  box.style.opacity = '1'
  dot.style.opacity = '1'
  box.style.height = `${on.offsetHeight}px`
  box.style.transform = `translateY(${on.offsetTop}px)`
  // 亮珠落在选中项第一行文字的中线上
  dot.style.transform = `translateY(${on.offsetTop + 15}px)`
}

let raf = 0
const schedule = () => {
  cancelAnimationFrame(raf)
  raf = requestAnimationFrame(place)
}
let mo: MutationObserver | undefined
let ro: ResizeObserver | undefined
onMounted(() => {
  const box = ind.value
  const dot = bead.value
  // 首帧不做动画，直接落位
  if (box && dot) {
    box.style.transition = 'none'
    dot.style.transition = 'none'
  }
  place()
  requestAnimationFrame(() => {
    if (box && dot) {
      box.style.transition = ''
      dot.style.transition = ''
    }
  })
  if (scroll.value && typeof MutationObserver !== 'undefined') {
    mo = new MutationObserver(schedule)
    mo.observe(scroll.value, { subtree: true, childList: true, attributes: true, attributeFilter: ['class'] })
  }
  if (scroll.value && typeof ResizeObserver !== 'undefined') {
    ro = new ResizeObserver(schedule)
    ro.observe(scroll.value)
  }
})
onBeforeUnmount(() => {
  cancelAnimationFrame(raf)
  mo?.disconnect()
  ro?.disconnect()
})
watch(() => props.modelValue, place, { flush: 'post' })
</script>

<template>
  <aside class="k-rail" data-testid="k-rail" :aria-label="label">
    <div ref="scroll" class="k-rail-scroll">
      <div ref="ind" class="k-rail-ind" data-testid="k-rail-ind" aria-hidden="true"></div>
      <slot />
      <div ref="bead" class="k-rail-bead" aria-hidden="true"></div>
    </div>
  </aside>
</template>
